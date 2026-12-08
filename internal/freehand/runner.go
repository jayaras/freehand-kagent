package freehand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ValidateSessionID accepts the FreeHand session IDs that ACP session/load accepts.
func ValidateSessionID(id string) error {
	if !sessionIDPattern.MatchString(id) {
		return fmt.Errorf("invalid FreeHand session ID %q", id)
	}
	return nil
}

// Runner runs each kagent turn in a fresh `freehand acp` process. FreeHand keeps the conversation
// under Home, so a later turn, or a turn after a snapshot restore, continues it with session/load.
type Runner struct {
	Executable  string
	Home        string
	Workspace   string
	Environment []string
	MCPServers  []MCPServer
	// CancelGrace bounds how long a canceled turn may take to stop before the process is killed.
	CancelGrace time.Duration
	Logger      *slog.Logger
	// ReapUserProcesses kills every other process of this uid after each turn. Set it only where the
	// adapter is the sole intended process for its uid, as in the image.
	ReapUserProcesses bool
}

type stopReason string

// outcomes maps ACP stop reasons to the turn result. A cancellation kagent requested never reaches it.
var outcomes = map[stopReason]runtime.Outcome{
	"end_turn":          {},
	"cancelled":         {Failure: &runtime.Failure{Message: "FreeHand stopped the turn before it finished"}},
	"refusal":           {Failure: &runtime.Failure{Message: "The model refused the request"}},
	"max_tokens":        {Failure: &runtime.Failure{Message: "The model's context window is full"}},
	"max_turn_requests": {Failure: &runtime.Failure{Message: "FreeHand reached its turn limit"}},
}

func (r *Runner) Run(ctx context.Context, turn runtime.Turn, sink runtime.EventSink) (runtime.Outcome, error) {
	proc, err := r.start()
	if err != nil {
		return runtime.Outcome{}, err
	}
	defer func() {
		proc.stop(r.Logger)
		if r.ReapUserProcesses {
			reapUserProcesses()
		}
	}()

	c := proc.conn
	if err := c.call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, nil); err != nil {
		return runtime.Outcome{}, proc.explain("initialize FreeHand ACP", err)
	}
	sessionID := turn.ContinuationID
	if sessionID == "" {
		var created struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.call(ctx, "session/new", r.sessionParams(""), &created); err != nil {
			return runtime.Outcome{}, proc.explain("create FreeHand session", err)
		}
		if err := ValidateSessionID(created.SessionID); err != nil {
			return runtime.Outcome{}, err
		}
		sessionID = created.SessionID
		if err := sink.SessionStarted(runtime.SessionStarted{ContinuationID: sessionID}); err != nil {
			return runtime.Outcome{}, err
		}
	} else if err := c.call(ctx, "session/load", r.sessionParams(sessionID), nil); err != nil {
		// session/load replays history as session/update frames before its response; call discards them.
		var rpc *rpcError
		if errors.As(err, &rpc) {
			return runtime.Outcome{}, fmt.Errorf("%w: %v", runtime.ErrSessionAbandoned, err)
		}
		return runtime.Outcome{}, proc.explain("load FreeHand session", err)
	}

	promptID, err := c.request("session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]string{{"type": "text", "text": turn.Prompt}},
	})
	if err != nil {
		return runtime.Outcome{}, proc.explain("send prompt", err)
	}
	t := &turnState{sink: sink, tools: map[string]string{}}

	// Once the turn must stop (kagent canceled it, or the sink refused an event), ask FreeHand to
	// cancel and keep draining until it answers the prompt, for at most CancelGrace.
	waitCtx := ctx
	var stopErr error
	releaseGrace := func() {}
	defer func() {
		releaseGrace()
		if stopErr != nil {
			t.closeOpenTools()
		}
	}()
	beginStop := func(cause error) error {
		stopErr = cause
		if err := c.notify("session/cancel", map[string]string{"sessionId": sessionID}); err != nil {
			return &runtime.CancellationError{Err: errors.Join(stopErr, proc.explain("cancel FreeHand turn", err))}
		}
		waitCtx, releaseGrace = context.WithTimeout(context.WithoutCancel(ctx), r.CancelGrace)
		return nil
	}

	for {
		msg, err := c.next(waitCtx)
		if err != nil {
			if stopErr == nil && ctx.Err() != nil {
				if err := beginStop(ctx.Err()); err != nil {
					return runtime.Outcome{}, err
				}
				continue
			}
			if stopErr != nil {
				return runtime.Outcome{}, &runtime.CancellationError{Err: errors.Join(stopErr, proc.explain("stop FreeHand turn", err))}
			}
			return runtime.Outcome{}, proc.explain("run FreeHand turn", err)
		}
		switch {
		case msg.Method == "session/update" && stopErr == nil:
			if err := t.apply(msg.Params); err != nil {
				if err := beginStop(err); err != nil {
					return runtime.Outcome{}, err
				}
			}
		case msg.ID != nil && *msg.ID == promptID && msg.Method == "":
			if stopErr != nil {
				return runtime.Outcome{}, stopErr
			}
			if msg.Error != nil {
				r.logTurnFailure(sessionID)
				return runtime.Outcome{Failure: &runtime.Failure{Message: msg.Error.Message}}, nil
			}
			var result struct {
				StopReason stopReason `json:"stopReason"`
			}
			if err := json.Unmarshal(msg.Result, &result); err != nil {
				return runtime.Outcome{}, fmt.Errorf("decode prompt result: %w", err)
			}
			outcome, ok := outcomes[result.StopReason]
			if !ok {
				return runtime.Outcome{}, fmt.Errorf("unknown FreeHand stop reason %q", result.StopReason)
			}
			if outcome.Failure != nil {
				r.logTurnFailure(sessionID)
			}
			return outcome, nil
		}
	}
}

