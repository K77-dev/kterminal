package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/BurntSushi/toml"
)

type LLM struct {
	BaseURL       string `toml:"base_url"`
	APIKey        string `toml:"api_key"`
	SkipTLSVerify bool   `toml:"skip_tls_verify"`
	Backend       string `toml:"backend"`
	ClaudeBin     string `toml:"claude_bin"`

	RequestTimeout           string        `toml:"request_timeout"`
	IdleTimeout              string        `toml:"idle_timeout"`
	FirstByteTimeout         string        `toml:"first_byte_timeout"`
	MaxRetries               int           `toml:"max_retries"`
	ModelsCacheTTL           string        `toml:"models_cache_ttl"`
	RequestTimeoutDuration   time.Duration `toml:"-"`
	IdleTimeoutDuration      time.Duration `toml:"-"`
	FirstByteTimeoutDuration time.Duration `toml:"-"`
	ModelsCacheTTLDuration   time.Duration `toml:"-"`
}

type Agent struct {
	SubagentTimeout         string        `toml:"subagent_timeout"`
	SubagentTimeoutDuration time.Duration `toml:"-"`
}

type Typesafe struct {
	APIKey  string `toml:"api_key"`
	Enabled *bool  `toml:"enabled"`
}

func (t Typesafe) JevEnabled() bool {
	if t.Enabled == nil {
		return true
	}
	return *t.Enabled
}

type Router struct {
	Engine  string `toml:"engine"`
	Enabled *bool  `toml:"enabled"`
	Shadow  bool   `toml:"shadow"`
}

func (r Router) RoutingEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

type Squad struct {
	DefaultMode     string            `toml:"default_mode"`
	MaxConvocations int               `toml:"max_convocations"`
	TokenBudget     int64             `toml:"token_budget"`
	Pins            map[string]string `toml:"pins"`
}

type RTK struct {
	Enabled *bool `toml:"enabled"`
}

func (r RTK) EnabledVal() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

type MCPServer struct {
	Name     string            `toml:"name"`
	Command  string            `toml:"command"`
	Args     []string          `toml:"args"`
	Env      map[string]string `toml:"env"`
	Timeout  string            `toml:"timeout"`
	ReadOnly bool              `toml:"read_only"`
}

type MCP struct {
	Enabled *bool       `toml:"enabled"`
	Servers []MCPServer `toml:"servers"`
}

func (m MCP) EnabledVal() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

type Config struct {
	Model    string   `toml:"model"`
	LLM      LLM      `toml:"llm"`
	Typesafe Typesafe `toml:"typesafe"`
	Router   Router   `toml:"router"`
	Squad    Squad    `toml:"squad"`
	Agent    Agent    `toml:"agent"`
	RTK      RTK      `toml:"rtk"`
	MCP      MCP      `toml:"mcp"`
}

const (
	defaultMode            = "squad"
	defaultMaxConvocations = 8
	defaultTokenBudget     = int64(200000)

	defaultRequestTimeout   = "10m"
	defaultIdleTimeout      = "5m"
	defaultFirstByteTimeout = "120s"
	defaultMaxRetries       = 2
	defaultSubagentTimeout  = "10m"
	defaultModelsCacheTTL   = "15m"
)

func validMode(mode string) bool {
	return mode == "sdd" || mode == "squad"
}

func validRouterEngine(engine string) bool {
	return engine == "" || engine == "jev" || engine == "laya"
}

func validBackend(backend string) bool {
	return backend == "" || backend == "http" || backend == "cli"
}

func (l LLM) CLIEnabled() bool {
	return l.Backend == "cli"
}

func parseDurationField(key, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, value, err)
	}
	return d, nil
}

func Dir() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "kterminal")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".kterminal"
	}
	return filepath.Join(home, ".config", "kterminal")
}

func Path() string {
	return filepath.Join(Dir(), "config.toml")
}

