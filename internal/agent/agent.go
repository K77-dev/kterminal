package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kterminal/internal/catalog"
	"kterminal/internal/kspec"
	"kterminal/internal/llm"
	"kterminal/internal/project"
	"kterminal/internal/router"
	"kterminal/internal/rtk"
	"kterminal/internal/session"
	"kterminal/internal/squad"
	"kterminal/internal/telemetry"
	"kterminal/internal/tools"
)

const maxSteps = 50
const skillMaxSteps = 100
const subagentMaxSteps = 20
const subagentTimeout = 10 * time.Minute
const taskToolName = "task"
const subagentSystemPrompt = "You are a subagent handling a focused subtask for a parent agent. Be concise; return only the final result."
const maxStateChars = 4000
const compactionThreshold = 0.7
const preservedTailMessages = 4
const summaryModel = "deepseek-v4.1-flash"
const summaryTurnChars = 2000
const toolResultTruncateChars = 2000

const toolArgsTruncateChars = 2000

const payloadShrinkLimit = 3
const toolOutputThrottle = 50 * time.Millisecond

var errMaxSteps = errors.New("reached max tool steps")

var personaContract = fmt.Sprintf(`

Contribution contract:
- Facts provided in the guidance were already gathered by the maestro; treat them as verified and do not re-read files to confirm them.
- Read only what the guidance does not already cover, and only when needed for your contribution.
- You have a hard limit of %d tool steps. As you approach that limit, stop exploring and write your contribution.
- End with a complete, self-contained contribution.`, subagentMaxSteps)

var errTurnActive = errors.New("agent is running a turn")

type EventKind string

const (
	EventRoute       EventKind = "route"
	EventDelta       EventKind = "delta"
	EventToolStart   EventKind = "tool_start"
	EventToolOutput  EventKind = "tool_output"
	EventToolResult  EventKind = "tool_result"
	EventConfirm     EventKind = "confirm"
	EventAskUser     EventKind = "ask_user"
	EventTurnDone    EventKind = "turn_done"
	EventTurnAborted EventKind = "turn_aborted"
	EventError       EventKind = "error"
	EventCompaction  EventKind = "compaction"
	EventKickoff     EventKind = "kickoff"
)

type AskOption = tools.AskOption

type AskQuestion = tools.AskQuestion

type Event struct {
	Kind          EventKind
	Model         string
	Router        string
	Confidence    float64
	Probabilities map[string]float64
	Reason        string
	Text          string
	Tool          string
	Args          string
	Result        string
	Diff          []tools.DiffLine
	ApproveCh     chan bool
	Questions     []AskQuestion
	AnswerCh      chan []string
	SessionCost   float64
	TPS           float64
	Tokens        int64
	TurnTokens    int64
	TokensBefore  int64
	TokensAfter   int64
	Depth         int
	ParentTool    string
	Agent         string
}

type Agent struct {
	LLM       llm.Backend
	Router    router.Router
	Fallback  router.Router
	Catalog   *catalog.Catalog
	Tools     *tools.Registry
	Session   *session.Writer
	Telemetry *telemetry.Store
	Confirm   bool

	Events            chan Event
	messages          []llm.Message
	turnMessage       llm.Message
	kspecStore        *kspec.Store
	squadStore        *squad.Store
	activeSkill       string
	systemPrompt      string
	mode              string
	permission        string
	projectDir        string
	projectCtxName    string
	projectCtx        string
	projectFiles      []string
	turnDecision      *router.Decision
	modelsCachePath   string
	modelsCacheTTL    time.Duration
	lastPromptTokens  int64
	lastEstimateChars int
	candidates        []catalog.Model
	pinned            string
	sessionCost       float64
	ready             bool
	mu                sync.Mutex
	cancel            context.CancelFunc
	turnActive        bool
	now               func() time.Time
	depth             int
	subagentTimeout   time.Duration
	agentName         string
	persona           *squad.Persona
	userQueue         []string
	turnConvocations  int
	turnTokens        int64
	kickoff           *squad.Kickoff
	squadPins         map[string]string
	squadLimits       squad.Limits
	mesa              *squad.Mesa
	modelHealth       *modelHealth
	rtkDetector       *rtk.Detector
	mcpTools          []tools.Tool
}

func New(llmClient llm.Backend, r router.Router, fallback router.Router, cat *catalog.Catalog, reg *tools.Registry, sess *session.Writer, confirm bool) *Agent {
	return &Agent{
		LLM:             llmClient,
		Router:          r,
		Fallback:        fallback,
		Catalog:         cat,
		Tools:           reg,
		Session:         sess,
		Confirm:         confirm,
		Events:          make(chan Event, 512),
		subagentTimeout: subagentTimeout,
		modelHealth:     newModelHealth(),
		ready:           llmClient != nil,
		now:             time.Now,
	}
}

func (a *Agent) SetPinned(model string) { a.pinned = model }
func (a *Agent) Pinned() string         { return a.pinned }

func (a *Agent) SetLLM(c llm.Backend) {
	a.LLM = c
	a.ready = c != nil
	a.candidates = nil
}

func (a *Agent) IsCLIBackend() bool {
	_, ok := a.LLM.(*llm.CLIClient)
	return ok
}

func (a *Agent) SetRouters(r router.Router, fallback router.Router) {
	a.Router = r
	a.Fallback = fallback
}

func (a *Agent) SetSubagentTimeout(d time.Duration) { a.subagentTimeout = d }

func (a *Agent) SetRtkDetector(det *rtk.Detector) { a.rtkDetector = det }

func (a *Agent) SetMCPTools(tools []tools.Tool) {
	a.mcpTools = tools
}

// AttachProject binds the project directory for context and rules filtering.
func (a *Agent) AttachProject(dir string) {
	a.projectDir = dir
	a.refreshProject()
}

// SetModelsCache enables the gateway model list cache (TTL <= 0 disables it).
func (a *Agent) SetModelsCache(path string, ttl time.Duration) {
	a.modelsCachePath = path
	a.modelsCacheTTL = ttl
}

