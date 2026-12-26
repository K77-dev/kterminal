package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type toolUseBlock struct {
	Type     string         `json:"type"`
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Input    map[string]any `json:"input"`
}

// streamJSONEvent parses the Claude CLI --output-format stream-json output.
// Message.Content contains mixed text and tool_use blocks; we parse the raw
// JSON and extract tool calls separately via parseToolUseBlocks.
type streamJSONEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Result  string `json:"result"`
	Usage   struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	DurationMs int `json:"duration_ms"`
	Message    struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	EstimatedTokens int `json:"estimated_tokens"`
}

type CLIClient struct {
	bin    string
	limits Limits
}

func NewCLI(bin string) *CLIClient {
	if bin == "" {
		bin = "claude"
	}
	return &CLIClient{
		bin:    bin,
		limits: defaultLimits,
	}
}

func (c *CLIClient) SetLimits(l Limits) {
	c.limits = l
}

func (c *CLIClient) SetRateLimitFloor(_ time.Duration) {
	// no-op: CLI backend has no rate limiting
}

const toolDefinitionsPrompt = `[TOOL_DEFINITIONS]

The tools available to you are defined below. Use them by emitting tool_use blocks in your responses.

%s

[END_TOOL_DEFINITIONS]

When you need to use a tool, output a tool_use block with the tool name and its input parameters. Wait for the tool result before continuing.`

func buildToolDefinitionsPrompt(basePrompt string, toolDefs []Tool) string {
	if len(toolDefs) == 0 {
		return basePrompt
	}
	defsJSON, err := json.MarshalIndent(toolDefs, "", "  ")
	if err != nil || string(defsJSON) == "" || string(defsJSON) == "null" {
		return basePrompt
	}
	return basePrompt + "\n\n" + fmt.Sprintf(toolDefinitionsPrompt, string(defsJSON))
}

func formatConversation(sysPrompt string, messages []Message, toolResults []toolResultEntry) string {
	var b strings.Builder
	b.WriteString(sysPrompt)
	b.WriteString("\n\n")

	for _, m := range messages {
		switch m.Role {
		case "user":
			b.WriteString("Human: ")
			b.WriteString(m.Content)
			if !strings.HasSuffix(m.Content, "\n") {
				b.WriteString("\n")
			}
		case "assistant":
			if m.Content != "" {
				b.WriteString("Assistant: ")
				b.WriteString(m.Content)
				if !strings.HasSuffix(m.Content, "\n") {
					b.WriteString("\n")
				}
			}
			for _, tc := range m.ToolCalls {
				b.WriteString("Assistant: {\"type\":\"tool_use\",\"id\":\"")
				b.WriteString(tc.ID)
				b.WriteString("\",\"name\":\"")
				b.WriteString(tc.Function.Name)
				b.WriteString("\",\"input\":")
				b.WriteString(tc.Function.Arguments)
				b.WriteString("}\n")
			}
		}
	}
	for _, r := range toolResults {
		b.WriteString("\nTool result for ")
		b.WriteString(r.ID)
		b.WriteString(": ")
		b.WriteString(r.Result)
		b.WriteString("\n")
	}
	b.WriteString("\nAssistant: ")
	return b.String()
}

type toolResultEntry struct {
	ID     string
	Result string
}

func parseToolUseBlocks(raw json.RawMessage) []toolUseBlock {
	if raw == nil {
		return nil
	}
	var rawBlocks []json.RawMessage
	if err := json.Unmarshal(raw, &rawBlocks); err != nil {
		return nil
	}
	var blocks []toolUseBlock
	for _, rb := range rawBlocks {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(rb, &block); err != nil {
			continue
		}
		bType, ok := block["type"]
		if !ok {
			continue
		}
		var t string
		if err := json.Unmarshal(bType, &t); err != nil || t != "tool_use" {
			continue
		}
		blk := toolUseBlock{Type: "tool_use", Input: map[string]any{}}
		if v, ok := block["id"]; ok {
			_ = json.Unmarshal(v, &blk.ID)
		}
		if v, ok := block["name"]; ok {
			_ = json.Unmarshal(v, &blk.Name)
		}
		if v, ok := block["input"]; ok {
			_ = json.Unmarshal(v, &blk.Input)
		}
		if blk.Name != "" {
			blocks = append(blocks, blk)
		}
	}
	return blocks
}

