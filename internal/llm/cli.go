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
		Content []struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Thinking  string `json:"thinking"`
		} `json:"content"`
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

func (c *CLIClient) ChatStream(ctx context.Context, model string, messages []Message, tools []Tool, onDelta func(string)) (StreamResult, error) {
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
				for _, part := range ev.Message.Content {
					if part.Type == "text" && part.Text != "" {
						result.Content += part.Text
						if onDelta != nil {
							onDelta(part.Text)
						}
						select {
						case firstContent <- struct{}{}:
						default:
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
