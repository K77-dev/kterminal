package tui

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"kterminal/internal/agent"
	"kterminal/internal/catalog"
	"kterminal/internal/clipboard"
	"kterminal/internal/config"
	"kterminal/internal/kspec"
	"kterminal/internal/laya"
	"kterminal/internal/llm"
	"kterminal/internal/procmon"
	"kterminal/internal/router"
	"kterminal/internal/project"
	"kterminal/internal/session"
	"kterminal/internal/tools"
)

const stateChat = "chat"
const stateConfig = "config"
const stateConfirm = "confirm"
const stateAsk = "ask"

const taskTool = "task"

const maxDiffVisibleLines = 40
const diffEdgeLines = 20
const resumedRenderLimit = 20
const liveBlockMaxLines = 15
const defaultPromptHeight = 3
const maxPromptHeight = 8
const minViewportRows = 3
const chatInset = 2
const statusIndent = 3
const maxPromptHistory = 20
const viewChromeRows = 5
const maxAttachmentBytes = 5 * 1024 * 1024

var imageMimes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

type attachment struct {
	name    string
	size    int64
	dataURI string
}

var thinkingFrames = spinner.Spinner{
	Frames: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"},
	FPS:    time.Second / 12,
}

type agentEventMsg struct{ event agent.Event }
type agentClosedMsg struct{}
type procMonMsg struct{}

type Model struct {
	agent      *agent.Agent
	cfg        *config.Config
	catalog    *catalog.Catalog
	kspecStore *kspec.Store
	procMon    *procmon.Manager
	laya       laya.Engine

	state  string
	vp     viewport.Model
	input  textarea.Model
	spin   spinner.Model
	width  int
	height int
	cwd    string

	promptHistory []string
	histIdx       int

	blocks       []string
	stream       *strings.Builder
	liveLines    []string
	liveOmitted  int
	mdWidth      int
	resumed      []llm.Message
	resumedCount int

	mentionWarnings []string

	pendingAttachments []attachment
	sentAttachments    []attachment
	turnConsumed       bool

	mentionOpen     bool
	mentionItems    []string
	mentionSelected int
	mentionPrefix   string

	// cached file listing for @ mention suggestions
	mentionAllItems []string

	cmdOpen       bool
	cmdItems      []string
	cmdSelected   int
	cmdSkillCache []string

	modeOpen     bool
	modeSelected int

	modelOpen     bool
	modelSelected int

	bgOpen     bool
	bgSelected int

	pendingUserQueue []string

	currentModel    string
	routerInfo      string
	sessionCost     float64
	lastTPS         float64
	busy            bool
	subagentActive  bool
	personaActivity map[string]string

	cfgInputs []textinput.Model
	cfgFocus  int
	cfgError  string

	pendingConfirm *agent.Event
	pendingAsk     *agent.Event
	ask            *askWizard

	blink  tea.Cmd
	dark   bool
	follow bool

	contentRaw   string
	contentPlain []string
	selActive    bool
	selAnchor    selPos
	selCur       selPos
	copyFlash    string
}

type Option func(*Model)

func WithResumed(messages []llm.Message) Option {
	return func(m *Model) {
		m.resumed = messages
		m.resumedCount = len(messages)
	}
}

func WithKspec(s *kspec.Store) Option {
	return func(m *Model) {
		m.kspecStore = s
	}
}

func WithProcMon(pm *procmon.Manager) Option {
	return func(m *Model) {
		m.procMon = pm
	}
}

func WithLaya(e laya.Engine) Option {
	return func(m *Model) {
		m.laya = e
	}
}

func WithFreshWarning() Option {
	return func(m *Model) {
		m.blocks = append(m.blocks, resultStyle.Render("no previous session — starting fresh"))
	}
}

func New(ag *agent.Agent, cfg *config.Config, cat *catalog.Catalog, dark bool, opts ...Option) Model {
	input := textarea.New()
	input.Prompt = ""
	input.ShowLineNumbers = false
	input.Cursor.SetMode(cursor.CursorStatic)
	input.Cursor.Style = lipgloss.NewStyle().Background(colAmber).Foreground(colInk)
	input.FocusedStyle.CursorLine = lipgloss.NewStyle()
	input.FocusedStyle.Text = lipgloss.NewStyle()
	input.SetHeight(defaultPromptHeight)
	blink := input.Focus()

	spin := spinner.New(spinner.WithSpinner(thinkingFrames))
	spin.Style = lipgloss.NewStyle().Foreground(colAmber)

	cwd, _ := os.Getwd()

	m := Model{
		agent:   ag,
		cfg:     cfg,
		catalog: cat,
		state:   stateChat,
		input:   input,
		spin:    spin,
		cwd:     cwd,
		stream:  &strings.Builder{},
		mdWidth: 80,
		blink:   blink,
		dark:    dark,
		follow:  true,
		histIdx: -1,
	}
	m.cfgInputs = newConfigInputs(cfg)
	for _, opt := range opts {
		opt(&m)
	}
	return m
}

func (m *Model) reconstructResumed() {
	if len(m.resumed) == 0 {
		return
	}
	msgs := m.resumed
	if len(msgs) > resumedRenderLimit {
		msgs = msgs[len(msgs)-resumedRenderLimit:]
	}
	for _, msg := range msgs {
		m.blocks = append(m.blocks, resumedMessageBlocks(msg, m.mdWidth, m.dark)...)
	}
	m.resumed = nil
}

func resumedMessageBlocks(msg llm.Message, width int, dark bool) []string {
	switch msg.Role {
	case "user":
		return []string{userBoxStyle.Render(msg.Content)}
	case "assistant":
		var blocks []string
		if md := renderMarkdown(msg.Content, width, dark); md != "" {
			blocks = append(blocks, md)
		}
		for _, tc := range msg.ToolCalls {
			blocks = append(blocks, indentLines(toolStyle.Render(fmt.Sprintf("▶ %s(%s)", tc.Function.Name, firstLine(tc.Function.Arguments, 100))), statusIndent))
		}
		if len(msg.ToolCalls) == 0 {
			blocks = append(blocks, indentLines(metaMarkStyle.Render("◇"), statusIndent))
		}
		return blocks
	case "tool":
		return []string{renderToolResult(msg.Content, "", statusIndent)}
	}
	return nil
}