// refreshProject reloads the project context and file list, rebuilding the
// system prompt only when they changed.
func (a *Agent) refreshProject() {
	if a.projectDir == "" {
		return
	}
	name, content, ok := project.Context(a.projectDir)
	ctxName, ctx := "", ""
	if ok {
		ctxName, ctx = name, content
	}
	files := project.Files(a.projectDir)
	if ctxName == a.projectCtxName && ctx == a.projectCtx && slices.Equal(files, a.projectFiles) {
		return
	}
	a.projectCtxName, a.projectCtx, a.projectFiles = ctxName, ctx, files
	a.rebuildSystemPrompt()
}

func (a *Agent) Reset() {
	a.messages = nil
	a.sessionCost = 0
	a.lastPromptTokens = 0
	a.lastEstimateChars = 0
	a.turnConvocations = 0
	a.turnTokens = 0
	if m := a.currentMesa(); m != nil {
		m.ResetTurn()
	}
	a.ClearSkill()
}

func (a *Agent) SetMessages(messages []llm.Message) {
	a.messages = messages
	a.candidates = nil
	a.sessionCost = 0
	a.lastPromptTokens = 0
	a.lastEstimateChars = 0
}

func (a *Agent) AttachSquad(s *squad.Store) {
	a.squadStore = s
}

func (a *Agent) SetSquadPins(pins map[string]string) {
	a.squadPins = pins
}

func (a *Agent) SetSquadLimits(l squad.Limits) {
	a.squadLimits = l
}

func (a *Agent) SquadStore() *squad.Store {
	return a.squadStore
}

const (
	ModeSDD   = "sdd"
	ModeSquad = "squad"
)

const (
	PermissionBuild = "build"
	PermissionPlan  = "plan"
)

func validMode(mode string) bool {
	return mode == ModeSDD || mode == ModeSquad
}

func validPermission(p string) bool {
	return p == "" || p == PermissionBuild || p == PermissionPlan
}

func (a *Agent) ActivateMode(mode string) error {
	if a.turnRunning() {
		return errTurnActive
	}
	if !validMode(mode) {
		return fmt.Errorf("invalid mode %q: must be %q or %q", mode, ModeSDD, ModeSquad)
	}
	a.mode = mode
	a.rebuildSystemPrompt()
	if mode == ModeSquad {
		a.initMesa()
	}
	return nil
}

func (a *Agent) Mode() string {
	if a.mode == "" {
		return ModeSDD
	}
	return a.mode
}

// SetPermission sets the plan/build permission layer. Empty means build.
func (a *Agent) SetPermission(p string) error {
	if a.turnRunning() {
		return errTurnActive
	}
	if !validPermission(p) {
		return fmt.Errorf("invalid permission %q: must be %q or %q", p, PermissionBuild, PermissionPlan)
	}
	a.permission = p
	a.rebuildSystemPrompt()
	return nil
}

func (a *Agent) Permission() string {
	if a.permission == "" {
		return PermissionBuild
	}
	return a.permission
}

// TogglePermission switches between plan and build in every mode (sdd and
// squad).
func (a *Agent) TogglePermission() (string, error) {
	if a.turnRunning() {
		return "", errTurnActive
	}
	next := PermissionBuild
	if a.Permission() == PermissionBuild {
		next = PermissionPlan
	}
	if err := a.SetPermission(next); err != nil {
		return "", err
	}
	return next, nil
}

func (a *Agent) EnqueueUserMessage(text string) {
	a.mu.Lock()
	a.userQueue = append(a.userQueue, text)
	a.mu.Unlock()
}

func (a *Agent) RegisterKickoff(k squad.Kickoff) {
	a.mu.Lock()
	a.kickoff = &k
	if a.mesa == nil {
		a.mesa = &squad.Mesa{}
	}
	m := a.mesa
	a.mu.Unlock()
	convocations := a.turnConvocations
	m.Reset(k, a.kickoffDisciplines(k))
	for i := 0; i < convocations; i++ {
		m.AddConvocation()
	}
	a.rebuildSystemPrompt()
}

func (a *Agent) kickoffDisciplines(k squad.Kickoff) map[string]string {
	if a.squadStore == nil {
		return nil
	}
	disciplines := make(map[string]string, len(k.Roles))
	for _, role := range k.Roles {
		p, err := a.squadStore.Resolve(role)
		if err != nil {
			continue
		}
		disciplines[role] = p.Discipline
	}
	return disciplines
}

func (a *Agent) currentMesa() *squad.Mesa {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mesa
}

func (a *Agent) initMesa() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mesa == nil {
		a.mesa = &squad.Mesa{}
	}
}

func (a *Agent) Mesa() *squad.Mesa {
	m := a.currentMesa()
	if m == nil {
		return nil
	}
	return m.Clone()
}

func (a *Agent) RestoreMesa(m *squad.Mesa) {
	if m == nil {
		return
	}
	a.mu.Lock()
	a.mesa = m.Clone()
	a.mu.Unlock()
}

func (a *Agent) Kickoff() *squad.Kickoff {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kickoff
}

func (a *Agent) drainUserQueue() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.userQueue) == 0 {
		return nil
	}
	msgs := a.userQueue
	a.userQueue = nil
	return msgs
}

func (a *Agent) emit(e Event) {
	select {
	case a.Events <- e:
	default:
	}
}

func (a *Agent) emitError(msg string) {
	a.emit(Event{Kind: EventError, Text: msg})
	a.Session.Write(session.Event{Type: "error", Error: msg, Depth: a.depth, Agent: a.agentName})
}

func (a *Agent) stepLimit() int {
	if a.depth > 0 {
		return subagentMaxSteps
	}
	if a.activeSkill != "" || a.maestroActive() {
		return skillMaxSteps
	}
	return maxSteps
}

func (a *Agent) writeSnapshot() {
	if a.depth > 0 {
		return
	}
	a.Session.WriteSnapshot(a.messages, a.activeSkill, a.mode, a.permission, a.Mesa())
}

