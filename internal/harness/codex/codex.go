package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/mitchell-wallace/rally/internal/harness/process"
	"github.com/mitchell-wallace/rally/internal/harnessapi"
	"github.com/mitchell-wallace/rally/internal/reliability"
)

// Executor is the concrete codex adapter. It shells out to the codex CLI in
// --json mode, parses the structured report file, counts tool invocations from
// the event stream, and recovers failure evidence from the in-band stream plus
// codex's rollout session log on disk.
type Executor struct {
	Model string

	mu              sync.RWMutex
	activeSessionID string
}

// New constructs a codex adapter over the concrete Executor, returning the
// harnessapi.Executor contract.
func New(model string) harnessapi.Executor {
	return &Executor{Model: model}
}

type codexJSONEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id,omitempty"`
	Item     *struct {
		Type string `json:"type"`
	} `json:"item,omitempty"`
}

// codexToolItemTypes lists the item.type values that represent tool
// invocations in codex's --json event stream.
var codexToolItemTypes = map[string]bool{
	"command_execution": true,
	"file_change":       true,
	"web_search":        true,
	"mcp_tool_call":     true,
}

func writeCodexSchema() (string, error) {
	f, err := os.CreateTemp("", "codex-schema-*.json")
	if err != nil {
		return "", err
	}
	schema := `{"type":"object","additionalProperties":false,"required":["completed","summary","remaining_work","message_addressed","files_changed"],"properties":{"completed":{"type":"boolean"},"summary":{"type":"string"},"remaining_work":{"type":"string"},"message_addressed":{"type":["boolean","null"]},"files_changed":{"type":["array","null"],"items":{"type":"string"}}}}`
	if _, err := f.WriteString(schema); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	f.Close()
	return f.Name(), nil
}

func parseCodexResult(reportData []byte) (*harnessapi.TryResult, error) {
	var tr harnessapi.TryResult
	if err := json.Unmarshal(reportData, &tr); err != nil {
		return &harnessapi.TryResult{Completed: true, Summary: string(reportData)}, nil
	}
	return &tr, nil
}

func scanCodexSessionID(out []byte) string {
	sessionID, _ := scanCodexEvents(out)
	return sessionID
}

// scanCodexEvents walks the codex --json event stream and returns the session
// id (from the first `thread.started` event) and the count of tool invocations
// (item.completed events where item.type is a known tool type).
func scanCodexEvents(out []byte) (sessionID string, toolCalls int) {
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev codexJSONEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Type == "thread.started" && ev.ThreadID != "" && sessionID == "" {
			sessionID = ev.ThreadID
		}
		if ev.Type == "item.completed" && ev.Item != nil && codexToolItemTypes[ev.Item.Type] {
			toolCalls++
		}
	}
	return sessionID, toolCalls
}

func (c *Executor) setActiveSessionID(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeSessionID = sessionID
}

func (c *Executor) currentSessionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeSessionID
}