func newConfigInputs(cfg *config.Config) []textinput.Model {
	backend := textinput.New()
	backend.Placeholder = "backend: http or cli"
	backend.SetValue(cfg.LLM.Backend)
	backend.CharLimit = 8

	claudeBin := textinput.New()
	claudeBin.Placeholder = "claude binary path (default: claude)"
	claudeBin.SetValue(cfg.LLM.ClaudeBin)
	claudeBin.CharLimit = 0

	url := textinput.New()
	url.Placeholder = "LiteLLM base URL (e.g. http://localhost:4000)"
	url.SetValue(cfg.LLM.BaseURL)
	url.CharLimit = 0

	llmKey := textinput.New()
	llmKey.Placeholder = "LiteLLM API key"
	llmKey.SetValue(cfg.LLM.APIKey)
	llmKey.CharLimit = 0
	llmKey.EchoMode = textinput.EchoPassword
	llmKey.EchoCharacter = '•'

	jevKey := textinput.New()
	jevKey.Placeholder = "Typesafe (Jev) API key"
	jevKey.SetValue(cfg.Typesafe.APIKey)
	jevKey.CharLimit = 0
	jevKey.EchoMode = textinput.EchoPassword
	jevKey.EchoCharacter = '•'

	skipTLS := textinput.New()
	skipTLS.Placeholder = "yes/no"
	skipTLS.SetValue(boolToYesNo(cfg.LLM.SkipTLSVerify))
	skipTLS.CharLimit = 3

	jevEnabled := textinput.New()
	jevEnabled.Placeholder = "yes/no"
	jevEnabled.SetValue(boolToYesNo(cfg.Typesafe.JevEnabled()))
	jevEnabled.CharLimit = 3

	model := textinput.New()
	model.Placeholder = "model name (empty = auto)"
	model.SetValue(cfg.Model)
	model.CharLimit = 0

	engine := textinput.New()
	engine.Placeholder = "jev/laya"
	activeEngine := cfg.Router.Engine
	if activeEngine == "" {
		activeEngine = "jev"
	}
	engine.SetValue(activeEngine)
	engine.CharLimit = 4

	return []textinput.Model{backend, claudeBin, url, llmKey, jevKey, skipTLS, jevEnabled, model, engine}
}

func boolToYesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func yesNoToBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "y", "true", "1":
		return true
	}
	return false
}

func listenAgent(ch chan agent.Event) tea.Cmd {
	return func() tea.Msg {
		e, ok := <-ch
		if !ok {
			return agentClosedMsg{}
		}
		return agentEventMsg{event: e}
	}
}

func listenProcMon(ch <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		<-ch
		return procMonMsg{}
	}
}

func (m Model) bgCount() int {
	if m.procMon == nil {
		return 0
	}
	return m.procMon.Count()
}

func (m Model) Init() tea.Cmd {
	var procMon tea.Cmd
	if m.procMon != nil {
		procMon = listenProcMon(m.procMon.Events())
	}
	return tea.Batch(m.blink, listenAgent(m.agent.Events), procMon)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.fitChatColumn()
		m.fitPromptHeight()
		m.vp = viewport.New(maxInt(m.chatWidth()-2*chatInset, 1), m.viewportHeight())
		if m.ask != nil {
			m.ask.text.Width = maxInt(msg.Width-14, 20)
		}
		m.reconstructResumed()
		m.refreshContent()
		return m, nil

	case agentClosedMsg:
		return m, nil

	case procMonMsg:
		if m.procMon != nil {
			return m, listenProcMon(m.procMon.Events())
		}
		return m, nil

	case agentEventMsg:
		return m.handleAgentEvent(msg.event)

	case spinner.TickMsg:
		if m.busy {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			return m, cmd
		}
		return m, nil

	case tea.KeyMsg:
		switch m.state {
		case stateChat:
			return m.handleChatKey(msg)
		case stateConfig:
			return m.handleConfigKey(msg)
		case stateConfirm:
			return m.handleConfirmKey(msg)
		case stateAsk:
			return m.handleAskKey(msg)
		}

	case tea.MouseMsg:
		if m.state != stateChat {
			return m, nil
		}
		if tea.MouseEvent(msg).IsWheel() {
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			m.follow = m.vp.AtBottom()
			return m, cmd
		}
		switch msg.Button {
		case tea.MouseButtonLeft:
			switch msg.Action {
			case tea.MouseActionPress:
				m.copyFlash = ""
				if m.inViewport(msg.Y) {
					m.selActive = true
					m.selAnchor = m.contentPos(msg.X, msg.Y)
					m.selCur = m.selAnchor
				} else {
					m.selActive = false
				}
				m.refreshContent()
				return m, nil
			case tea.MouseActionMotion:
				if m.selActive && m.inViewport(msg.Y) {
					m.selCur = m.contentPos(msg.X, msg.Y)
					m.refreshContent()
				}
				return m, nil
			case tea.MouseActionRelease:
				if m.selActive {
					if m.inViewport(msg.Y) {
						m.selCur = m.contentPos(msg.X, msg.Y)
					}
					m.copySelection()
				}
				return m, nil
			}
		}
		return m, nil
	}

	var cmd tea.Cmd
	if m.state == stateChat {
		before := m.input.Value()
		m.input, cmd = m.input.Update(msg)
		m.handlePromptContentChange(before)
	}
	return m, cmd
}

func (m Model) handleAgentEvent(e agent.Event) (tea.Model, tea.Cmd) {
	cmds := []tea.Cmd{listenAgent(m.agent.Events)}
	if e.Depth > 0 {
		m.handleNestedEvent(e)
		return m, tea.Batch(cmds...)
	}
	switch e.Kind {
	case agent.EventRoute:
		m.turnConsumed = true
		m.flushPendingQueue()
		m.currentModel = e.Model
		m.routerInfo = fmt.Sprintf("%s %.2f", e.Router, e.Confidence)
		route := fmt.Sprintf("◈ %s · %s", e.Model, m.routerInfo)
		if e.Reason != "" {
			route += " · " + truncate(e.Reason, 80)
		}
		line := indentLines(routeStyle.Render(route), statusIndent)
		m.blocks = append(m.blocks, line)
		m.refreshContent()
	case agent.EventCompaction:
		line := indentLines(compactionStyle.Render(fmt.Sprintf("◈ context compacted (%s → %s tokens)", formatTokensK(e.TokensBefore), formatTokensK(e.TokensAfter))), statusIndent)
		m.blocks = append(m.blocks, line)
		m.refreshContent()
	case agent.EventKickoff:
		m.personaActivity = nil
		m.refreshContent()
	case agent.EventDelta:
		m.stream.WriteString(e.Text)
		m.currentModel = e.Model
		m.refreshContent()
	case agent.EventToolStart:
		if md := renderMarkdown(m.stream.String(), m.mdWidth, m.dark); md != "" {
			m.blocks = append(m.blocks, md)
		}
		line := indentLines(toolStyle.Render(fmt.Sprintf("▶ %s(%s)", e.Tool, firstLine(e.Args, 100))), statusIndent)
		m.blocks = append(m.blocks, line)
		if e.Tool == taskTool {
			m.subagentActive = true
		}
		m.stream.Reset()
		m.resetLiveBlock()
		m.refreshContent()
	case agent.EventToolOutput:
		m.appendLiveOutput(e.Text)
		m.refreshContent()
	case agent.EventToolResult:
		m.resetLiveBlock()
		block := renderToolResult(e.Result, e.Tool, statusIndent)
		m.blocks = append(m.blocks, block)
		if block := renderDiffBlock(e.Diff); block != "" {
			m.blocks = append(m.blocks, block)
		}
		if e.Tool == taskTool {
			m.subagentActive = false
		}
		m.refreshContent()
	case agent.EventConfirm:
		ev := e
		m.pendingConfirm = &ev
		m.state = stateConfirm
		m.follow = true
		m.refreshContent()
	case agent.EventAskUser:
		ev := e
		m.pendingAsk = &ev
		m.ask = newAskWizard(e.Questions, m.width)
		m.state = stateAsk
	case agent.EventTurnDone:
		m.sentAttachments = nil
		turnCost := e.SessionCost - m.sessionCost
		m.sessionCost = e.SessionCost
		m.lastTPS = e.TPS
		if md := renderMarkdown(m.stream.String(), m.mdWidth, m.dark); md != "" {
			m.blocks = append(m.blocks, md)
		}
		meta := indentLines(metaMarkStyle.Render("◇ ")+metaStyle.Render(turnMeta(e, turnCost, m.routerInfo)), statusIndent)
		m.blocks = append(m.blocks, meta)
		m.stream.Reset()
		m.busy = false
		m.subagentActive = false
		m.refreshContent()
	case agent.EventTurnAborted:
		m.sentAttachments = nil
		if md := renderMarkdown(m.stream.String(), m.mdWidth, m.dark); md != "" {
			m.blocks = append(m.blocks, md)
		}
		meta := indentLines(abortMarkStyle.Render("⊘ ")+metaStyle.Render(abortMeta(e)), statusIndent)
		m.blocks = append(m.blocks, meta)
		m.stream.Reset()
		m.resetLiveBlock()
		m.busy = false
		m.subagentActive = false
		m.refreshContent()
	case agent.EventError:
		if !m.turnConsumed && len(m.sentAttachments) > 0 {
			m.pendingAttachments = append(m.pendingAttachments, m.sentAttachments...)
			m.fitViewportHeight()
		}
		m.sentAttachments = nil
		if md := renderMarkdown(m.stream.String(), m.mdWidth, m.dark); md != "" {
			m.blocks = append(m.blocks, md)
		}
		m.blocks = append(m.blocks, errorBox(e.Text))
		m.stream.Reset()
		m.resetLiveBlock()
		m.busy = false
		m.subagentActive = false
		m.refreshContent()
	}
	return m, tea.Batch(cmds...)
}