func (a *Agent) Run(userInput string) {
	a.RunWithAttachments(userInput, nil, nil)
}

func (a *Agent) RunWithAttachments(text string, parts []llm.ContentPart, meta []session.AttachmentMeta) {
	if !a.ready {
		a.emitError("no LLM gateway configured — run /config first")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.cancel = cancel
	a.turnActive = true
	a.mu.Unlock()
	a.loop(ctx, llm.Message{Role: "user", Content: text, ContentParts: parts}, meta)
}

func (a *Agent) endTurn() {
	a.mu.Lock()
	a.turnActive = false
	a.mu.Unlock()
	if a.depth == 0 {
		if m := a.currentMesa(); m != nil {
			m.FinishTurn()
		}
	}
}

func (a *Agent) turnRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turnActive
}

func (a *Agent) Cancel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *Agent) RunSync(ctx context.Context, description, guidance string) (string, error) {
	sub := a.newSubagent(description, guidance)
	return a.runSubagent(ctx, sub)
}

func (a *Agent) RunSyncPersona(ctx context.Context, persona squad.Persona, description, guidance string, pinned string, reg *tools.Registry) (string, error) {
	content := description
	if guidance != "" {
		content = description + "\n\n" + guidance
	}
	sub := &Agent{
		LLM:             a.LLM,
		Router:          a.Router,
		Fallback:        a.Fallback,
		Catalog:         a.Catalog,
		Tools:           reg,
		Session:         a.Session,
		Telemetry:       a.Telemetry,
		Confirm:         a.Confirm,
		Events:          make(chan Event, 512),
		depth:           a.depth + 1,
		subagentTimeout: a.subagentTimeout,
		modelHealth:     a.modelHealth,
		ready:           a.LLM != nil,
		now:             a.now,
		agentName:       persona.Name,
		persona:         &persona,
	}
	if pinned != "" {
		sub.pinned = pinned
	}
	sub.messages = []llm.Message{
		{Role: "system", Content: a.buildPersonaPrompt(persona)},
		{Role: "user", Content: content},
	}
	sub.turnMessage = llm.Message{Role: "user", Content: content}
	return a.runSubagent(ctx, sub)
}

func (a *Agent) buildPersonaPrompt(persona squad.Persona) string {
	sections := []string{persona.Prompt}
	if rules := a.personaRules(persona); len(rules) > 0 {
		sections = append(sections, rulesSection(rules))
	}
	sections = append(sections, personaContract)
	return strings.Join(sections, "\n\n")
}

func (a *Agent) personaRules(persona squad.Persona) []kspec.Rule {
	if a.kspecStore == nil {
		return nil
	}
	disciplines := squad.PersonaDisciplines(persona)
	var out []kspec.Rule
	for _, r := range a.kspecStore.Rules() {
		if len(r.Disciplines) == 0 {
			continue
		}
		if squad.MatchesAny(disciplines, r.Disciplines) {
			out = append(out, r)
		}
	}
	return out
}

func (a *Agent) runSubagent(ctx context.Context, sub *Agent) (string, error) {
	timeout := a.subagentTimeout
	if timeout <= 0 {
		timeout = subagentTimeout
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var stalled atomic.Bool
	watchdog := newStallWatchdog(timeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer watchdog.stop()

	drained := make(chan struct{})
	go func() {
		for ev := range sub.Events {
			watchdog.reset()
			ev.Depth = sub.depth
			ev.ParentTool = taskToolName
			if sub.agentName != "" {
				ev.Agent = sub.agentName
				if ev.Kind == EventToolStart || ev.Kind == EventTurnDone {
					if m := a.currentMesa(); m != nil {
						m.ObservePersona(sub.agentName, ev.Model, ev.TurnTokens, ev.SessionCost)
					}
				}
			}
			a.emit(ev)
		}
		close(drained)
	}()

	if err := sub.ensureCandidates(ctx); err != nil {
		close(sub.Events)
		<-drained
		watchdog.stop()
		if stalled.Load() {
			return fmt.Sprintf("error: subtask stalled for %s without progress", timeout), nil
		}
		return "", err
	}
	text, err := sub.runLoop(ctx)
	a.turnTokens += sub.turnTokens
	if m := a.currentMesa(); m != nil && sub.agentName != "" {
		m.AddTokens(sub.turnTokens)
	}
	close(sub.Events)
	<-drained
	watchdog.stop()
	if err != nil {
		if errors.Is(err, errMaxSteps) {
			return maxStepsResult(sub.messages), nil
		}
		if stalled.Load() {
			return fmt.Sprintf("error: subtask stalled for %s without progress", timeout), nil
		}
		return "", err
	}
	return text, nil
}

const partialContributionCap = 2000

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func lastAssistantText(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != "assistant" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		return m.Content
	}
	return ""
}

func maxStepsResult(messages []llm.Message) string {
	excerpt := capRunes(strings.TrimSpace(lastAssistantText(messages)), partialContributionCap)
	if excerpt == "" {
		return fmt.Sprintf("error: subtask exceeded max steps (%d)", subagentMaxSteps)
	}
	return fmt.Sprintf("error: subtask exceeded max steps (%d); partial contribution: %s", subagentMaxSteps, excerpt)
}

type stallWatchdog struct {
	mu     sync.Mutex
	timer  *time.Timer
	window time.Duration
	fire   func()
	done   bool
}

func newStallWatchdog(window time.Duration, fire func()) *stallWatchdog {
	w := &stallWatchdog{window: window, fire: fire}
	w.timer = time.AfterFunc(window, w.trigger)
	return w
}

func (w *stallWatchdog) trigger() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return
	}
	w.done = true
	w.fire()
}

func (w *stallWatchdog) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return
	}
	w.timer.Reset(w.window)
}

func (w *stallWatchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.done = true
	w.timer.Stop()
}

