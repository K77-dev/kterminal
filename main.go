package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"kterminal/internal/agent"
	"kterminal/internal/catalog"
	"kterminal/internal/config"
	"kterminal/internal/jev"
	"kterminal/internal/kspec"
	"kterminal/internal/laya"
	"kterminal/internal/llm"
	"kterminal/internal/mcp"
	"kterminal/internal/procmon"
	"kterminal/internal/router"
	"kterminal/internal/rtk"
	"kterminal/internal/session"
	"kterminal/internal/squad"
	"kterminal/internal/telemetry"
	"kterminal/internal/tools"
	"kterminal/internal/tui"
)

func main() {
	confirm := flag.Bool("confirm", false, "ask for confirmation before mutating tools (write/edit/bash)")
	continueFlag := flag.Bool("continue", false, "resume the most recent session (ignored when --session is set)")
	doctor := flag.Bool("doctor", false, "run setup checks and exit")
	sessionFlag := flag.String("session", "", "resume the session file at this path (takes precedence over --continue)")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	cat, err := catalog.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	activeCatalog := cat
	if cfg.LLM.CLIEnabled() {
		activeCatalog = catalog.CLICatalog()
	}

	store := telemetry.Load(telemetryPath())
	kspecStore := kspec.Load()
	squadStore := squad.Load()

	if *doctor {
		code := runDoctor(cfg, activeCatalog, store, kspecStore, jev.DefaultBaseURL)
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	defer store.Close()

	sess, resumed, freshWarning, err := resolveSession(*continueFlag, *sessionFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kterminal:", err)
		os.Exit(1)
	}
	if sess == nil {
		sess, err = session.NewWriter()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}

	layaEngine := laya.NewLocal()

	var llmClient llm.Backend
	if cfg.LLM.CLIEnabled() {
		llmClient = llm.NewCLI(cfg.LLM.ClaudeBin)
	} else if cfg.Ready() {
		c := llm.New(cfg.LLM.BaseURL, cfg.LLM.APIKey, cfg.LLM.SkipTLSVerify)
		c.SetLimits(llm.Limits{
			RequestTimeout:   cfg.LLM.RequestTimeoutDuration,
			IdleTimeout:      cfg.LLM.IdleTimeoutDuration,
			FirstByteTimeout: cfg.LLM.FirstByteTimeoutDuration,
			MaxRetries:       cfg.LLM.MaxRetries,
		})
		llmClient = c
	}

	if err := validateModel(cfg.Model, activeCatalog); err != nil {
		fmt.Fprintln(os.Stderr, "kterminal:", err)
		os.Exit(1)
	}

	primary, fallback, wireErr := router.WireWith(router.Options{
		Engine:     cfg.Router.Engine,
		Enabled:    cfg.Router.RoutingEnabled(),
		JevAPIKey:  cfg.Typesafe.APIKey,
		JevEnabled: cfg.Typesafe.JevEnabled(),
		FixedModel: cfg.Model,
		Laya:       layaEngine,
	}, activeCatalog)
	if wireErr != nil {
		fmt.Fprintln(os.Stderr, "kterminal: router:", wireErr, "— falling back to the fixed model")
		primary = &router.FixedRouter{Model: cfg.Model, Default: activeCatalog.DefaultModel}
		fallback = nil
	}

	pm := procmon.New()
	reg := tools.NewRegistry()
	reg.SetOnGoEdit(tools.GoVetHook)
	reg.SetProcMon(pm)

	var rtkDet *rtk.Detector
	if cfg.RTK.EnabledVal() {
		rtkDet = &rtk.Detector{}
		if rtkDet.Available() {
			reg.SetRtkDetector(rtkDet)
		}
	}

	var mcpMgr *mcp.Manager
	var mcpBridgedTools []tools.Tool
	if cfg.MCP.EnabledVal() && len(cfg.MCP.Servers) > 0 {
		mcpConfigs := make([]mcp.ServerConfig, len(cfg.MCP.Servers))
		for i, s := range cfg.MCP.Servers {
			mcpConfigs[i] = mcp.ServerConfig{
				Name:     s.Name,
				Command:  s.Command,
				Args:     s.Args,
				Env:      s.Env,
				Timeout:  s.Timeout,
				ReadOnly: s.ReadOnly,
			}
		}
		mcpMgr = mcp.NewManager(mcpConfigs)
		startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := mcpMgr.Start(startCtx); err != nil {
			fmt.Fprintln(os.Stderr, "kterminal: mcp:", err)
		}
		startCancel()
		mcpBridgedTools = mcp.RegisterTools(reg, mcpMgr)
	}

	ag := agent.New(llmClient, primary, fallback, activeCatalog, reg, sess, *confirm)
	ag.SetPinned(cfg.Model)
	ag.Telemetry = store
	ag.AttachKspec(kspecStore)
	if cwd, err := os.Getwd(); err == nil {
		ag.AttachProject(cwd)
	}
	ag.SetModelsCache(modelsCachePath(), cfg.LLM.ModelsCacheTTLDuration)
	ag.AttachSquad(squadStore)
	ag.SetSquadPins(cfg.Squad.Pins)
	ag.SetSquadLimits(squad.Limits{MaxConvocations: cfg.Squad.MaxConvocations, TokenBudget: cfg.Squad.TokenBudget})
	ag.SetSubagentTimeout(cfg.Agent.SubagentTimeoutDuration)
	if rtkDet != nil && rtkDet.Available() {
		ag.SetRtkDetector(rtkDet)
	}
	if len(mcpBridgedTools) > 0 {
		ag.SetMCPTools(mcpBridgedTools)
	}
	ag.AttachTaskTool()
	ag.AttachSquadKickoffTool()
	ag.AttachAskUserTool()
	if len(resumed.Messages) > 0 {
		ag.SetMessages(resumed.Messages)
	}
	if err := ag.ActivateMode(cfg.Squad.DefaultMode); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if resumed.Mode != "" && resumed.Mode != cfg.Squad.DefaultMode {
		if err := ag.ActivateMode(resumed.Mode); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}
	if resumed.Permission != "" {
		if err := ag.SetPermission(resumed.Permission); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}
	ag.RestoreMesa(resumed.Mesa)
	if resumed.Skill != "" {
		ag.RestoreSkill(resumed.Skill)
	}

	dark := lipgloss.HasDarkBackground()
	opts := []tui.Option{tui.WithKspec(kspecStore), tui.WithProcMon(pm), tui.WithLaya(layaEngine)}
	if len(resumed.Messages) > 0 {
		opts = append(opts, tui.WithResumed(resumed.Messages))
	}
	if freshWarning {
		opts = append(opts, tui.WithFreshWarning())
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		pm.KillAll()
		if mcpMgr != nil {
			mcpMgr.Stop()
		}
		os.Exit(0)
	}()
	p := tea.NewProgram(tui.New(ag, cfg, activeCatalog, dark, opts...), tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := p.Run(); err != nil {
		if mcpMgr != nil {
			mcpMgr.Stop()
		}
		pm.KillAll()
		fmt.Fprintln(os.Stderr, "error:", err)
		sess.Close()
		store.Close()
		os.Exit(1)
	}
	pm.KillAll()
	if mcpMgr != nil {
		mcpMgr.Stop()
	}
	sess.Close()
}

func resolveSession(continueFlag bool, sessionPath string) (*session.Writer, session.Snapshot, bool, error) {
	if sessionPath != "" {
		snap, err := session.Load(sessionPath)
		if err != nil {
			return nil, session.Snapshot{}, false, err
		}
		w, err := session.AppendWriter(sessionPath)
		if err != nil {
			return nil, session.Snapshot{}, false, err
		}
		return w, snap, false, nil
	}
	if continueFlag {
		path, snap, err := session.LoadLatest()
		if errors.Is(err, session.ErrNoSessions) {
			return nil, session.Snapshot{}, true, nil
		}
		if err != nil {
			return nil, session.Snapshot{}, false, err
		}
		w, err := session.AppendWriter(path)
		if err != nil {
			return nil, session.Snapshot{}, false, err
		}
		return w, snap, false, nil
	}
	return nil, session.Snapshot{}, false, nil
}

func telemetryPath() string {
	return dataPath("telemetry.json")
}

func modelsCachePath() string {
	return dataPath("models-cache.json")
}

func dataPath(name string) string {
	if base := os.Getenv("XDG_DATA_HOME"); base != "" {
		return filepath.Join(base, "kterminal", name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".kterminal", name)
	}
	return filepath.Join(home, ".local", "share", "kterminal", name)
}

func runDoctor(cfg *config.Config, cat *catalog.Catalog, store *telemetry.Store, kspecStore *kspec.Store, jevBaseURL string) int {
	ok := true
	fmt.Println("kterminal doctor")
	fmt.Println()

	fmt.Printf("config file: %s\n", config.Path())
	if config.Exists() {
		fmt.Printf("  exists: yes\n")
	} else {
		fmt.Printf("  exists: no (run kterminal and use /config)\n")
	}
	fmt.Printf("  llm base url: %s\n", display(cfg.LLM.BaseURL))
	fmt.Printf("  llm api key: %s\n", display(cfg.LLM.APIKey))
	fmt.Printf("  skip tls verify: %v\n", cfg.LLM.SkipTLSVerify)
	fmt.Print(doctorLimitsLines(cfg))
	fmt.Printf("  typesafe api key: %s\n", display(cfg.Typesafe.APIKey))
	fmt.Printf("  backend: %s\n", cfg.LLM.Backend)
	fmt.Printf("  claude bin: %s\n", display(cfg.LLM.ClaudeBin))
	fmt.Print(doctorRoutingLines(cfg))
	fmt.Print(doctorRtkLines(cfg))
	fmt.Println()

	fmt.Printf("catalog: %d models, default %s", len(cat.Models), cat.DefaultModel)
	if cfg.LLM.CLIEnabled() {
		fmt.Print(" (cli)\n")
	} else {
		fmt.Println()
	}
	for _, m := range cat.Models {
		if cfg.LLM.CLIEnabled() {
			fmt.Printf("  %s — local, ~%.0f tok/s, %dk ctx\n",
				m.Name, m.TPSEstimate, m.ContextWindow/1000)
		} else {
			fmt.Printf("  %s — $%.2f/M in, $%.2f/M out, ~%.0f tok/s, %dk ctx\n",
				m.Name, m.InputPricePerM, m.OutputPricePerM, m.TPSEstimate, m.ContextWindow/1000)
		}
	}
	fmt.Println()

	if !cfg.Ready() && !cfg.LLM.CLIEnabled() {
		fmt.Println("gateway: NOT CONFIGURED — set llm base_url and api_key, or use backend = \"cli\"")
		ok = false
	} else if cfg.LLM.CLIEnabled() {
		fmt.Printf("gateway: CLI backend (%s) — skipping gateway check\n", display(cfg.LLM.ClaudeBin))
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		client := llm.New(cfg.LLM.BaseURL, cfg.LLM.APIKey, cfg.LLM.SkipTLSVerify)
		client.SetLimits(llm.Limits{
			RequestTimeout:   cfg.LLM.RequestTimeoutDuration,
			IdleTimeout:      cfg.LLM.IdleTimeoutDuration,
			FirstByteTimeout: cfg.LLM.FirstByteTimeoutDuration,
			MaxRetries:       cfg.LLM.MaxRetries,
		})
		remote, err := client.ListModels(ctx)
		cancel()
		if err != nil {
			fmt.Printf("gateway %s: UNREACHABLE — %v\n", cfg.LLM.BaseURL, err)
			ok = false
		} else {
			avail := cat.Available(remote)
			fmt.Printf("gateway %s: reachable, %d models exposed\n", cfg.LLM.BaseURL, len(remote))
			if len(avail) == 0 {
				fmt.Println("  WARNING: no gateway model matches the catalog names")
				ok = false
			} else {
				for _, m := range avail {
					fmt.Printf("  routable: %s\n", m.Name)
				}
			}
		}
	}
	fmt.Println()

	section, jevOK := doctorJevSection(cfg, jevBaseURL)
	fmt.Print(section)
	if !jevOK {
		ok = false
	}

	fmt.Println()
	fmt.Print(doctorKspecSection(kspecStore))

	fmt.Println()
	fmt.Print(doctorMCPLines(cfg))

	fmt.Println()
	fmt.Print(doctorTelemetryTable(store, cat))

	if !ok {
		return 1
	}
	fmt.Println("all checks passed")
	return 0
}

func validateModel(model string, cat *catalog.Catalog) error {
	if model == "" {
		return nil
	}
	if cat == nil {
		return nil
	}
	if _, ok := cat.Get(model); !ok {
		return fmt.Errorf("unknown model %q: not in the catalog", model)
	}
	return nil
}

func doctorRoutingLines(cfg *config.Config) string {
	var b strings.Builder
	engine := cfg.Router.Engine
	if engine == "" {
		engine = router.EngineJev
	}
	enabled := "no"
	if cfg.Router.RoutingEnabled() {
		enabled = "yes"
	}
	fmt.Fprintf(&b, "  router engine: %s\n", engine)
	fmt.Fprintf(&b, "  routing enabled: %s\n", enabled)
	model := cfg.Model
	if model == "" {
		model = "auto"
	}
	fmt.Fprintf(&b, "  model: %s\n", model)
	return b.String()
}

func doctorRtkLines(cfg *config.Config) string {
	var b strings.Builder
	enabled := "no"
	if cfg.RTK.EnabledVal() {
		enabled = "yes"
	}
	fmt.Fprintf(&b, "  rtk enabled: %s\n", enabled)
	if !cfg.RTK.EnabledVal() {
		return b.String()
	}
	det := rtk.Detector{}
	if det.Available() {
		fmt.Fprintln(&b, "  rtk binary: found")
	} else {
		fmt.Fprintln(&b, "  rtk binary: not found (install with: brew install rtk)")
	}
	return b.String()
}

func doctorMCPLines(cfg *config.Config) string {
	var b strings.Builder
	enabled := "no"
	if cfg.MCP.EnabledVal() {
		enabled = "yes"
	}
	fmt.Fprintf(&b, "  mcp enabled: %s\n", enabled)
	if !cfg.MCP.EnabledVal() {
		return b.String()
	}
	if len(cfg.MCP.Servers) == 0 {
		fmt.Fprintln(&b, "  mcp servers: none configured")
		return b.String()
	}
	fmt.Fprintf(&b, "  mcp servers: %d configured\n", len(cfg.MCP.Servers))
	for _, s := range cfg.MCP.Servers {
		ro := ""
		if s.ReadOnly {
			ro = " (read-only)"
		}
		fmt.Fprintf(&b, "    %s: %s %s%s — timeout %s\n", s.Name, s.Command, strings.Join(s.Args, " "), ro, s.Timeout)
	}
	return b.String()
}

func doctorJevSection(cfg *config.Config, baseURL string) (string, bool) {
	var b strings.Builder
	engine := cfg.Router.Engine
	if engine == "" {
		engine = router.EngineJev
	}
	if !cfg.Router.RoutingEnabled() {
		fmt.Fprintln(&b, "router: disabled")
		return b.String(), true
	}
	if engine != router.EngineJev {
		fmt.Fprintf(&b, "jev: skipped — active engine is %s\n", engine)
		return b.String(), true
	}
	if !cfg.Typesafe.JevEnabled() {
		fmt.Fprintln(&b, "jev: disabled")
		return b.String(), true
	}
	if cfg.Typesafe.APIKey == "" {
		fmt.Fprintln(&b, "jev: NOT CONFIGURED — routing falls back to heuristics")
		return b.String(), true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	client := jev.New(cfg.Typesafe.APIKey)
	client.BaseURL = baseURL
	_, conf, _, err := client.Decide(ctx, "Health check for a terminal coding assistant.", "Which team owns this?", map[string]string{
		"dev":   "Development topics",
		"sales": "Pricing questions",
	})
	cancel()
	if err != nil {
		fmt.Fprintf(&b, "jev: UNREACHABLE — %v\n", err)
		return b.String(), false
	}
	fmt.Fprintf(&b, "jev: reachable (answered with confidence %.2f)\n", conf)
	return b.String(), true
}

func doctorLimitsLines(cfg *config.Config) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  llm timeouts: first byte %s, idle %s, total %s, retries %d\n",
		cfg.LLM.FirstByteTimeoutDuration, cfg.LLM.IdleTimeoutDuration, cfg.LLM.RequestTimeoutDuration, cfg.LLM.MaxRetries)
	fmt.Fprintf(&b, "  agent: subagent stall %s\n", cfg.Agent.SubagentTimeoutDuration)
	return b.String()
}

func doctorKspecSection(store *kspec.Store) string {
	var b strings.Builder
	source := store.Source()
	if v := store.Version(); v != "" {
		fmt.Fprintf(&b, "kspec: v%s (%s)\n", v, source)
	} else {
		fmt.Fprintf(&b, "kspec: version unknown (%s)\n", source)
	}
	for _, inv := range store.Invalid() {
		fmt.Fprintf(&b, "  WARNING: invalid skill %s: %v\n", inv.Dir, inv.Err)
	}
	return b.String()
}

func doctorTelemetryTable(store *telemetry.Store, cat *catalog.Catalog) string {
	var b strings.Builder
	fmt.Fprintln(&b, "telemetry: model | measured (mean tok/s, samples) | estimate (tok/s)")
	for _, m := range cat.Models {
		mean, samples := store.GetMean(m.Name)
		measured := "no samples"
		if samples > 0 {
			measured = fmt.Sprintf("%.1f tok/s, %d samples", mean, samples)
		}
		fmt.Fprintf(&b, "  %s | %s | %.0f tok/s\n", m.Name, measured, m.TPSEstimate)
	}
	return b.String()
}

func display(s string) string {
	if s == "" {
		return "(not set)"
	}
	if len(s) <= 8 {
		return s
	}
	return s[:4] + "…" + s[len(s)-4:]
}