func (m *Model) handleNestedEvent(e agent.Event) {
	switch e.Kind {
	case agent.EventRoute:
		m.blocks = append(m.blocks, indentLines(nestedStyle.Render(nestedPrefix(e.Depth)+fmt.Sprintf("◈ %s · %s %.2f", e.Model, e.Router, e.Confidence)), statusIndent))
	case agent.EventToolStart:
		m.blocks = append(m.blocks, indentLines(nestedStyle.Render(nestedPrefix(e.Depth)+fmt.Sprintf("▶ %s(%s)", e.Tool, firstLine(e.Args, 100))), statusIndent))
		if e.Agent != "" {
			if m.personaActivity == nil {
				m.personaActivity = make(map[string]string)
			}
			m.personaActivity[e.Agent] = fmt.Sprintf("%s(%s)", e.Tool, firstLine(e.Args, 100))
		}
	case agent.EventToolResult:
		block := renderNestedToolResult(e.Result, e.Depth, statusIndent)
		m.blocks = append(m.blocks, block)
	case agent.EventConfirm:
		ev := e
		m.pendingConfirm = &ev
		m.state = stateConfirm
		m.follow = true
		m.refreshContent()
		return
	}
	m.refreshContent()
}

func nestedPrefix(depth int) string {
	if depth <= 0 {
		return ""
	}
	return strings.Repeat("  ", depth)
}

func (m *Model) resetLiveBlock() {
	m.liveLines = nil
	m.liveOmitted = 0
}

func (m *Model) appendLiveOutput(text string) {
	m.liveLines = append(m.liveLines, strings.Split(text, "\n")...)
	if len(m.liveLines) <= liveBlockMaxLines {
		return
	}
	overflow := len(m.liveLines) - liveBlockMaxLines
	m.liveOmitted += overflow
	kept := make([]string, liveBlockMaxLines)
	copy(kept, m.liveLines[overflow:])
	m.liveLines = kept
}

func (m Model) renderLiveBlock() string {
	if len(m.liveLines) == 0 {
		return ""
	}
	var b strings.Builder
	if m.liveOmitted > 0 {
		b.WriteString(resultStyle.Render(fmt.Sprintf("… +%d lines", m.liveOmitted)))
		b.WriteString("\n")
	}
	for i, line := range m.liveLines {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(resultStyle.Render(line))
	}
	return indentLines(b.String(), statusIndent)
}

func turnMeta(e agent.Event, cost float64, routerInfo string) string {
	parts := []string{e.Model}
	if routerInfo != "" {
		parts = append(parts, routerInfo)
	}
	if e.TPS > 0 {
		parts = append(parts, fmt.Sprintf("%.0f tok/s", e.TPS))
	}
	if cost > 0 {
		parts = append(parts, formatCost(cost))
	}
	return strings.Join(parts, " · ")
}

func abortMeta(e agent.Event) string {
	parts := []string{"interrompido"}
	if e.Model != "" {
		parts = append(parts, e.Model)
	}
	return strings.Join(parts, " · ")
}

func formatTokensK(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}

const maxToolResultLines = 40
const toolResultEdgeLines = 20

func renderToolResult(result string, tool string, indent int) string {
	if result == "" {
		return indentLines(resultStyle.Render("↳ (empty)"), indent)
	}
	lines := strings.Split(result, "\n")
	if len(lines) <= maxToolResultLines {
		return indentLines(resultStyle.Render("↳ "+result), indent)
	}
	// Truncate the middle
	var b strings.Builder
	for _, line := range lines[:toolResultEdgeLines] {
		b.WriteString(line)
		b.WriteString("\n")
	}
	omitted := len(lines) - maxToolResultLines
	b.WriteString(fmt.Sprintf("… +%d more lines …", omitted))
	b.WriteString("\n")
	tail := lines[len(lines)-toolResultEdgeLines:]
	for i, line := range tail {
		b.WriteString(line)
		if i < len(tail)-1 {
			b.WriteString("\n")
		}
	}
	return indentLines(resultStyle.Render("↳ "+b.String()), indent)
}

func renderNestedToolResult(result string, depth int, indent int) string {
	if result == "" {
		return indentLines(nestedStyle.Render(nestedPrefix(depth)+"  ↳ (empty)"), indent)
	}
	lines := strings.Split(result, "\n")
	prefix := nestedPrefix(depth)
	var b strings.Builder
	maxLines := maxToolResultLines
	if len(lines) <= maxLines {
		for i, line := range lines {
			if i == 0 {
				b.WriteString(nestedStyle.Render(prefix + "  ↳ " + line))
			} else {
				b.WriteString(nestedStyle.Render(prefix + "    " + line))
			}
			if i < len(lines)-1 {
				b.WriteString("\n")
			}
		}
		return indentLines(b.String(), indent)
	}
	// Truncate the middle
	for i, line := range lines[:toolResultEdgeLines] {
		if i == 0 {
			b.WriteString(nestedStyle.Render(prefix + "  ↳ " + line))
		} else {
			b.WriteString(nestedStyle.Render(prefix + "    " + line))
		}
		b.WriteString("\n")
	}
	omitted := len(lines) - maxLines
	b.WriteString(nestedStyle.Render(prefix + "    … +" + fmt.Sprint(omitted) + " more lines …"))
	b.WriteString("\n")
	for i, line := range lines[len(lines)-toolResultEdgeLines:] {
		b.WriteString(nestedStyle.Render(prefix + "    " + line))
		if i < toolResultEdgeLines-1 {
			b.WriteString("\n")
		}
	}
	return indentLines(b.String(), indent)
}

func renderDiffBlock(diff []tools.DiffLine) string {
	if len(diff) == 0 {
		return ""
	}
	var b strings.Builder
	if len(diff) > maxDiffVisibleLines {
		writeDiffLines(&b, diff[:diffEdgeLines])
		b.WriteString("\n")
		b.WriteString(diffContextStyle.Render(fmt.Sprintf("… %d more lines …", len(diff)-maxDiffVisibleLines)))
		b.WriteString("\n")
		writeDiffLines(&b, diff[len(diff)-diffEdgeLines:])
		return indentLines(b.String(), statusIndent)
	}
	writeDiffLines(&b, diff)
	return indentLines(b.String(), statusIndent)
}