func (a *Agent) newSubagent(description, guidance string) *Agent {
	content := description
	if guidance != "" {
		content = description + "\n\n" + guidance
	}
	sub := &Agent{
		LLM:             a.LLM,
		Router:          a.Router,
		Fallback:        a.Fallback,
		Catalog:         a.Catalog,
		Tools:           tools.NewRegistry(),
		Session:         a.Session,
		Telemetry:       a.Telemetry,
		Confirm:         a.Confirm,
		Events:          make(chan Event, 512),
		depth:           a.depth + 1,
		subagentTimeout: a.subagentTimeout,
		modelHealth:     a.modelHealth,
		ready:           a.LLM != nil,
		now:             a.now,
		rtkDetector:     a.rtkDetector,
	}
	if a.Tools != nil {
		sub.Tools.SetProcMon(a.Tools.ProcMon())
	}
	if a.rtkDetector != nil {
		sub.Tools.SetRtkDetector(a.rtkDetector)
	}
	for _, t := range a.mcpTools {
		sub.Tools.Register(t)
	}
	sub.messages = []llm.Message{
		{Role: "system", Content: a.subagentSystemPromptWithProject()},
		{Role: "user", Content: content},
	}
	sub.turnMessage = llm.Message{Role: "user", Content: content}
	return sub
}

func (a *Agent) AttachTaskTool() {
	if a.depth != 0 {
		return
	}
	a.Tools.Register(tools.Tool{
		Name:     taskToolName,
		Mutating: true,
		Schema: llm.Tool{
			Type: "function",
			Function: llm.Function{
				Name:        taskToolName,
				Description: "Delegate a focused subtask to an isolated subagent and get its final answer. In squad mode, pass persona to convene a squad persona (read-only) instead.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"description": map[string]any{"type": "string", "description": "What the subagent must accomplish"},
						"guidance":    map[string]any{"type": "string", "description": "Optional context, constraints or hints"},
						"persona":     map[string]any{"type": "string", "description": "Convene a squad persona by name (requires a registered kickoff)"},
					},
					"required": []string{"description"},
				},
			},
		},
		Execute: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			description, _ := args["description"].(string)
			guidance, _ := args["guidance"].(string)
			persona, _ := args["persona"].(string)
			if persona == "" && a.planRestricted() {
				return tools.Result{}, errors.New("plan mode: execution handoff is blocked — convene personas to deliberate or switch to build mode to execute")
			}
			if persona != "" {
				text, err := a.convokePersona(ctx, persona, description, guidance)
				if err != nil {
					return tools.Result{}, err
				}
				return tools.Result{Output: text}, nil
			}
			text, err := a.RunSync(ctx, description, guidance)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Output: text}, nil
		},
	})
}

func (a *Agent) convokePersona(ctx context.Context, name, description, guidance string) (string, error) {
	k := a.Kickoff()
	if k == nil {
		return "", fmt.Errorf("no squad kickoff registered: call the %s tool first", tools.SquadKickoffToolName)
	}
	if a.squadStore == nil {
		return "", fmt.Errorf("squad personas unavailable: no squad store attached")
	}
	if !a.roleInKickoff(k, name) {
		return "", fmt.Errorf("persona %q is not part of the registered mesa (%v)", name, k.Roles)
	}
	if a.turnConvocations >= k.MaxConvocations {
		return "", fmt.Errorf("mesa reached its convocation limit (%d): converge and hand off to execution", k.MaxConvocations)
	}
	persona, err := a.squadStore.Resolve(name)
	if err != nil {
		return "", err
	}
	a.turnConvocations++
	m := a.currentMesa()
	if m != nil {
		m.AddConvocation()
		m.StartDeliberation(name)
	}
	guidance = squad.Digest(guidance)
	reg := a.personaRegistry()
	pin := a.personaPin(name)
	text, err := a.RunSyncPersona(ctx, persona, description, guidance, pin, reg)
	if m != nil {
		m.FinishDeliberation(name)
	}
	if err == nil && m != nil {
		text += "\n\n" + m.StatusLine()
	}
	return text, err
}

func (a *Agent) roleInKickoff(k *squad.Kickoff, name string) bool {
	for _, role := range k.Roles {
		if role == name {
			return true
		}
	}
	return false
}

func (a *Agent) personaPin(name string) string {
	if a.squadPins == nil {
		return ""
	}
	return a.squadPins[name]
}

func (a *Agent) personaRegistry() *tools.Registry {
	reg := tools.NewReadOnlyRegistry()
	reg.SetOnGoEdit(a.Tools.OnGoEdit)
	for _, t := range a.mcpTools {
		if !t.Mutating {
			reg.Register(t)
		}
	}
	return reg
}

func (a *Agent) AttachSquadKickoffTool() {
	if a.depth != 0 {
		return
	}
	if a.squadStore == nil {
		return
	}
	limits := a.squadLimits
	if limits.MaxConvocations == 0 && limits.TokenBudget == 0 {
		limits = squad.DefaultLimits()
	}
	a.Tools.Register(tools.SquadKickoffTool(a.squadStore, limits, func(k squad.Kickoff) {
		a.RegisterKickoff(k)
		a.emit(Event{Kind: EventKickoff, Text: formatKickoffText(k)})
	}))
}

func formatKickoffText(k squad.Kickoff) string {
	return fmt.Sprintf("mesa registered: roles=%v max_convocations=%d token_budget=%d exit_criterion=%q — %d-step maestro limit now applies",
		k.Roles, k.MaxConvocations, k.TokenBudget, k.ExitCriterion, skillMaxSteps)
}

func (a *Agent) AttachAskUserTool() {
	if a.depth != 0 {
		return
	}
	a.Tools.Register(tools.AskUserTool(func(questions []AskQuestion, answerCh chan []string) {
		a.emit(Event{Kind: EventAskUser, Questions: questions, AnswerCh: answerCh})
	}))
}