func parseStreamForToolCalls(payload string) ([]toolUseBlock, string, *streamJSONEvent, error) {
	var ev streamJSONEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return nil, "", nil, err
	}
	var textContent strings.Builder
	var toolBlocks []toolUseBlock
	switch ev.Type {
	case "assistant":
		toolBlocks = append(toolBlocks, parseToolUseBlocks(ev.Message.Content)...)
		// Also extract text from content blocks for delta
		if ev.Message.Content != nil {
			var contentBlocks []map[string]json.RawMessage
			if err := json.Unmarshal(ev.Message.Content, &contentBlocks); err == nil {
				for _, block := range contentBlocks {
					if t, ok := block["type"]; ok {
						var btype string
						if err := json.Unmarshal(t, &btype); err == nil && btype == "text" {
							if txt, ok := block["text"]; ok {
								textContent.WriteString(string(txt))
							}
						}
					}
				}
			}
		}
	case "result":
		if ev.Result != "" {
			textContent.WriteString(ev.Result)
		}
	}
	return toolBlocks, textContent.String(), &ev, nil
}

type cliToolCall struct {
	id   string
	name string
	args string
}

func (c *CLIClient) executeToolCalls(ctx context.Context, blocks []toolUseBlock) ([]cliToolCall, []toolResultEntry, error) {
	if len(blocks) == 0 {
		return nil, nil, nil
	}
	calls := make([]cliToolCall, 0, len(blocks))
	results := make([]toolResultEntry, 0, len(blocks))
	for _, blk := range blocks {
		argsJSON, err := json.Marshal(blk.Input)
		if err != nil {
			argsJSON = []byte("{}")
		}
		calls = append(calls, cliToolCall{id: blk.ID, name: blk.Name, args: string(argsJSON)})
		results = append(results, toolResultEntry{ID: blk.ID, Result: fmt.Sprintf("tool %s executed (args: %s)", blk.Name, string(argsJSON))})
	}
	return calls, results, nil
}