func writeDiffLines(b *strings.Builder, lines []tools.DiffLine) {
	for i, d := range lines {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(renderDiffLine(d))
	}
}

func renderDiffLine(d tools.DiffLine) string {
	switch d.Kind {
	case '+':
		return diffAddedStyle.Render("+" + d.Text)
	case '-':
		return diffRemovedStyle.Render("-" + d.Text)
	default:
		return diffContextStyle.Render(" " + d.Text)
	}
}

func (m Model) handleChatKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.copyFlash = ""
	if m.bgOpen {
		switch msg.String() {
		case "tab", "enter":
			return m.selectBg()
		case "esc", "q":
			m.closeBgPopup()
			return m, nil
		case "up":
			if n := len(m.bgEntries()); n > 0 {
				m.bgSelected = (m.bgSelected - 1 + n) % n
			}
			return m, nil
		case "down":
			if n := len(m.bgEntries()); n > 0 {
				m.bgSelected = (m.bgSelected + 1) % n
			}
			return m, nil
		}
		return m, nil
	}
	if m.modeOpen {
		switch msg.String() {
		case "tab", "enter":
			return m.selectMode()
		case "esc":
			m.closeModePopup()
			return m, nil
		case "up":
			if n := len(modeOptions); n > 0 {
				m.modeSelected = (m.modeSelected - 1 + n) % n
			}
			return m, nil
		case "down":
			if n := len(modeOptions); n > 0 {
				m.modeSelected = (m.modeSelected + 1) % n
			}
			return m, nil
		}
	}
	if m.modelOpen {
		switch msg.String() {
		case "tab", "enter":
			return m.selectModel()
		case "esc":
			m.closeModelPopup()
			return m, nil
		case "up":
			if n := len(m.modelChoices()); n > 0 {
				m.modelSelected = (m.modelSelected - 1 + n) % n
			}
			return m, nil
		case "down":
			if n := len(m.modelChoices()); n > 0 {
				m.modelSelected = (m.modelSelected + 1) % n
			}
			return m, nil
		}
	}
	if m.mentionOpen {
		switch msg.String() {
		case "tab", "enter":
			m.completeMention()
			return m, nil
		case "esc":
			m.closeMentionPopup()
			return m, nil
		case "up":
			if n := len(m.mentionItems); n > 0 {
				m.mentionSelected = (m.mentionSelected - 1 + n) % n
			}
			return m, nil
		case "down":
			if n := len(m.mentionItems); n > 0 {
				m.mentionSelected = (m.mentionSelected + 1) % n
			}
			return m, nil
		}
	}
	if m.cmdOpen {
		switch msg.String() {
		case "tab", "enter":
			m.completeCommand()
			return m, nil
		case "esc":
			m.closeCommandPopup()
			return m, nil
		case "up":
			if n := len(m.cmdItems); n > 0 {
				m.cmdSelected = (m.cmdSelected - 1 + n) % n
			}
			return m, nil
		case "down":
			if n := len(m.cmdItems); n > 0 {
				m.cmdSelected = (m.cmdSelected + 1) % n
			}
			return m, nil
		}
	}
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "alt+tab":
		return m.togglePermission()
	case "tab":
		if strings.TrimSpace(m.input.Value()) == "" {
			return m.togglePermission()
		}
	case "esc":
		if m.busy {
			m.agent.Cancel()
		}
		return m, nil
	case "pgup", "ctrl+alt+u":
		m.scrollUp(m.vp.Height / 2)
		return m, nil
	case "pgdown", "ctrl+alt+d":
		m.scrollDown(m.vp.Height / 2)
		return m, nil
	case "ctrl+alt+y":
		m.scrollUp(1)
		return m, nil
	case "ctrl+alt+e":
		m.scrollDown(1)
		return m, nil
	case "ctrl+g", "home":
		m.vp.GotoTop()
		m.follow = false
		return m, nil
	case "ctrl+alt+g", "end":
		m.vp.GotoBottom()
		m.follow = true
		return m, nil
	case "enter":
		value := strings.TrimSpace(m.input.Value())
		if m.pendingConfirm != nil {
			// If a confirmation is pending, route to confirm handler instead
			// of sending this as a user message.
			return m.handleConfirmKey(msg)
		}
		m.input.SetValue("")
		m.histIdx = -1
		m.fitPromptHeight()
		m.fitViewportHeight()
		if value == "" {
			return m, nil
		}
		if strings.HasPrefix(value, "/") {
			return m.handleCommand(value)
		}
		if m.busy {
			if m.agent.Mode() == "squad" {
				return m.enqueueUserMessage(value)
			}
			m.blocks = append(m.blocks, warningStyle.Render("busy — wait for the current task to finish"))
			m.refreshContent()
			return m, nil
		}
		expanded, warnings := ExpandMentions(value)
		m.mentionWarnings = warnings
		m.blocks = append(m.blocks, userBlock(value, m.pendingAttachments))
		m.pushPromptHistory(value)
		m.busy = true
		m.sentAttachments = nil
		m.turnConsumed = false
		if len(m.pendingAttachments) == 0 {
			m.agent.Run(expanded)
		} else {
			m.agent.RunWithAttachments(expanded, attachmentParts(expanded, m.pendingAttachments), attachmentMeta(m.pendingAttachments))
			m.sentAttachments = m.pendingAttachments
			m.pendingAttachments = nil
			m.fitViewportHeight()
		}
		m.refreshContent()
		return m, m.spin.Tick
	case "shift+enter", "alt+enter", "ctrl+j":
		before := m.input.Value()
		m.input.InsertString("\n")
		m.handlePromptContentChange(before)
		m.refreshSuggestions()
		return m, nil
	case "up", "down":
		if m.navigateHistory(msg.String() == "up") {
			return m, nil
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.refreshSuggestions()
		return m, cmd
	}
	var cmd tea.Cmd
	before := m.input.Value()
	m.input, cmd = m.input.Update(msg)
	m.handlePromptContentChange(before)
	m.refreshSuggestions()
	return m, cmd
}

func (m *Model) handlePromptContentChange(before string) {
	if m.input.Value() == before {
		return
	}
	m.histIdx = -1
	m.fitPromptHeight()
	m.fitViewportHeight()
}

func (m Model) chatWidth() int {
	return m.width - m.sidebarWidth()
}

func (m *Model) fitChatColumn() {
	w := m.chatWidth()
	if w > 6 {
		m.mdWidth = w - 6
	}
	if iw := w - 2*chatInset - 6; iw > 0 {
		m.input.MaxWidth = iw
		m.input.SetWidth(iw)
	}
	if vw := maxInt(w-2*chatInset, 1); m.vp.Width != vw {
		m.vp.Width = vw
	}
}

func (m *Model) fitPromptHeight() {
	h := max(defaultPromptHeight, min(m.input.LineCount(), maxPromptHeight))
	if h != m.input.Height() {
		m.input.SetHeight(h)
	}
}

func (m *Model) viewportHeight() int {
	chrome := viewChromeRows
	if len(m.pendingAttachments) > 0 {
		chrome++
	}
	return max(minViewportRows, m.height-m.input.Height()-chrome)
}