func (a *Agent) loop(ctx context.Context, userMessage llm.Message, meta []session.AttachmentMeta) {
	go func() {
		defer a.endTurn()
		var partial strings.Builder
		a.refreshProject()
		if err := a.ensureCandidates(ctx); err != nil {
			if isAbort(ctx, err) {
				a.abortTurn("", &partial, nil)
				return
			}
			a.emitError(err.Error())
			return
		}
		if ctx.Err() != nil {
			a.abortTurn("", &partial, nil)
			return
		}
		if hasImageParts(userMessage) && len(filterVision(a.candidates)) == 0 {
			a.emitError("no vision-capable model available")
			return
		}
		a.messages = append(a.messages, userMessage)
		a.Session.Write(session.Event{Type: "user", Content: userMessage.Content, Attachments: meta, Depth: a.depth, Agent: a.agentName})
		a.turnMessage = userMessage
		_, _ = a.runLoop(ctx)
	}()
}

func (a *Agent) runLoop(ctx context.Context) (finalText string, err error) {
	userMessage := a.turnMessage
	var partial strings.Builder
	limit := a.stepLimit()
	if a.depth == 0 {
		a.turnConvocations = 0
		a.turnTokens = 0
		if m := a.currentMesa(); m != nil {
			m.ResetTurn()
		}
	}
	for step := 0; step < limit; step++ {
		partial.Reset()
		if a.depth == 0 && a.mode == ModeSquad {
			if msgs := a.drainUserQueue(); len(msgs) > 0 {
				for _, msg := range msgs {
					a.messages = append(a.messages, llm.Message{Role: "user", Content: msg})
					a.Session.Write(session.Event{Type: "user", Content: msg, Depth: a.depth, Agent: a.agentName})
				}
			}
		}
		decision, err := a.decide(ctx, userMessage, step)
		if isAbort(ctx, err) {
			a.abortTurn(decision.Model, &partial, nil)
			return "", ctx.Err()
		}
		if err != nil {
			a.writeSnapshot()
			a.emitError(err.Error())
			return "", err
		}
		a.emit(Event{
			Kind:          EventRoute,
			Model:         decision.Model,
			Router:        decision.Router,
			Confidence:    decision.Confidence,
			Probabilities: decision.Probabilities,
			Reason:        decision.Reason,
		})
		a.Session.Write(session.Event{
			Type:          "route",
			Model:         decision.Model,
			Router:        decision.Router,
			Confidence:    decision.Confidence,
			Probabilities: decision.Probabilities,
			Reason:        decision.Reason,
			Depth:         a.depth,
			Agent:         a.agentName,
		})

		attempts := append([]string{decision.Model}, a.rateLimitFallbacks(decision, hasImageParts(userMessage))...)
		var result llm.StreamResult
		var lastErr error
		for i, name := range attempts {
			model, _ := a.Catalog.Get(name)
			if a.needsCompaction(model.ContextWindow) {
				_ = a.compact(ctx)
			}
			for a.needsCompaction(model.ContextWindow) {
				if !a.truncateOldToolResults() {
					break
				}
			}
			if i > 0 {
				reason := fallbackReason(lastErr)
				a.emit(Event{Kind: EventRoute, Model: name, Router: decision.Router, Reason: reason})
				a.Session.Write(session.Event{Type: "route", Model: name, Router: decision.Router, Reason: reason, Depth: a.depth, Agent: a.agentName})
			}
			onDelta := func(s string) {
				partial.WriteString(s)
				a.emit(Event{Kind: EventDelta, Model: name, Text: s})
			}
			result, err = a.LLM.ChatStream(ctx, name, a.withSystemPrompt(), a.toolDefinitions(), onDelta)
			for shrinks := 0; llm.IsPayloadTooLarge(err) && shrinks < payloadShrinkLimit && a.shrinkPayload(ctx); shrinks++ {
				result, err = a.LLM.ChatStream(ctx, name, a.withSystemPrompt(), a.toolDefinitions(), onDelta)
			}
			if err != nil && llm.IsPayloadTooLarge(err) {
				err = fmt.Errorf("request body exceeds the gateway size limit even after compacting and truncating the context — run /clear, shorten the current message, or raise the gateway's body limit: %w", err)
			}
			if err == nil {
				decision.Model = name
				if a.turnDecision != nil {
					a.turnDecision.Model = name
				}
				break
			}
			lastErr = err
			if isAbort(ctx, err) {
				a.abortTurn(name, &partial, nil)
				return "", ctx.Err()
			}
			if llm.IsModelUnavailable(err) {
				a.modelHealth.block(name)
			}
			if llm.IsCLIAPIError(err) {
				a.modelHealth.block(name)
			}
			if err != nil && !(llm.IsRateLimited(err) || llm.IsModelUnavailable(err) || llm.IsCLIAPIError(err)) {
				a.writeSnapshot()
				a.emitError(err.Error())
				return "", err
			}
			if i == len(attempts)-1 {
				a.writeSnapshot()
				a.emitError(err.Error())
				return "", err
			}
		}
		model, _ := a.Catalog.Get(decision.Model)
		a.lastPromptTokens = result.Usage.PromptTokens
		a.lastEstimateChars = a.promptChars()
		used := result.Usage.PromptTokens + result.Usage.CompletionTokens
		a.turnTokens += used
		if ctx.Err() != nil && len(result.ToolCalls) > 0 {
			a.abortTurn(decision.Model, &partial, nil)
			return "", ctx.Err()
		}

		cost := model.Cost(result.Usage.PromptTokens, result.Usage.CompletionTokens)
		a.sessionCost += cost
		tps := 0.0
		if result.StreamSeconds > 0 && result.Usage.CompletionTokens > 0 {
			tps = float64(result.Usage.CompletionTokens) / result.StreamSeconds
		}
		if result.Usage.CompletionTokens > 0 {
			a.Telemetry.Record(decision.Model, tps)
		}

		if len(result.ToolCalls) > 0 {
			a.messages = append(a.messages, llm.Message{Role: "assistant", Content: result.Content, ToolCalls: result.ToolCalls})
			pending := result.ToolCalls
			for _, tc := range result.ToolCalls {
				a.Session.Write(session.Event{Type: "tool_call", Model: decision.Model, Tool: tc.Function.Name, Args: tc.Function.Arguments, Cost: cost, Depth: a.depth, Agent: a.agentName})
				a.emit(Event{Kind: EventToolStart, Model: decision.Model, Tool: tc.Function.Name, Args: tc.Function.Arguments, SessionCost: a.sessionCost, TurnTokens: a.turnTokens})
				approved := true
				if a.Confirm && a.Tools.IsMutating(tc.Function.Name) {
					diff, _ := a.Tools.PendingDiff(ctx, tc.Function.Name, tc.Function.Arguments)
					ch := make(chan bool, 1)
					a.emit(Event{Kind: EventConfirm, Tool: tc.Function.Name, Args: tc.Function.Arguments, Diff: diff, ApproveCh: ch})
					approved = <-ch
					if ctx.Err() != nil {
						a.abortTurn(decision.Model, &partial, pending)
						return "", ctx.Err()
					}
				}
				var toolResult string
				var diff []tools.DiffLine
				if !approved {
					toolResult = "user declined this tool call"
				} else {
					res, err := a.executeTool(ctx, tc.Function.Name, tc.Function.Arguments)
					if isAbort(ctx, err) {
						a.abortTurn(decision.Model, &partial, pending)
						return "", ctx.Err()
					}
					if err != nil {
						toolResult = "error: " + err.Error()
					} else {
						toolResult = res.Output
						diff = res.Diff
					}
				}
				a.Session.Write(session.Event{Type: "tool_result", Tool: tc.Function.Name, Result: toolResult, Diff: formatDiff(diff), Depth: a.depth, Agent: a.agentName})
				a.emit(Event{Kind: EventToolResult, Tool: tc.Function.Name, Result: toolResult, Diff: diff})
				a.messages = append(a.messages, llm.Message{Role: "tool", Content: toolResult, ToolCallID: tc.ID})
				pending = pending[1:]
			}
			continue
		}

		a.messages = append(a.messages, llm.Message{Role: "assistant", Content: result.Content})
		a.Session.Write(session.Event{
			Type:    "assistant",
			Model:   decision.Model,
			Content: result.Content,
			Cost:    cost,
			TPS:     tps,
			Depth:   a.depth,
			Agent:   a.agentName,
		})
		a.writeSnapshot()
		a.emit(Event{
			Kind:        EventTurnDone,
			Model:       decision.Model,
			Text:        result.Content,
			SessionCost: a.sessionCost,
			TPS:         tps,
			Tokens:      used,
			TurnTokens:  a.turnTokens,
		})
		return result.Content, nil
	}
	err = fmt.Errorf("%w (%d) without a final answer — type continue to resume", errMaxSteps, limit)
	a.writeSnapshot()
	if a.depth == 0 {
		a.emitError(err.Error())
	}
	return "", err
}