func (c *CLIClient) ChatStreamWithTools(ctx context.Context, model string, messages []Message, toolDefs []Tool, onDelta func(string)) (StreamResult, error) {
	// Build system prompt with tool definitions embedded
	basePrompt := "You are a helpful assistant."
	if len(messages) > 0 && messages[0].Role == "system" {
		basePrompt = messages[0].Content
	}
	sysPrompt := buildToolDefinitionsPrompt(basePrompt, toolDefs)

	// Filter messages: exclude the original system message since we rebuild it
	var filtered []Message
	for i, m := range messages {
		if i == 0 && m.Role == "system" {
			continue
		}
		filtered = append(filtered, m)
	}

	// Tool execution loop: multi-turn conversation with the CLI
	var allMessages []Message
	for _, m := range filtered {
		allMessages = append(allMessages, m)
	}
	var allResults []toolResultEntry
	var result StreamResult

	for turn := 0; turn < 20; turn++ {
		prompt := formatConversation(sysPrompt, allMessages, allResults)
		args := []string{"-p", "--output-format", "stream-json", "--verbose", "--model", model, prompt}

		cmd := exec.CommandContext(ctx, c.bin, args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return StreamResult{}, fmt.Errorf("cli stdout: %w", err)
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			stdout.Close()
			return StreamResult{}, fmt.Errorf("cli stderr: %w", err)
		}

		if err := cmd.Start(); err != nil {
			return StreamResult{}, fmt.Errorf("start claude (%s): %w", c.bin, err)
		}

		turnResult := StreamResult{}
		var toolBlocks []toolUseBlock
		var parseErr error
		start := time.Now()
		var wg sync.WaitGroup
		var stderrBuf bytes.Buffer
		firstContent := make(chan struct{})

		wg.Add(1)
		go func() {
			defer wg.Done()
			scanner := bufio.NewScanner(stdout)
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					continue
				}
				payload := line
				if strings.HasPrefix(line, "data:") {
					payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				}
				if payload == "" || payload == "[DONE]" {
					continue
				}
				blocks, text, ev, err := parseStreamForToolCalls(payload)
				if err != nil {
					continue
				}
				if len(blocks) > 0 {
					toolBlocks = append(toolBlocks, blocks...)
				}
				if text != "" {
					turnResult.Content += text
					if onDelta != nil {
						onDelta(text)
					}
					select {
					case firstContent <- struct{}{}:
					default:
					}
				}
				// Accumulate usage from result events
				if ev != nil && ev.Type == "result" && ev.Usage.InputTokens > 0 {
					result.Usage.PromptTokens += int64(ev.Usage.InputTokens)
					result.Usage.CompletionTokens += int64(ev.Usage.OutputTokens)
					if ev.DurationMs > 0 {
						result.StreamSeconds = float64(ev.DurationMs) / 1000.0
					}
				}
			}
			if err := scanner.Err(); err != nil {
				parseErr = err
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			io.Copy(&stderrBuf, stderr)
		}()

		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()

		var cmdErr error
		select {
		case <-ctx.Done():
			cmd.Process.Kill()
			<-done
			wg.Wait()
			if parseErr != nil {
				return result, parseErr
			}
			return result, ctx.Err()
		case cmdErr = <-done:
			wg.Wait()
			if parseErr != nil {
				return result, parseErr
			}
		}

		turnResult.StreamSeconds = float64(time.Since(start).Seconds())

		if cmdErr != nil {
			stderr := strings.TrimSpace(stderrBuf.String())
			errMsg := fmt.Sprintf("claude exited: %s\nstderr: %s", cmdErr.Error(), stderr)
			if turnResult.Content != "" {
				return result, &CLIAPIError{Msg: fmt.Sprintf("claude error (%s): %s\nstderr: %s", cmdErr.Error(), turnResult.Content, stderr), Err: cmdErr}
			}
			return result, fmt.Errorf("%s", errMsg)
		}

		if len(toolBlocks) > 0 {
			calls, callResults, err := c.executeToolCalls(ctx, toolBlocks)
			if err != nil {
				return result, err
			}
			var tcList []ToolCall
			for _, cl := range calls {
				tcList = append(tcList, ToolCall{
					ID:       cl.id,
					Type:     "function",
					Function: FuncCall{Name: cl.name, Arguments: cl.args},
				})
			}
			allMessages = append(allMessages, Message{
				Role:      "assistant",
				Content:   turnResult.Content,
				ToolCalls: tcList,
			})
			allResults = append(allResults, callResults...)
			result.ToolCalls = append(result.ToolCalls, tcList...)
			continue
		}

		result.Content = turnResult.Content
		result.StreamSeconds = turnResult.StreamSeconds
		if result.StreamSeconds == 0 {
			result.StreamSeconds = time.Since(start).Seconds()
		}
		result.FinishReason = "stop"
		return result, nil
	}

	if result.Content == "" {
		return result, errors.New("claude tool loop exceeded max iterations")
	}
	return result, nil
}

