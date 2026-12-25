package llm

import (
	"bufio"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestDebugConversationCLI(t *testing.T) {
	// Exact args that ChatStream would generate for the conversation test
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--model", "sonnet", "What is my name?"}
	cmd := exec.CommandContext(context.Background(), "claude", args...)

	t.Logf("Command: %s", cmd.String())

	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	cmd.Start()

	var errBuf strings.Builder
	go func() {
		buf := make([]byte, 2048)
		for {
			n, err := stderr.Read(buf)
			if n > 0 { errBuf.Write(buf[:n]) }
			if err != nil { break }
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		t.Logf("Line: %s", line[:min(100, len(line))])
	}

	err := cmd.Wait()
	t.Logf("Error: %v", err)
	if err != nil {
		t.Logf("Stderr: %s", strings.TrimSpace(errBuf.String()))
	}
}

func min(a, b int) int {
	if a < b { return a }
	return b
}