func (a *Agent) catalogDefault() string {
	if a.Catalog.DefaultModel != "" {
		return a.Catalog.DefaultModel
	}
	if len(a.candidates) > 0 {
		return a.candidates[0].Name
	}
	return ""
}

func isAbort(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || ctx.Err() != nil
}

const rateLimitFallbackCount = 2

func (a *Agent) rateLimitFallbacks(decision router.Decision, hasImages bool) []string {
	// When a model is pinned, do not cascade to fallbacks — only the pinned
	// model is attempted. The error is reported to the user instead.
	if a.pinned != "" {
		return nil
	}
	tried := map[string]bool{decision.Model: true}
	var out []string
	add := func(name string) {
		if len(out) >= rateLimitFallbackCount || tried[name] {
			return
		}
		if a.modelHealth.isBlocked(name) {
			return
		}
		m, ok := a.Catalog.Get(name)
		if !ok || (hasImages && !m.Vision) {
			return
		}
		tried[name] = true
		out = append(out, name)
	}
	for _, name := range modelsByProbabilityDesc(decision.Probabilities) {
		add(name)
		if len(out) >= rateLimitFallbackCount {
			return out
		}
	}
	for _, m := range a.candidates {
		add(m.Name)
		if len(out) >= rateLimitFallbackCount {
			return out
		}
	}
	return out
}

func fallbackReason(err error) string {
	if llm.IsModelUnavailable(err) {
		return "model unavailable (404), next best model"
	}
	return "rate limited, next best model"
}

func modelsByProbabilityDesc(probs map[string]float64) []string {
	names := make([]string, 0, len(probs))
	for name := range probs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		pi, pj := probs[names[i]], probs[names[j]]
		if pi != pj {
			return pi > pj
		}
		return names[i] < names[j]
	})
	return names
}

func (a *Agent) executeTool(ctx context.Context, name, argsJSON string) (tools.Result, error) {
	if reason := a.toolBlocked(name); reason != "" {
		return tools.Result{}, fmt.Errorf("%s", reason)
	}
	clock := a.now
	if clock == nil {
		clock = time.Now
	}
	collector := newToolOutputCollector(name, a.emit, clock)
	res, err := a.Tools.ExecuteStream(ctx, name, argsJSON, collector.onLine)
	collector.flush()
	return res, err
}

func (a *Agent) maestroActive() bool {
	a.mu.Lock()
	active := a.kickoff != nil
	a.mu.Unlock()
	return active || a.mode == ModeSquad
}

// planRestricted reports whether this agent runs under the plan permission:
// research and planning only, no side effects.
func (a *Agent) planRestricted() bool {
	return a.Permission() == PermissionPlan
}

// planBlocksTool blocks every mutating tool while in plan mode — the agent
// researches and plans, it never executes. The task tool stays available
// while the mesa is active so the maestro can still convene personas
// (personas are read-only); execution handoffs are refused inside the task
// tool itself.
func (a *Agent) planBlocksTool(name string) bool {
	if !a.planRestricted() {
		return false
	}
	if name == taskToolName {
		return !a.maestroActive()
	}
	return a.Tools.IsMutating(name)
}

func (a *Agent) toolBlocked(name string) string {
	if a.planBlocksTool(name) {
		return "plan mode: " + strconv.Quote(name) + " is blocked — research with read/glob/grep and present a plan; switch to build mode to execute it"
	}
	return ""
}