// logTurnFailure logs why FreeHand ended the turn, from the session journal. ACP replaces provider
// errors with a fixed message because they can carry secrets, so the reason goes only to the
// operator's log, never into the task.
func (r *Runner) logTurnFailure(sessionID string) {
	raw, err := os.ReadFile(filepath.Join(r.Home, "sessions", sessionID, "log", "journal.jsonl"))
	if err != nil {
		r.Logger.Warn("FreeHand turn failed; its journal is unreadable", "session", sessionID, "error", err)
		return
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var entry struct {
			Kind    string `json:"kind"`
			Status  string `json:"status"`
			Summary string `json:"summary"`
		}
		if json.Unmarshal([]byte(lines[i]), &entry) != nil || entry.Kind != "turn_end" {
			continue
		}
		const limit = 4 << 10
		if len(entry.Summary) > limit {
			entry.Summary = entry.Summary[:limit]
		}
		r.Logger.Warn("FreeHand turn failed", "session", sessionID, "status", entry.Status, "reason", entry.Summary)
		return
	}
	r.Logger.Warn("FreeHand turn failed without a recorded reason", "session", sessionID)
}

func (r *Runner) sessionParams(sessionID string) map[string]any {
	// ACP requires a list here; a nil slice would encode as null.
	params := map[string]any{"cwd": r.Workspace, "mcpServers": append([]MCPServer{}, r.MCPServers...)}
	if sessionID != "" {
		params["sessionId"] = sessionID
	}
	return params
}

// turnState translates one prompt's session/update notifications into runtime events.
type turnState struct {
	sink  runtime.EventSink
	tools map[string]string
}

type sessionUpdate struct {
	Kind       string          `json:"sessionUpdate"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	Title      string          `json:"title"`
	ToolKind   string          `json:"kind"`
	Status     string          `json:"status"`
	RawInput   map[string]any  `json:"rawInput"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (t *turnState) apply(params json.RawMessage) error {
	var envelope struct {
		Update sessionUpdate `json:"update"`
	}
	if err := json.Unmarshal(params, &envelope); err != nil {
		return fmt.Errorf("decode session/update: %w", err)
	}
	u := envelope.Update
	switch u.Kind {
	case "agent_message_chunk":
		var block textBlock
		if err := json.Unmarshal(u.Content, &block); err != nil || block.Type != "text" || block.Text == "" {
			return nil
		}
		return t.sink.TextDelta(runtime.TextDelta{Text: block.Text})
	case "tool_call":
		name := u.Title
		if u.ToolKind == "execute" {
			name = "bash"
		}
		t.tools[u.ToolCallID] = name
		return t.sink.ToolCall(runtime.ToolCall{ID: u.ToolCallID, Name: name, Arguments: u.RawInput})
	case "tool_call_update":
		// In-progress updates repeat the cumulative output; only the final status carries a result.
		if u.Status != "completed" && u.Status != "failed" {
			return nil
		}
		name, ok := t.tools[u.ToolCallID]
		if !ok {
			return nil
		}
		delete(t.tools, u.ToolCallID)
		return t.sink.ToolResult(runtime.ToolResult{
			ID: u.ToolCallID, Name: name, Result: toolOutput(u.Content), IsError: u.Status == "failed",
		})
	}
	return nil
}

// closeOpenTools reports every tool call a stopped turn left without a result. The sink may already
// refuse events, so its errors are ignored.
func (t *turnState) closeOpenTools() {
	for id, name := range t.tools {
		_ = t.sink.ToolResult(runtime.ToolResult{
			ID: id, Name: name, Result: "stopped before it finished", IsError: true, Status: runtime.ToolUnfinished,
		})
	}
	clear(t.tools)
}

func toolOutput(raw json.RawMessage) string {
	var items []struct {
		Content textBlock `json:"content"`
	}
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return ""
	}
	return items[0].Content.Text
}

// process is one `freehand acp` child in its own process group. FreeHand runs each bash command in a
// new session, outside that group; Runner.ReapUserProcesses covers those.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	conn   *conn
	stderr *tail
	exited chan struct{}
}

func (r *Runner) start() (*process, error) {
	cmd := exec.Command(r.Executable, "acp")
	cmd.Dir = r.Workspace
	cmd.Env = append(append([]string(nil), r.Environment...), "FREEHAND_HOME="+r.Home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &tail{limit: 16 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start FreeHand: %w", err)
	}
	p := &process{cmd: cmd, stdin: stdin, conn: newConn(stdout, stdin), stderr: stderr, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

// stop closes stdin, which makes FreeHand cancel its turns and exit, then kills the process group.
func (p *process) stop(logger *slog.Logger) {
	_ = p.stdin.Close()
	select {
	case <-p.exited:
	case <-time.After(10 * time.Second):
		logger.Warn("FreeHand did not exit after stdin closed; killing it")
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.exited
}

func (p *process) explain(action string, err error) error {
	if stderr := p.stderr.String(); stderr != "" {
		return fmt.Errorf("%s: %w; FreeHand stderr: %s", action, err, stderr)
	}
	return fmt.Errorf("%s: %w", action, err)
}

// tail keeps the last limit bytes written to it.
type tail struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