func (c *Executor) ResumeSupported() bool        { return true }
func (c *Executor) RotateSupported() bool        { return false }
func (c *Executor) LivenessProbeSupported() bool { return true }
func (c *Executor) RotateModel(string) error {
	return fmt.Errorf("rotate not supported by codex adapter")
}
func (c *Executor) ProbeLiveness(ctx context.Context) (bool, error) {
	sessionID := c.currentSessionID()
	if sessionID == "" {
		return false, fmt.Errorf("codex probe missing session id")
	}

	reportFile, err := os.CreateTemp("", "codex-probe-*.txt")
	if err != nil {
		return false, fmt.Errorf("codex probe temp file: %w", err)
	}
	reportPath := reportFile.Name()
	reportFile.Close()
	defer os.Remove(reportPath)

	args := []string{
		"exec", "resume",
		"--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"-o", reportPath,
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	args = append(args, sessionID, "Respond with exactly OK.")

	cmd := exec.CommandContext(ctx, "codex", args...)
	process.SetProcessGroup(cmd)
	out, err := process.RunLoggedCommand(cmd, "", true, nil)
	if err != nil {
		return false, fmt.Errorf("codex probe failed: %w\noutput: %s", err, string(out))
	}

	reportData, err := os.ReadFile(reportPath)
	if err != nil {
		return false, fmt.Errorf("codex probe read failed: %w", err)
	}

	return strings.TrimSpace(string(reportData)) == "OK", nil
}

func (c *Executor) Execute(ctx context.Context, opts harnessapi.RunOptions) (*harnessapi.TryResult, error) {
	tryStart := time.Now()
	prompt := harnessapi.BuildPrompt(opts)
	c.setActiveSessionID(opts.ResumeSessionID)

	schemaPath, err := writeCodexSchema()
	if err != nil {
		return nil, fmt.Errorf("codex schema write failed: %w", err)
	}
	defer os.Remove(schemaPath)

	reportFile, err := os.CreateTemp("", "codex-report-*.json")
	if err != nil {
		return nil, fmt.Errorf("codex report temp file: %w", err)
	}
	reportPath := reportFile.Name()
	reportFile.Close()

	model := c.Model
	if opts.Model != "" {
		model = opts.Model
	}

	args := []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--json"}
	if model != "" {
		args = append(args, "--model", model)
	}
	if opts.ReasoningEffort != "" {
		var warning string
		args, warning = harnessapi.ApplyReasoningEffort(args, "codex", opts.ReasoningEffort)
		defer harnessapi.EmitReasoningWarning(opts.LogPath, warning)
	}
	if opts.ResumeSessionID != "" {
		args = append(args, "resume", opts.ResumeSessionID)
	}
	args = append(args, "--output-schema", schemaPath, "-o", reportPath, prompt)

	cmd := exec.CommandContext(ctx, "codex", args...)
	if opts.WorkspaceDir != "" {
		cmd.Dir = opts.WorkspaceDir
	}
	process.SetProcessGroup(cmd)
	out, err := runCodexCommand(cmd, opts.LogPath, opts.OnStart, c.setActiveSessionID)
	if err != nil {
		os.Remove(reportPath)
		execErr := fmt.Errorf("codex exec failed: %w\noutput: %s", err, string(out))
		if ev := reliability.ParseCodexError(string(out)); ev != nil {
			return &harnessapi.TryResult{Evidence: ev, ResolvedModel: model}, execErr
		}
		// No parser-matchable in-band signal (the silent exit-1 burst wrote
		// nothing to either stream). Enrich from codex's rollout session log:
		// a matching log yields codex_session_log diagnostics; a scannable
		// sessions dir with no matching log yields a codex_no_session_log
		// harness_launch evidence so ClassifyError Priority 1 keeps retrying
		// the launch within budget. A missing/unreadable sessions dir is not an
		// error here — fall through to the runner's safe_exec_error path.
		if ev, sessErr := codexSessionLogEvidence(opts.WorkspaceDir, tryStart, time.Now()); sessErr == nil && ev != nil {
			return &harnessapi.TryResult{Evidence: ev, ResolvedModel: model}, execErr
		}
		return nil, execErr
	}

	reportData, err := os.ReadFile(reportPath)
	os.Remove(reportPath)
	if err != nil {
		return nil, fmt.Errorf("codex report read failed: %w\noutput: %s", err, string(out))
	}

	tr, err := parseCodexResult(reportData)
	if err != nil {
		return nil, err
	}
	streamSessionID, toolCalls := scanCodexEvents(out)
	if tr.SessionID == "" {
		tr.SessionID = streamSessionID
	}
	tr.ToolCalls = toolCalls
	tr.ResolvedModel = model
	c.setActiveSessionID(tr.SessionID)
	return tr, nil
}

func runCodexCommand(cmd *exec.Cmd, logPath string, onStart func(pid int), onSession func(string)) ([]byte, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout

	logFile, err := process.OpenTryLog(logPath)
	if err != nil {
		return nil, err
	}
	if logFile != nil {
		defer logFile.Close()
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if onStart != nil && cmd.Process != nil {
		onStart(cmd.Process.Pid)
	}

	var buf bytes.Buffer
	scanErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		// Match scanCodexEvents: a single codex --json event can exceed
		// bufio's 64 KB default (e.g. a large command output), and an
		// ErrTooLong here stops the drain and wedges codex on a full pipe.
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if _, err := io.WriteString(&buf, line+"\n"); err != nil {
				scanErr <- err
				return
			}
			if logFile != nil {
				if _, err := io.WriteString(logFile, line+"\n"); err != nil {
					scanErr <- err
					return
				}
			}
			if onSession != nil {
				var ev codexJSONEvent
				if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &ev); err == nil && ev.Type == "thread.started" && ev.ThreadID != "" {
					onSession(ev.ThreadID)
				}
			}
		}
		scanErr <- scanner.Err()
	}()

	streamErr := <-scanErr
	waitErr := cmd.Wait()
	if streamErr != nil {
		return buf.Bytes(), streamErr
	}
	return buf.Bytes(), waitErr
}