func (a *Agent) toolDefinitions() []llm.Tool {
	defs := a.Tools.Definitions()
	if !a.planRestricted() {
		return defs
	}
	out := make([]llm.Tool, 0, len(defs))
	for _, d := range defs {
		if a.planBlocksTool(d.Function.Name) {
			continue
		}
		out = append(out, d)
	}
	return out
}

type toolOutputCollector struct {
	tool     string
	emit     func(Event)
	clock    func() time.Time
	lines    []string
	lastEmit time.Time
}

func newToolOutputCollector(tool string, emit func(Event), clock func() time.Time) *toolOutputCollector {
	return &toolOutputCollector{
		tool:     tool,
		emit:     emit,
		clock:    clock,
		lines:    make([]string, 0, 16),
		lastEmit: clock(),
	}
}

func (c *toolOutputCollector) onLine(line string) {
	c.lines = append(c.lines, line)
	now := c.clock()
	if now.Sub(c.lastEmit) >= toolOutputThrottle {
		c.emit(Event{Kind: EventToolOutput, Tool: c.tool, Text: strings.Join(c.lines, "\n")})
		c.lines = c.lines[:0]
		c.lastEmit = now
	}
}

func (c *toolOutputCollector) flush() {
	if len(c.lines) == 0 {
		return
	}
	c.emit(Event{Kind: EventToolOutput, Tool: c.tool, Text: strings.Join(c.lines, "\n")})
	c.lines = c.lines[:0]
}

func formatDiff(diff []tools.DiffLine) []string {
	if len(diff) == 0 {
		return nil
	}
	lines := make([]string, len(diff))
	for i, d := range diff {
		lines[i] = string(d.Kind) + d.Text
	}
	return lines
}

func (a *Agent) abortTurn(model string, partial *strings.Builder, pending []llm.ToolCall) {
	for _, tc := range pending {
		a.messages = append(a.messages, llm.Message{Role: "tool", Content: "user aborted this turn", ToolCallID: tc.ID})
	}
	a.Session.Write(session.Event{Type: "turn_aborted", Model: model, Content: partial.String(), Depth: a.depth})
	a.writeSnapshot()
	a.emit(Event{Kind: EventTurnAborted, Model: model, Text: partial.String()})
}