func (m *Model) fitViewportHeight() {
	if h := m.viewportHeight(); h != m.vp.Height {
		m.vp.Height = h
		if m.follow {
			m.vp.GotoBottom()
		} else {
			m.vp.SetYOffset(m.vp.YOffset)
		}
	}
}

func (m *Model) pushPromptHistory(prompt string) {
	m.promptHistory = append(m.promptHistory, prompt)
	if len(m.promptHistory) > maxPromptHistory {
		m.promptHistory = m.promptHistory[len(m.promptHistory)-maxPromptHistory:]
	}
}

func (m *Model) enqueueUserMessage(text string) (tea.Model, tea.Cmd) {
	m.agent.EnqueueUserMessage(text)
	m.pendingUserQueue = append(m.pendingUserQueue, text)
	m.blocks = append(m.blocks, userBlock(text, nil))
	m.blocks = append(m.blocks, resultStyle.Render("◷ queued for the squad — consumed between convocations"))
	m.pushPromptHistory(text)
	m.refreshContent()
	return m, nil
}

func (m *Model) flushPendingQueue() {
	if len(m.pendingUserQueue) == 0 {
		return
	}
	for range m.pendingUserQueue {
		m.blocks = append(m.blocks, successStyle.Render("✓ squad consumed the queued message"))
	}
	m.pendingUserQueue = nil
}

func (m *Model) navigateHistory(up bool) bool {
	if len(m.promptHistory) == 0 {
		return false
	}
	if m.histIdx < 0 {
		if !up || m.input.Value() != "" {
			return false
		}
		m.histIdx = len(m.promptHistory) - 1
	} else if up {
		m.histIdx = max(0, m.histIdx-1)
	} else {
		m.histIdx++
		if m.histIdx >= len(m.promptHistory) {
			m.histIdx = -1
		}
	}
	if m.histIdx < 0 {
		m.input.SetValue("")
	} else {
		m.input.SetValue(m.promptHistory[m.histIdx])
	}
	m.closeMentionPopup()
	m.closeCommandPopup()
	m.fitPromptHeight()
	m.fitViewportHeight()
	return true
}

func (m *Model) closeMentionPopup() {
	m.mentionOpen = false
	m.mentionItems = nil
	m.mentionSelected = 0
	m.mentionPrefix = ""
	m.mentionAllItems = nil
}

func (m *Model) refreshMentionSuggestions() {
	before := textBeforeCursor(m.input)
	prefix, ok := mentionPrefix(before)
	if !ok {
		m.closeMentionPopup()
		m.mentionPrefix = ""
		return
	}
	if prefix == m.mentionPrefix && m.mentionOpen {
		return
	}
	if len(m.mentionAllItems) == 0 {
		if entries, err := os.ReadDir("."); err == nil {
			var all []string
			collectAll("", entries, &all)
			sort.Strings(all)
			m.mentionAllItems = all
		}
	}
	m.mentionPrefix = prefix
	m.mentionItems = mentionSuggestions(prefix, m.mentionAllItems)
	if len(m.mentionItems) == 0 {
		m.closeMentionPopup()
		return
	}
	m.mentionOpen = true
	m.mentionSelected = 0
}

func (m *Model) completeMention() {
	if !m.mentionOpen || len(m.mentionItems) == 0 {
		return
	}
	value := m.input.Value()
	before := textBeforeCursor(m.input)
	prefix, ok := mentionPrefix(before)
	if !ok {
		return
	}
	item := m.mentionItems[m.mentionSelected]
	completed := before[:len(before)-len(prefix)-1] + "@" + item
	next := completed + value[len(before):]
	m.input.SetValue(next)
	m.setPromptCursor(next, len(completed))
	m.histIdx = -1
	m.closeMentionPopup()
}

func (m *Model) setPromptCursor(value string, offset int) {
	row, col := promptRowCol(value, offset)
	for m.input.Line() > row {
		m.input.CursorUp()
	}
	m.input.SetCursor(col)
}

func promptRowCol(value string, offset int) (int, int) {
	seen := 0
	row := 0
	for _, line := range strings.Split(value, "\n") {
		if offset <= seen+len(line) {
			return row, len([]rune(line[:max(0, offset-seen)]))
		}
		seen += len(line) + 1
		row++
	}
	return row, 0
}

func textBeforeCursor(input textarea.Model) string {
	value := input.Value()
	lines := strings.Split(value, "\n")
	row := input.Line()
	if row >= len(lines) {
		row = len(lines) - 1
	}
	info := input.LineInfo()
	col := info.StartColumn + info.ColumnOffset
	runes := []rune(lines[row])
	if col < 0 || col > len(runes) {
		col = len(runes)
	}
	before := strings.Join(lines[:row], "\n")
	if row > 0 {
		before += "\n"
	}
	return before + string(runes[:col])
}

func mentionSuggestions(prefix string, allItems []string) []string {
	items := prefixFilter(allItems, prefix)
	if len(items) > maxMentionSuggestions {
		items = items[:maxMentionSuggestions]
	}
	return items
}

func collectAll(base string, entries []os.DirEntry, items *[]string) {
	for _, entry := range entries {
		name := entry.Name()
		full := base + name
		if entry.IsDir() {
			if project.SkipDir(name) {
				continue // skip noise dirs entirely
			}
			hidden := isHiddenDir(name)
			sub, err := os.ReadDir(full)
			if err == nil {
				collectAll(full+string(filepath.Separator), sub, items)
			}
			if !hidden {
				*items = append(*items, full)
			}
		} else {
			*items = append(*items, full)
		}
	}
}

func prefixFilter(items []string, prefix string) []string {
	if prefix == "" {
		return items
	}
	dirFilter := prefix
	if strings.HasSuffix(dirFilter, string(filepath.Separator)) {
		dirFilter = strings.TrimSuffix(dirFilter, string(filepath.Separator))
	}
	var out []string
	for _, item := range items {
		if strings.HasPrefix(item, dirFilter) {
			out = append(out, item)
		}
	}
	return out
}

func isHiddenDir(name string) bool {
	return strings.HasPrefix(name, ".")
}

func (m Model) mentionPopupView() string {
	if !m.mentionOpen || len(m.mentionItems) == 0 {
		return ""
	}
	var b strings.Builder
	for i, item := range m.mentionItems {
		if i > 0 {
			b.WriteString("\n")
		}
		if i == m.mentionSelected {
			b.WriteString(mentionSelectedStyle.Render("▸ " + item))
		} else {
			b.WriteString(mentionItemStyle.Render("  " + item))
		}
	}
	return mentionPopupStyle.Render(b.String())
}