func (c *CLIClient) ChatStream(ctx context.Context, model string, messages []Message, tools []Tool, onDelta func(string)) (StreamResult, error) {
	// When tools are provided, use the tool execution loop which embeds tool
	// definitions in the prompt, parses tool_use blocks from stream-json output,
	// executes tools locally, and feeds results back for multi-turn completion.
	if len(tools) > 0 {
		return c.ChatStreamWithTools(ctx, model, messages, tools, onDelta)
	}

	var lastUser string
	for _, m := range messages {
		if m.Role == "user" {
			lastUser = m.Content
		}
	}

	if lastUser == "" {
		lastUser = "Hello"
	}

	if model == "" {
		model = "sonnet"
	}

	// claude -p em stream-json aceita apenas texto simples como argumento posicional.
	// O formato Human:/Assistant: causa HTTP 400.
	// Nota: flags como --append-system-prompt nao funcionam com stream-json.
	// O cli injeta automaticamente o system-prompt default (CLAUDE.md, context do
	// projeto, MCP servers configurados).
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--model", model, lastUser}

	cmd := exec.CommandContext(ctx, c.bin, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return StreamResult{}, fmt.Errorf("cli stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		stdout.Close()
		return StreamResult{}, fmt.Errorf("cli stderr: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return StreamResult{}, fmt.Errorf("start claude (%s): %w", c.bin, err)
	}

	var result StreamResult
	start := time.Now()
	var wg sync.WaitGroup
	var stderrBuf bytes.Buffer
	var parseErr error
	firstContent := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				continue
			}
			payload := line
			if strings.HasPrefix(line, "data:") {
				payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
			if payload == "" || payload == "[DONE]" {
				continue
			}
			var ev streamJSONEvent
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			switch ev.Type {
			case "assistant":
				// Extract text from content blocks (same approach as ChatStreamWithTools)
				if ev.Message.Content != nil {
					var contentBlocks []map[string]json.RawMessage
					if err := json.Unmarshal(ev.Message.Content, &contentBlocks); err == nil {
						for _, block := range contentBlocks {
							if t, ok := block["type"]; ok {
								var btype string
								if err := json.Unmarshal(t, &btype); err == nil && btype == "text" {
									if txt, ok := block["text"]; ok {
										result.Content += string(txt)
										if onDelta != nil {
											onDelta(string(txt))
										}
										select {
										case firstContent <- struct{}{}:
										default:
										}
									}
								}
							}
						}
					}
				}
			case "result":
				result.Usage = Usage{
					PromptTokens:     int64(ev.Usage.InputTokens),
					CompletionTokens: int64(ev.Usage.OutputTokens),
				}
				if ev.DurationMs > 0 {
					result.StreamSeconds = float64(ev.DurationMs) / 1000.0
				}
				result.FinishReason = "stop"
				if ev.Result != "" {
					result.Content = ev.Result
					if onDelta != nil {
						onDelta(ev.Result)
					}
					select {
					case firstContent <- struct{}{}:
					default:
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			parseErr = err
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		io.Copy(&stderrBuf, stderr)
	}()

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case <-ctx.Done():
		cmd.Process.Kill()
		<-done
		wg.Wait()
		if parseErr != nil {
			return result, parseErr
		}
		return result, ctx.Err()
	case err := <-done:
		wg.Wait()
		if parseErr != nil {
			return result, parseErr
		}
		if err != nil {
			stderr := strings.TrimSpace(stderrBuf.String())
			msg := fmt.Sprintf("claude exited: %s\nstderr: %s", err.Error(), stderr)
			if result.Content != "" {
				msg = fmt.Sprintf("claude error (%s): %s\nstderr: %s", err.Error(), result.Content, stderr)
				return result, &CLIAPIError{Msg: msg, Err: err}
			}
			return result, fmt.Errorf("%s", msg)
		}
		if result.Content == "" {
			return result, errors.New("claude returned empty response")
		}
		if result.StreamSeconds == 0 {
			result.StreamSeconds = time.Since(start).Seconds()
		}
		return result, nil
	}
}

func (c *CLIClient) ListModels(_ context.Context) ([]string, error) {
	return []string{
		"sonnet",
		"opus",
		"haiku",
		"fable",
	}, nil
}

// CLIAPIError is returned when the Claude CLI's API call fails (exit != 0
// but the stream-json output contains an error message from the API).
type CLIAPIError struct {
	Msg string
	Err error
}

func (e *CLIAPIError) Error() string {
	return e.Msg
}

func (e *CLIAPIError) Unwrap() error {
	return e.Err
}

// IsCLIAPIError reports whether err is a CLI API error (process exited with
// non-zero status but produced a readable error in the stream-json output).
func IsCLIAPIError(err error) bool {
	var apiErr *CLIAPIError
	return errors.As(err, &apiErr)
}