func Exists() bool {
	_, err := os.Stat(Path())
	return err == nil
}

func Load() (*Config, error) {
	cfg := &Config{}
	if data, err := os.ReadFile(Path()); err == nil {
		if err := toml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", Path(), err)
		}
	}
	if v := os.Getenv("KTERMINAL_LLM_BASE_URL"); v != "" {
		cfg.LLM.BaseURL = v
	}
	if v := os.Getenv("KTERMINAL_LLM_API_KEY"); v != "" {
		cfg.LLM.APIKey = v
	}
	if v := os.Getenv("KTERMINAL_LLM_REQUEST_TIMEOUT"); v != "" {
		cfg.LLM.RequestTimeout = v
	}
	if v := os.Getenv("KTERMINAL_LLM_IDLE_TIMEOUT"); v != "" {
		cfg.LLM.IdleTimeout = v
	}
	if v := os.Getenv("KTERMINAL_LLM_FIRST_BYTE_TIMEOUT"); v != "" {
		cfg.LLM.FirstByteTimeout = v
	}
	if v := os.Getenv("KTERMINAL_LLM_MAX_RETRIES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("invalid llm.max_retries %q: %w", v, err)
		}
		cfg.LLM.MaxRetries = n
	}
	if v := os.Getenv("KTERMINAL_LLM_MODELS_CACHE_TTL"); v != "" {
		cfg.LLM.ModelsCacheTTL = v
	}
	if v := os.Getenv("KTERMINAL_LLM_BACKEND"); v != "" {
		cfg.LLM.Backend = v
	}
	if v := os.Getenv("KTERMINAL_LLM_CLAUDE_BIN"); v != "" {
		cfg.LLM.ClaudeBin = v
	}
	if v := os.Getenv("KTERMINAL_AGENT_SUBAGENT_TIMEOUT"); v != "" {
		cfg.Agent.SubagentTimeout = v
	}
	if v := os.Getenv("TYPESAFE_API_KEY"); v != "" {
		cfg.Typesafe.APIKey = v
	}
	if v := os.Getenv("KTERMINAL_TYPESAFE_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid typesafe.enabled %q: %w", v, err)
		}
		cfg.Typesafe.Enabled = &enabled
	}
	if v := os.Getenv("KTERMINAL_ROUTER"); v != "" {
		cfg.Router.Engine = v
	}
	if v := os.Getenv("KTERMINAL_MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("KTERMINAL_RTK_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid rtk.enabled %q: %w", v, err)
		}
		cfg.RTK.Enabled = &enabled
	}
	if v := os.Getenv("KTERMINAL_MCP_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid mcp.enabled %q: %w", v, err)
		}
		cfg.MCP.Enabled = &enabled
	}
	if cfg.Squad.DefaultMode == "" {
		cfg.Squad.DefaultMode = defaultMode
	}
	if cfg.Squad.MaxConvocations == 0 {
		cfg.Squad.MaxConvocations = defaultMaxConvocations
	}
	if cfg.Squad.TokenBudget == 0 {
		cfg.Squad.TokenBudget = defaultTokenBudget
	}
	if cfg.LLM.RequestTimeout == "" {
		cfg.LLM.RequestTimeout = defaultRequestTimeout
	}
	if cfg.LLM.IdleTimeout == "" {
		cfg.LLM.IdleTimeout = defaultIdleTimeout
	}
	if cfg.LLM.FirstByteTimeout == "" {
		cfg.LLM.FirstByteTimeout = defaultFirstByteTimeout
	}
	if cfg.LLM.MaxRetries == 0 {
		cfg.LLM.MaxRetries = defaultMaxRetries
	}
	if cfg.LLM.MaxRetries < 0 {
		return nil, fmt.Errorf("invalid llm.max_retries %d: must be >= 0", cfg.LLM.MaxRetries)
	}
	if cfg.LLM.ModelsCacheTTL == "" {
		cfg.LLM.ModelsCacheTTL = defaultModelsCacheTTL
	}
	if cfg.Agent.SubagentTimeout == "" {
		cfg.Agent.SubagentTimeout = defaultSubagentTimeout
	}
	for i := range cfg.MCP.Servers {
		s := &cfg.MCP.Servers[i]
		if s.Timeout == "" {
			s.Timeout = "30s"
		}
		if _, err := time.ParseDuration(s.Timeout); err != nil {
			return nil, fmt.Errorf("invalid mcp.servers[%d].timeout %q: %w", i, s.Timeout, err)
		}
	}
	seen := map[string]bool{}
	for i, s := range cfg.MCP.Servers {
		if s.Name == "" {
			return nil, fmt.Errorf("mcp.servers[%d]: name is required", i)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("mcp.servers[%d]: duplicate server name %q", i, s.Name)
		}
		seen[s.Name] = true
	}
	var err error
	if cfg.LLM.RequestTimeoutDuration, err = parseDurationField("llm.request_timeout", cfg.LLM.RequestTimeout); err != nil {
		return nil, err
	}
	if cfg.LLM.IdleTimeoutDuration, err = parseDurationField("llm.idle_timeout", cfg.LLM.IdleTimeout); err != nil {
		return nil, err
	}
	if cfg.LLM.FirstByteTimeoutDuration, err = parseDurationField("llm.first_byte_timeout", cfg.LLM.FirstByteTimeout); err != nil {
		return nil, err
	}
	if cfg.LLM.ModelsCacheTTLDuration, err = parseDurationField("llm.models_cache_ttl", cfg.LLM.ModelsCacheTTL); err != nil {
		return nil, err
	}
	if cfg.LLM.ModelsCacheTTLDuration < 0 {
		return nil, fmt.Errorf("invalid llm.models_cache_ttl %s: must be >= 0", cfg.LLM.ModelsCacheTTL)
	}
	if cfg.Agent.SubagentTimeoutDuration, err = parseDurationField("agent.subagent_timeout", cfg.Agent.SubagentTimeout); err != nil {
		return nil, err
	}
	if !validMode(cfg.Squad.DefaultMode) {
		return nil, fmt.Errorf("invalid squad.default_mode %q: must be \"sdd\" or \"squad\"", cfg.Squad.DefaultMode)
	}
	if !validRouterEngine(cfg.Router.Engine) {
		return nil, fmt.Errorf("invalid router.engine %q: must be \"jev\" or \"laya\"", cfg.Router.Engine)
	}
	if cfg.Router.Engine == "" {
		cfg.Router.Engine = "laya"
	}
	if !validBackend(cfg.LLM.Backend) {
		return nil, fmt.Errorf("invalid llm.backend %q: must be \"http\" or \"cli\"", cfg.LLM.Backend)
	}
	if cfg.LLM.Backend == "" {
		cfg.LLM.Backend = "http"
	}
	return cfg, nil
}

func (c *Config) Save() error {
	if c.Typesafe.Enabled == nil {
		enabled := true
		c.Typesafe.Enabled = &enabled
	}
	if c.Router.Enabled == nil {
		enabled := true
		c.Router.Enabled = &enabled
	}
	if c.RTK.Enabled == nil {
		enabled := true
		c.RTK.Enabled = &enabled
	}
	if c.MCP.Enabled == nil {
		enabled := true
		c.MCP.Enabled = &enabled
	}
	if c.Router.Engine == "" {
		c.Router.Engine = "laya"
	}
	if c.LLM.Backend == "" {
		c.LLM.Backend = "http"
	}
	if c.LLM.ClaudeBin == "" {
		c.LLM.ClaudeBin = "claude"
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	data, err := toml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(Path(), data, 0o600)
}

func (c *Config) Ready() bool {
	if c.LLM.CLIEnabled() {
		return true
	}
	return c.LLM.BaseURL != "" && c.LLM.APIKey != ""
}