func (m Model) handleCommand(cmdline string) (tea.Model, tea.Cmd) {
	parts := strings.Fields(cmdline)
	cmd := parts[0]
	switch cmd {
	case "/quit", "/exit":
		return m, tea.Quit
	case "/help":
		lines := []string{
			"/config — configure gateway and API keys",
			"/router [status|jev|laya|on|off] — show state or switch the routing engine",
			"/rtk [status|on|off] — rtk token compression for bash output",
			"/model <name> — pin a model, persisted across restarts · /model auto — let the router decide",
			"/mode — switch between sdd and squad modes",
			"tab / alt+tab — switch between plan (research only) and build (full toolset)",
			"/bg — background processes",
			"/image <path> — attach an image · /image — list pending · /unimage <n> — remove",
			"/clear — clear the conversation",
			"/help — this help",
			"/quit, /exit — exit",
		}
		if extra := kspecHelpLines(m.kspecStore); len(extra) > 0 {
			lines = append(lines, "")
			lines = append(lines, extra...)
		}
		m.blocks = append(m.blocks, helpStyle.Render(strings.Join(lines, "\n")))
		m.refreshContent()
		return m, nil
	case "/clear":
		if m.busy {
			m.blocks = append(m.blocks, warningStyle.Render("busy — wait for the current task to finish"))
			m.refreshContent()
			return m, nil
		}
		m.agent.Reset()
		m.blocks = append(m.blocks, resultStyle.Render("conversation cleared"))
		m.refreshContent()
		return m, nil
	case "/config":
		m.cfgInputs = newConfigInputs(m.cfg)
		m.cfgFocus = 0
		m.cfgError = ""
		for i := range m.cfgInputs {
			m.cfgInputs[i].Blur()
		}
		m.cfgInputs[0].Focus()
		m.state = stateConfig
		return m, nil
	case "/router":
		return m.handleRouterCommand(strings.TrimSpace(strings.TrimPrefix(cmdline, cmd)))
	case "/rtk":
		return m.handleRtkCommand(strings.TrimSpace(strings.TrimPrefix(cmdline, cmd)))
	case "/mode":
		m.openModePopup()
		return m, nil
	case "/bg":
		return m.handleBgCommand()
	case "/model":
		return m.handleModelCommand(strings.TrimSpace(strings.TrimPrefix(cmdline, cmd)))
	case "/image":
		arg := strings.TrimSpace(strings.TrimPrefix(cmdline, cmd))
		if arg == "" {
			m.listPendingAttachments()
		} else {
			m.attachImage(arg)
		}
		m.refreshContent()
		return m, nil
	case "/unimage":
		if len(parts) < 2 {
			m.blocks = append(m.blocks, errorBox("/unimage <n> — n is the attachment number (see /image)"))
			m.refreshContent()
			return m, nil
		}
		m.removeAttachment(parts[1])
		m.refreshContent()
		return m, nil
	default:
		if strings.HasPrefix(cmd, kspecCommandPrefix) {
			return m.handleKspecCommand(cmdline)
		}
		m.blocks = append(m.blocks, errorBox("unknown command "+cmd+" — /help"))
		m.refreshContent()
		return m, nil
	}
}

func (m *Model) attachImage(path string) {
	info, err := os.Stat(path)
	if err != nil {
		m.attachmentError("cannot attach " + path + ": " + err.Error())
		return
	}
	if info.IsDir() {
		m.attachmentError("cannot attach " + path + ": not a file")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	mime, ok := imageMimes[ext]
	if !ok {
		label := ext
		if label == "" {
			label = "(no extension)"
		}
		m.attachmentError("unsupported image format " + label + " — allowed: png, jpg, jpeg, gif, webp")
		return
	}
	if info.Size() > maxAttachmentBytes {
		m.attachmentError(fmt.Sprintf("%s is %s — the limit is 5MB", filepath.Base(path), formatBytes(info.Size())))
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		m.attachmentError("cannot read " + path + ": " + err.Error())
		return
	}
	m.pendingAttachments = append(m.pendingAttachments, attachment{
		name:    filepath.Base(path),
		size:    info.Size(),
		dataURI: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
	})
	m.fitViewportHeight()
}

func (m *Model) attachmentError(msg string) {
	m.blocks = append(m.blocks, errorBox(msg))
}

func (m *Model) listPendingAttachments() {
	if len(m.pendingAttachments) == 0 {
		m.blocks = append(m.blocks, resultStyle.Render("no pending attachments — /image <path> to attach one"))
		return
	}
	lines := make([]string, 0, len(m.pendingAttachments))
	for i, att := range m.pendingAttachments {
		lines = append(lines, fmt.Sprintf("%d. %s (%s)", i+1, att.name, formatBytes(att.size)))
	}
	m.blocks = append(m.blocks, resultStyle.Render(strings.Join(lines, "\n")))
}

func (m *Model) removeAttachment(arg string) {
	n, err := strconv.Atoi(arg)
	if err != nil {
		m.attachmentError("/unimage <n> — n must be the attachment number (see /image)")
		return
	}
	if n < 1 || n > len(m.pendingAttachments) {
		m.attachmentError(fmt.Sprintf("no attachment %d — %d pending (see /image)", n, len(m.pendingAttachments)))
		return
	}
	removed := m.pendingAttachments[n-1]
	m.pendingAttachments = append(m.pendingAttachments[:n-1], m.pendingAttachments[n:]...)
	m.blocks = append(m.blocks, resultStyle.Render("removed "+removed.name))
	m.fitViewportHeight()
}

func renderAttachmentChips(atts []attachment) string {
	if len(atts) == 0 {
		return ""
	}
	chips := make([]string, len(atts))
	for i, att := range atts {
		chips[i] = chipStyle.Render(fmt.Sprintf("▣ %s ×", att.name))
	}
	return strings.Join(chips, " ")
}

func userBlock(text string, atts []attachment) string {
	if len(atts) == 0 {
		return userBoxStyle.Render(text)
	}
	return userBoxStyle.Render(text + "\n" + renderAttachmentChips(atts))
}

func errorBox(text string) string {
	return errorBoxStyle.Render(text)
}

func attachmentParts(text string, atts []attachment) []llm.ContentPart {
	parts := make([]llm.ContentPart, 0, len(atts)+1)
	parts = append(parts, llm.ContentPart{Type: "text", Text: text})
	for _, att := range atts {
		parts = append(parts, llm.ContentPart{Type: "image_url", ImageURL: &llm.ImageURL{URL: att.dataURI}})
	}
	return parts
}

func attachmentMeta(atts []attachment) []session.AttachmentMeta {
	if len(atts) == 0 {
		return nil
	}
	meta := make([]session.AttachmentMeta, len(atts))
	for i, att := range atts {
		meta[i] = session.AttachmentMeta{Name: att.name, Size: att.size}
	}
	return meta
}

func formatBytes(n int64) string {
	const kb = 1024
	const mb = kb * 1024
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1fMB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.1fKB", float64(n)/kb)
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func (m Model) handleConfigKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.state = stateChat
		return m, nil
	case "tab", "down":
		m.cfgInputs[m.cfgFocus].Blur()
		m.cfgFocus = (m.cfgFocus + 1) % len(m.cfgInputs)
		return m, m.cfgInputs[m.cfgFocus].Focus()
	case "shift+tab", "up":
		m.cfgInputs[m.cfgFocus].Blur()
		m.cfgFocus = (m.cfgFocus - 1 + len(m.cfgInputs)) % len(m.cfgInputs)
		return m, m.cfgInputs[m.cfgFocus].Focus()
	case "enter":
		if m.cfgFocus < len(m.cfgInputs)-1 {
			m.cfgInputs[m.cfgFocus].Blur()
			m.cfgFocus++
			return m, m.cfgInputs[m.cfgFocus].Focus()
		}
		return m.saveConfig()
	}
	var cmd tea.Cmd
	m.cfgInputs[m.cfgFocus], cmd = m.cfgInputs[m.cfgFocus].Update(msg)
	return m, cmd
}