func (a *Agent) ensureCandidates(ctx context.Context) error {
	if a.candidates != nil {
		return nil
	}
	if _, ok := a.LLM.(*llm.CLIClient); ok {
		models := a.Catalog.Models
		a.candidates = make([]catalog.Model, len(models))
		copy(a.candidates, models)
		return nil
	}
	if a.modelsCacheTTL > 0 {
		if names, ts, ok := llm.LoadModelsCache(a.modelsCachePath); ok && time.Since(ts) < a.modelsCacheTTL {
			if candidates := a.Catalog.Available(names); len(candidates) > 0 {
				a.candidates = candidates
				return nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	remote, err := a.LLM.ListModels(ctx)
	if err != nil {
		if names, _, ok := llm.LoadModelsCache(a.modelsCachePath); ok {
			if candidates := a.Catalog.Available(names); len(candidates) > 0 {
				a.candidates = candidates
				return nil
			}
		}
		return fmt.Errorf("listing gateway models: %w (check /config: base URL and API key)", err)
	}
	a.candidates = a.Catalog.Available(remote)
	if len(a.candidates) == 0 {
		return fmt.Errorf("gateway exposes %d models but none are in the kterminal catalog", len(remote))
	}
	if a.modelsCacheTTL > 0 {
		_ = llm.SaveModelsCache(a.modelsCachePath, remote)
	}
	return nil
}

func (a *Agent) decide(ctx context.Context, userMessage llm.Message, step int) (router.Decision, error) {
	hasImages := hasImageParts(userMessage)
	if a.pinned != "" {
		if m, ok := a.Catalog.Get(a.pinned); ok && (!hasImages || m.Vision) {
			return router.Decision{Model: a.pinned, Confidence: 1, Router: "pin"}, nil
		}
	}
	if step > 0 && a.turnDecision != nil {
		d := *a.turnDecision
		if m, ok := a.Catalog.Get(d.Model); ok && !a.modelHealth.isBlocked(d.Model) && (!hasImages || m.Vision) {
			d.Reason = "turn cache"
			return d, nil
		}
	}
	_, isCLI := a.LLM.(*llm.CLIClient)
	if isCLI {
		if a.pinned != "" {
			return router.Decision{Model: a.pinned, Confidence: 1, Router: "pin"}, nil
		}
		if len(a.candidates) > 0 {
			return router.Decision{Model: a.catalogDefault(), Confidence: 1, Router: "fixed"}, nil
		}
		return router.Decision{Model: a.Catalog.DefaultModel, Confidence: 1, Router: "fixed"}, nil
	}
	decision, err := a.routeFresh(ctx, userMessage, step, hasImages)
	if err == nil {
		a.turnDecision = &decision
	}
	return decision, err
}

func (a *Agent) routeFresh(ctx context.Context, userMessage llm.Message, step int, hasImages bool) (router.Decision, error) {
	state := a.buildState(userMessage.Content, step, hasImages)
	candidates := make([]catalog.Model, len(a.candidates))
	for i, m := range a.candidates {
		if tp, n := a.Telemetry.Get(m.Name); tp > 0 {
			m.MeasuredTPS, m.MeasuredSamples = tp, n
		}
		candidates[i] = m
	}
	if hasImages {
		candidates = filterVision(candidates)
	}
	if filtered := a.modelHealth.filter(candidates); len(filtered) > 0 {
		candidates = filtered
	}
	decision, err := a.Router.Route(ctx, state, candidates)
	if err != nil {
		if a.Fallback == nil {
			return router.Decision{}, err
		}
		decision, fbErr := a.Fallback.Route(ctx, state, candidates)
		if fbErr != nil {
			return router.Decision{}, fmt.Errorf("jev router: %v; heuristic router: %v", err, fbErr)
		}
		decision.Reason = "fallback after router error: " + err.Error()
		return decision, nil
	}
	if decision.Confidence > 0 && decision.Confidence < router.MinConfidence(len(candidates)) {
		if m, ok := a.Catalog.Get(a.Catalog.DefaultModel); ok {
			for _, c := range candidates {
				if c.Name == m.Name {
					return router.Decision{
						Model:      m.Name,
						Confidence: decision.Confidence,
						Router:     decision.Router,
						Reason:     "low confidence, using default",
					}, nil
				}
			}
		}
	}
	return decision, nil
}

func hasImageParts(m llm.Message) bool {
	for _, p := range m.ContentParts {
		if p.Type == "image_url" {
			return true
		}
	}
	return false
}

func filterVision(models []catalog.Model) []catalog.Model {
	var out []catalog.Model
	for _, m := range models {
		if m.Vision {
			out = append(out, m)
		}
	}
	return out
}

func (a *Agent) buildState(userInput string, step int, hasImages bool) string {
	var b strings.Builder
	if a.persona != nil {
		fmt.Fprintf(&b, "You are the %s persona %q in a engineering squad. Preferred model tags: %s. ", a.persona.Discipline, a.persona.Name, strings.Join(a.persona.ModelTags, ", "))
	}
	b.WriteString("Development task in a terminal-based coding agent. User request: ")
	b.WriteString(userInput)
	if step > 0 {
		fmt.Fprintf(&b, " The agent is mid-task at step %d, continuing after tool execution.", step+1)
	}
	b.WriteString(" Choose the model for the next LLM call, balancing quality, cost and speed for what this step needs.")
	if hasImages {
		b.WriteString(" This step includes image attachments.")
	}
	s := b.String()
	if len(s) > maxStateChars {
		s = s[:maxStateChars]
	}
	return s
}

func (a *Agent) estimateTokens() int64 {
	chars := a.promptChars()
	if a.lastPromptTokens > 0 {
		return a.lastPromptTokens + int64(chars-a.lastEstimateChars)/4
	}
	return int64(chars / 4)
}

func (a *Agent) promptChars() int {
	total := len(a.systemPrompt)
	for _, m := range a.messages {
		total += len(m.Role) + len(m.Content) + len(m.ToolCallID)
		for _, p := range m.ContentParts {
			total += len(p.Text)
			if p.ImageURL != nil {
				total += len(p.ImageURL.URL)
			}
		}
		for _, tc := range m.ToolCalls {
			total += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return total
}

func (a *Agent) needsCompaction(window int) bool {
	return float64(a.estimateTokens()) > float64(window)*compactionThreshold
}

func buildSummaryPrompt(old []llm.Message) string {
	var b strings.Builder
	b.WriteString("Summarize the conversation history below for a coding agent. Write a dense summary preserving: decisions made, files touched, and the current state of the task. Keep only the information needed to continue the work.\n\n")
	for _, m := range old {
		content := m.Content
		if len(content) > summaryTurnChars {
			content = content[:summaryTurnChars]
		}
		b.WriteString(m.Role)
		b.WriteString(": ")
		b.WriteString(content)
		b.WriteString("\n\n")
	}
	return b.String()
}

func (a *Agent) modelAvailable(name string) bool {
	for _, c := range a.candidates {
		if c.Name == name {
			return true
		}
	}
	return false
}

func (a *Agent) compact(ctx context.Context) error {
	if len(a.messages) <= preservedTailMessages {
		return nil
	}
	cut := len(a.messages) - preservedTailMessages
	for cut > 0 && a.messages[cut].Role == "tool" {
		cut--
	}
	if cut == 0 {
		return nil
	}
	if cut > 0 && a.messages[0].Role == "system" {
		return nil
	}
	summaryInput := buildSummaryPrompt(a.messages[:cut])
	model := summaryModel
	if _, ok := a.Catalog.Get(model); !ok || !a.modelAvailable(model) {
		model = a.Catalog.DefaultModel
	}
	res, err := a.LLM.ChatStream(ctx, model, []llm.Message{{Role: "user", Content: summaryInput}}, nil, nil)
	if err != nil {
		return err
	}
	if res.Content == "" {
		return errors.New("summary model returned empty summary")
	}
	before := a.estimateTokens()
	tail := append([]llm.Message{}, a.messages[cut:]...)
	a.messages = append([]llm.Message{{Role: "system", Content: res.Content}}, tail...)
	after := a.estimateTokens()
	a.emit(Event{Kind: EventCompaction, TokensBefore: before, TokensAfter: after})
	a.Session.Write(session.Event{Type: "compaction", TokensBefore: before, TokensAfter: after, Depth: a.depth})
	return nil
}

func (a *Agent) truncateOldToolResults() bool {
	return a.truncateToolResults(len(a.messages) - preservedTailMessages)
}

func (a *Agent) truncateToolResults(limit int) bool {
	for i := 0; i < limit; i++ {
		m := &a.messages[i]
		if m.Role != "tool" || len(m.Content) <= toolResultTruncateChars {
			continue
		}
		truncated := m.Content[:toolResultTruncateChars] + "… (truncated)"
		if truncated == m.Content {
			continue
		}
		m.Content = truncated
		return true
	}
	return false
}

func (a *Agent) truncateToolCallArguments(limit int) bool {
	for i := 0; i < limit; i++ {
		m := &a.messages[i]
		if m.Role != "assistant" {
			continue
		}
		for j := range m.ToolCalls {
			args := m.ToolCalls[j].Function.Arguments
			if len(args) <= toolArgsTruncateChars {
				continue
			}
			truncated := args[:toolArgsTruncateChars] + "… (truncated)"
			if truncated == args {
				continue
			}
			m.ToolCalls[j].Function.Arguments = truncated
			return true
		}
	}
	return false
}

func (a *Agent) shrinkPayload(ctx context.Context) bool {
	before := a.promptChars()
	_ = a.compact(ctx)
	for a.truncateToolResults(len(a.messages)) {
	}
	for a.truncateToolCallArguments(len(a.messages)) {
	}
	return a.promptChars() < before
}