func (m Model) saveConfig() (tea.Model, tea.Cmd) {
	model := strings.TrimSpace(m.cfgInputs[7].Value())
	if model != "" {
		if _, ok := m.catalog.Get(model); !ok {
			m.cfgError = "unknown model " + model + " — not in catalog"
			return m, nil
		}
	}
	engine := strings.TrimSpace(m.cfgInputs[8].Value())
	if engine != "" && engine != router.EngineJev && engine != router.EngineLaya {
		m.cfgError = "unknown router engine " + engine + " — jev or laya"
		return m, nil
	}
	if engine == router.EngineLaya && m.laya == nil {
		m.cfgError = "laya engine ainda não disponível"
		return m, nil
	}
	m.cfgError = ""
	backend := strings.TrimSpace(m.cfgInputs[0].Value())
	claudeBin := strings.TrimSpace(m.cfgInputs[1].Value())
	enabled := yesNoToBool(m.cfgInputs[6].Value())
	m.cfg.LLM.Backend = backend
	m.cfg.LLM.ClaudeBin = claudeBin
	m.cfg.LLM.BaseURL = strings.TrimSpace(m.cfgInputs[2].Value())
	m.cfg.LLM.APIKey = strings.TrimSpace(m.cfgInputs[3].Value())
	m.cfg.Typesafe.APIKey = strings.TrimSpace(m.cfgInputs[4].Value())
	m.cfg.LLM.SkipTLSVerify = yesNoToBool(m.cfgInputs[5].Value())
	m.cfg.Typesafe.Enabled = &enabled
	m.cfg.Model = model
	if engine != "" {
		m.cfg.Router.Engine = engine
	}
	if err := m.cfg.Save(); err != nil {
		m.blocks = append(m.blocks, errorBox("failed to save config: "+err.Error()))
	} else {
		m.rebuildAgent()
		if backend == "cli" {
			m.blocks = append(m.blocks, resultStyle.Render("config saved — CLI backend ("+claudeBin+")"))
		} else {
			m.blocks = append(m.blocks, resultStyle.Render("config saved — gateway "+m.cfg.LLM.BaseURL))
		}
	}
	m.state = stateChat
	m.refreshContent()
	return m, nil
}

func (m *Model) rebuildAgent() {
	var llmClient llm.Backend
	if m.cfg.LLM.CLIEnabled() {
		llmClient = llm.NewCLI(m.cfg.LLM.ClaudeBin)
	} else if m.cfg.Ready() {
		llmClient = llm.New(m.cfg.LLM.BaseURL, m.cfg.LLM.APIKey, m.cfg.LLM.SkipTLSVerify)
		llmClient.SetLimits(llm.Limits{
			RequestTimeout:   m.cfg.LLM.RequestTimeoutDuration,
			IdleTimeout:      m.cfg.LLM.IdleTimeoutDuration,
			FirstByteTimeout: m.cfg.LLM.FirstByteTimeoutDuration,
			MaxRetries:       m.cfg.LLM.MaxRetries,
		})
	}
	primary, fallback, err := router.WireWith(router.Options{
		Engine:     m.cfg.Router.Engine,
		Enabled:    m.cfg.Router.RoutingEnabled(),
		JevAPIKey:  m.cfg.Typesafe.APIKey,
		JevEnabled: m.cfg.Typesafe.JevEnabled(),
		FixedModel: m.cfg.Model,
		Laya:       m.laya,
	}, m.catalog)
	if err != nil {
		primary = &router.FixedRouter{Model: m.cfg.Model, Default: m.catalog.DefaultModel}
		fallback = nil
	}
	m.agent.SetLLM(llmClient)
	m.agent.SetRouters(primary, fallback)
	m.agent.SetPinned(m.cfg.Model)
}

func (m Model) handleConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.pendingConfirm == nil {
		m.state = stateChat
		return m, nil
	}
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "y", "Y", "enter":
		// Accept "Permitir", "sim", "y", "yes" and Enter as approval
		value := strings.TrimSpace(strings.ToLower(m.input.Value()))
		m.input.SetValue("")
		m.histIdx = -1
		m.fitPromptHeight()
		m.fitViewportHeight()
		approved := true
		if value != "" && value != "y" && value != "yes" && value != "sim" && value != "permitir" && value != "ok" && value != "confirm" && value != "aprovar" && value != "autorizar" {
			// Non-standard input: treat as denied
			approved = false
		}
		m.pendingConfirm.ApproveCh <- approved
	case "n", "N":
		m.pendingConfirm.ApproveCh <- false
	case "esc":
		m.agent.Cancel()
		m.pendingConfirm.ApproveCh <- false
	default:
		return m, nil
	}
	m.pendingConfirm = nil
	m.state = stateChat
	return m, listenAgent(m.agent.Events)
}

func (m *Model) refreshContent() {
	var b strings.Builder
	if len(m.blocks) == 0 && m.stream.Len() == 0 && len(m.liveLines) == 0 {
		b.WriteString(m.emptyState())
	} else {
		b.WriteString(strings.Join(m.blocks, "\n\n"))
		live := m.renderLiveBlock()
		if live != "" {
			if len(m.blocks) > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(live)
		}
		if m.stream.Len() > 0 {
			if len(m.blocks) > 0 || live != "" {
				b.WriteString("\n\n")
			}
			b.WriteString(m.stream.String())
		}
	}
	m.contentRaw = wrapContent(b.String(), m.vp.Width)
	m.contentPlain = plainLines(m.contentRaw)
	display := m.contentRaw
	if m.selActive {
		display = applySelection(m.contentRaw, m.contentPlain, m.selAnchor, m.selCur)
	}
	m.vp.SetContent(display)
	if m.follow {
		m.vp.GotoBottom()
	}
}

func (m *Model) scrollUp(lines int) {
	m.vp.LineUp(lines)
	m.follow = m.vp.AtBottom()
}

func (m *Model) scrollDown(lines int) {
	m.vp.LineDown(lines)
	m.follow = m.vp.AtBottom()
}

func (m *Model) inViewport(y int) bool {
	return y >= 0 && y < m.vp.Height
}

func (m *Model) contentPos(x, y int) selPos {
	line := m.vp.YOffset + y
	if line < 0 {
		line = 0
	}
	if line >= len(m.contentPlain) {
		line = len(m.contentPlain) - 1
	}
	col := 0
	if line < len(m.contentPlain) {
		col = cellToRuneCol(m.contentPlain[line], x-chatInset)
	}
	return selPos{line: line, col: col}
}

var copyToClipboard = clipboard.Copy

func (m *Model) copySelection() {
	text := selectionText(m.contentPlain, m.selAnchor, m.selCur)
	if strings.TrimSpace(text) == "" {
		return
	}
	if err := copyToClipboard(text); err != nil {
		m.copyFlash = "copy failed: " + err.Error()
		return
	}
	n := len([]rune(text))
	if n == 1 {
		m.copyFlash = "✓ copied 1 char"
	} else {
		m.copyFlash = fmt.Sprintf("✓ copied %d chars", n)
	}
}

func (m Model) emptyState() string {
	var b strings.Builder
	b.WriteString(renderLogo())
	b.WriteString("\n\n")
	engine := m.cfg.Router.Engine
	if engine == "" {
		engine = router.EngineJev
	}
	routerName := "The " + engine + " router"
	if !m.cfg.Ready() {
		b.WriteString(textStyle.Render("No gateway connected."))
		b.WriteString("\n")
		b.WriteString(helpStyle.Render("Run "))
		b.WriteString(primaryStyle.Render("/config"))
		b.WriteString(helpStyle.Render(" to set a base URL and API keys."))
		b.WriteString("\n\n")
		b.WriteString(helpStyle.Render(routerName + " will pick the best model for every single call."))
	} else {
		b.WriteString(textStyle.Render(routerName + " weighs quality, cost and measured speed — then picks the model for every single call."))
		b.WriteString("\n")
		b.WriteString(helpStyle.Render("no model picking · "))
		b.WriteString(primaryStyle.Render("/help"))
		b.WriteString(helpStyle.Render(" for commands · "))
		b.WriteString(primaryStyle.Render("/model <name>"))
		b.WriteString(helpStyle.Render(" to pin"))
	}
	return b.String()
}

func (m Model) hintBar() string {
	width := m.chatWidth()
	left := ""
	if m.busy {
		verb := " thinking"
		if m.subagentActive {
			verb = " subagent running"
		}
		left = m.spin.View() + helpStyle.Render(verb)
	}

	var segments []string
	if m.copyFlash != "" {
		segments = append(segments, successStyle.Render(m.copyFlash))
	}
	if !m.follow {
		segments = append(segments, warningStyle.Render("↑ scrolled")+helpStyle.Render(" · end to jump"))
	}
	if m.busy {
		segments = append(segments, warningStyle.Render("esc to interrupt"))
	}
	if s := m.agent.ActiveSkill(); s != "" {
		segments = append(segments, primaryStyle.Render("skill "+s))
	}
	if m.agent.Permission() == agent.PermissionPlan {
		segments = append(segments, planModeStyle.Render("plan"))
	}
	if n := m.bgCount(); n > 0 {
		segments = append(segments, primaryStyle.Render(fmt.Sprintf("bg %d", n)))
	}
	if seg := m.routingStatusSegment(); seg != "" {
		segments = append(segments, seg)
	}
	model := m.currentModel
	if model == "" {
		model = m.agent.Pinned()
	}
	if model != "" {
		if m.agent.Pinned() != "" {
			model = "⚑ " + model
		}
		segments = append(segments, routeStyle.Render(model))
	}
	if m.sessionCost > 0 {
		segments = append(segments, routeStyle.Render(formatCost(m.sessionCost)))
	}
	if m.lastTPS > 0 {
		segments = append(segments, routeStyle.Render(fmt.Sprintf("%.0f tok/s", m.lastTPS)))
	}
	right := strings.Join(segments, helpStyle.Render(" · "))

	gap := width - 2*chatInset - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return strings.Repeat(" ", chatInset) + left + strings.Repeat(" ", gap) + right
}

func (m Model) routingStatusSegment() string {
	engine := m.cfg.Router.Engine
	if engine == "" {
		engine = router.EngineJev
	}
	if m.cfg.Router.RoutingEnabled() && m.routerEngineReady(engine) {
		return ""
	}
	return warningStyle.Render(engine + " off")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (m Model) View() string {
	if m.width == 0 {
		return "loading…"
	}
	var content string
	switch m.state {
	case stateConfig:
		content = m.configView()
	case stateConfirm:
		content = m.confirmView()
	case stateAsk:
		content = m.askView()
	default:
		chat := m.chatView()
		width := m.sidebarWidth()
		if width <= 0 {
			content = chat
		} else {
			content = lipgloss.JoinHorizontal(lipgloss.Top, chat, m.sidebarView(width))
		}
	}
	return lipgloss.NewStyle().
		Background(colInk).
		Width(m.width).
		Height(m.height).
		Render(forceBackground(content, colInk))
}

func (m Model) chatView() string {
	var b strings.Builder
	b.WriteString(indentLines(m.vp.View(), chatInset))
	b.WriteString("\n\n")
	for _, w := range m.mentionWarnings {
		b.WriteString(indentLines(warningStyle.Render(w), chatInset))
		b.WriteString("\n")
	}
	if popup := m.mentionPopupView(); popup != "" {
		b.WriteString(indentLines(popup, chatInset))
		b.WriteString("\n")
	}
	if popup := m.commandPopupView(); popup != "" {
		b.WriteString(indentLines(popup, chatInset))
		b.WriteString("\n")
	}
	if popup := m.modePopupView(); popup != "" {
		b.WriteString(indentLines(popup, chatInset))
		b.WriteString("\n")
	}
	if popup := m.modelPopupView(); popup != "" {
		b.WriteString(indentLines(popup, chatInset))
		b.WriteString("\n")
	}
	if popup := m.bgPopupView(); popup != "" {
		b.WriteString(indentLines(popup, chatInset))
		b.WriteString("\n")
	}
	if chips := renderAttachmentChips(m.pendingAttachments); chips != "" {
		b.WriteString(indentLines(chips, chatInset))
		b.WriteString("\n")
	}
	b.WriteString(indentLines(cwdStyle.Render(truncate(m.cwd, maxInt(m.chatWidth()-2*chatInset-4, 1))), chatInset))
	b.WriteString("\n")
	b.WriteString(indentLines(m.promptDeckView(), chatInset))
	b.WriteString("\n")
	b.WriteString(m.hintBar())
	return b.String()
}

func (m Model) promptDeckView() string {
	lines := strings.Split(m.input.View(), "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = promptChevronStyle.Render("❯") + " " + lines[i]
		} else {
			lines[i] = "  " + lines[i]
		}
	}
	style := promptDeckStyle
	if m.busy {
		style = promptDeckBusyStyle
	}
	return style.Render(strings.Join(lines, "\n"))
}

func (m Model) configView() string {
	labels := []string{"LLM backend (http/cli)", "Claude binary path", "LiteLLM base URL", "LiteLLM API key", "Typesafe (Jev) API key", "Skip TLS verification (yes/no)", "Jev enabled (yes/no)", "Model", "Router engine (jev/laya)"}
	var b strings.Builder
	b.WriteString(titleStyle.Render("CONFIG"))
	b.WriteString("\n\n")
	for i, input := range m.cfgInputs {
		box := configBoxStyle
		if i == m.cfgFocus {
			box = configFocusStyle
		}
		b.WriteString(labelStyle.Render(labels[i]))
		b.WriteString("\n")
		b.WriteString(box.Render(input.View()))
		b.WriteString("\n\n")
	}
	if m.cfgError != "" {
		b.WriteString(errorBox(m.cfgError))
		b.WriteString("\n\n")
	}
	b.WriteString(helpStyle.Render("tab/↑↓ move · enter next/save · esc cancel"))
	return b.String()
}

func (m Model) confirmView() string {
	if m.pendingConfirm == nil {
		return ""
	}
	e := m.pendingConfirm
	var b strings.Builder
	b.WriteString(warningStyle.Bold(true).Render("Confirm tool execution"))
	b.WriteString("\n\n")
	b.WriteString(toolStyle.Render(fmt.Sprintf("%s(%s)", e.Tool, firstLine(e.Args, 200))))
	b.WriteString("\n\n")
	if block := renderDiffBlock(e.Diff); block != "" {
		b.WriteString(block)
		b.WriteString("\n\n")
	}
	b.WriteString(primaryStyle.Render("y") + helpStyle.Render(" approve · ") + primaryStyle.Render("n") + helpStyle.Render(" decline"))
	return confirmBoxStyle.Render(b.String())
}
