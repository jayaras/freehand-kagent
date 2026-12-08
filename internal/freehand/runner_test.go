package freehand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// These tests drive a real `freehand acp` process. Set FREEHAND_BIN to a FreeHand executable to run them.
func freehandBin(t *testing.T) string {
	bin := os.Getenv("FREEHAND_BIN")
	if bin == "" {
		t.Skip("FREEHAND_BIN is not set")
	}
	return bin
}

// fakeResponses is a scripted OpenAI Responses API that streams one reply per request.
type fakeResponses struct {
	mu     sync.Mutex
	bodies []string
	reply  func(body string) map[string]any
}

func (f *fakeResponses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(raw))
	k := len(f.bodies)
	f.mu.Unlock()
	item := f.reply(string(raw))
	resp := map[string]any{"id": fmt.Sprintf("resp%d", k), "status": "completed", "model": "fake",
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}
	w.Header().Set("Content-Type", "text/event-stream")
	events := []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": resp["id"], "status": "in_progress", "output": []any{}}},
		{"type": "response.output_item.added", "output_index": 0, "item": item},
	}
	if item["type"] == "message" {
		events = append(events, map[string]any{"type": "response.output_text.delta", "output_index": 0,
			"delta": item["content"].([]any)[0].(map[string]any)["text"]})
	}
	resp["output"] = []any{}
	events = append(events,
		map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "response": resp})
	for _, event := range events {
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
}

func (f *fakeResponses) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

func say(text string) map[string]any {
	return map[string]any{"type": "message", "id": "msg1", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
}

func bash(command string) map[string]any {
	args, _ := json.Marshal(map[string]any{"command": command, "description": "run " + command})
	return map[string]any{"type": "function_call", "id": "fc1", "call_id": "call1", "name": "bash", "arguments": string(args)}
}

type recorder struct {
	mu       sync.Mutex
	sessions []string
	text     strings.Builder
	calls    []runtime.ToolCall
	results  []runtime.ToolResult
	called   chan struct{}
}

func newRecorder() *recorder { return &recorder{called: make(chan struct{}, 16)} }

func (r *recorder) SessionStarted(e runtime.SessionStarted) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, e.ContinuationID)
	return nil
}

func (r *recorder) TextDelta(e runtime.TextDelta) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.WriteString(e.Text)
	return nil
}

func (r *recorder) ToolCall(e runtime.ToolCall) error {
	r.mu.Lock()
	r.calls = append(r.calls, e)
	r.mu.Unlock()
	r.called <- struct{}{}
	return nil
}

func (r *recorder) ToolResult(e runtime.ToolResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = append(r.results, e)
	return nil
}

func (r *recorder) ModelCall(runtime.ModelCall) {}

func newRunner(t *testing.T, model http.Handler) *Runner {
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	home, workspace := t.TempDir(), t.TempDir()
	plan := Plan{Settings: Settings{
		Provider: providerResponses, Model: "fake", APIBase: srv.URL, APIKeyEnv: "FREEHAND_TEST_KEY",
		Auth: "api_key", SessionTitles: "off",
	}, Instruction: "Reply tersely."}
	if err := plan.WriteHome(home); err != nil {
		t.Fatal(err)
	}
	return &Runner{
		Executable: freehandBin(t), Home: home, Workspace: workspace,
		Environment: append(os.Environ(), "FREEHAND_TEST_KEY=kagent-credential-injected"),
		CancelGrace: 15 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestTurnsContinueTheSameSession(t *testing.T) {
	model := &fakeResponses{reply: func(body string) map[string]any {
		switch {
		case strings.Contains(body, "second question"):
			return say("second answer")
		case strings.Contains(body, "function_call_output"):
			return say("first answer")
		default:
			return bash("echo hello-from-bash")
		}
	}}
	runner := newRunner(t, model)

	first := newRecorder()
	outcome, err := runner.Run(context.Background(), runtime.Turn{Prompt: "first question"}, first)
	if err != nil || outcome.Failure != nil || outcome.Pending != nil {
		t.Fatalf("first turn: outcome %+v, err %v", outcome, err)
	}
	if len(first.sessions) != 1 || ValidateSessionID(first.sessions[0]) != nil {
		t.Fatalf("first turn started sessions %q", first.sessions)
	}
	if len(first.calls) != 1 || first.calls[0].Name != "bash" || first.calls[0].Arguments["command"] != "echo hello-from-bash" {
		t.Fatalf("tool calls %+v", first.calls)
	}
	if len(first.results) != 1 || first.results[0].ID != first.calls[0].ID || first.results[0].IsError ||
		!strings.Contains(fmt.Sprint(first.results[0].Result), "hello-from-bash") {
		t.Fatalf("tool results %+v", first.results)
	}
	if got := first.text.String(); got != "first answer" {
		t.Fatalf("first turn text %q", got)
	}

	second := newRecorder()
	outcome, err = runner.Run(context.Background(), runtime.Turn{Prompt: "second question", ContinuationID: first.sessions[0]}, second)
	if err != nil || outcome.Failure != nil {
		t.Fatalf("second turn: outcome %+v, err %v", outcome, err)
	}
	if len(second.sessions) != 0 || len(second.calls) != 0 || second.text.String() != "second answer" {
		t.Fatalf("second turn replayed history: sessions %q, calls %+v, text %q", second.sessions, second.calls, second.text.String())
	}
	requests := model.requests()
	if last := requests[len(requests)-1]; !strings.Contains(last, "hello-from-bash") || !strings.Contains(last, "first question") {
		t.Fatalf("second turn's model request lacks the first turn's history: %s", last)
	}
}

func TestCancelStopsARunningCommand(t *testing.T) {
	model := &fakeResponses{reply: func(body string) map[string]any {
		if strings.Contains(body, "function_call_output") {
			return say("finished")
		}
		return bash("sleep 60")
	}}
	runner := newRunner(t, model)
	sink := newRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-sink.called
		cancel()
	}()
	start := time.Now()
	_, err := runner.Run(ctx, runtime.Turn{Prompt: "sleep"}, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("cancellation took %s", elapsed)
	}
	if len(sink.results) != 1 || sink.results[0].Status != runtime.ToolUnfinished || sink.results[0].ID != sink.calls[0].ID {
		t.Fatalf("canceled tool call results %+v", sink.results)
	}
}

// FreeHand's ACP adapter replaces provider errors with a fixed message, because they can carry
// secrets. Operators still need the reason, so the runner logs it from FreeHand's journal.
func TestFailedTurnLogsTheProviderError(t *testing.T) {
	model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"Incorrect API key provided: kagent-c**********cted","type":"invalid_request_error","code":"invalid_api_key"}}`)
	})
	runner := newRunner(t, model)
	var logs strings.Builder
	runner.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	outcome, err := runner.Run(context.Background(), runtime.Turn{Prompt: "hi"}, newRecorder())
	if err != nil || outcome.Failure == nil {
		t.Fatalf("outcome %+v, err %v", outcome, err)
	}
	if strings.Contains(outcome.Failure.Message, "Incorrect API key") {
		t.Fatalf("provider error reached the public failure message: %q", outcome.Failure.Message)
	}
	if !strings.Contains(logs.String(), "Incorrect API key provided") {
		t.Fatalf("log lacks the provider error:\n%s", logs.String())
	}
}

// slowSink stands in for kagent's sink, which persists each event through the control plane.
type slowSink struct{ *recorder }

func (s slowSink) ToolCall(e runtime.ToolCall) error {
	time.Sleep(50 * time.Millisecond)
	return s.recorder.ToolCall(e)
}

func (s slowSink) ToolResult(e runtime.ToolResult) error {
	time.Sleep(50 * time.Millisecond)
	return s.recorder.ToolResult(e)
}

// A turn that emits events faster than the sink persists them keeps the ACP queue non-empty;
// cancellation must still win.
func TestCancelWinsOverABackloggedEventStream(t *testing.T) {
	runner := newRunner(t, &fakeResponses{reply: func(string) map[string]any { return bash("true") }})
	sink := slowSink{newRecorder()}
	sink.called = make(chan struct{}, 10000)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 20 {
			<-sink.called
		}
		cancel()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := runner.Run(ctx, runtime.Turn{Prompt: "loop forever"}, sink)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run ignored cancellation while events were backlogged")
	}
}

// FreeHand starts each command in its own session, so a background job outlives the ACP process
// unless the runner reaps it. Reaping kills every process of this uid, so this runs only when
// FREEHAND_REAP_TEST=1, inside the image.
func TestBackgroundJobsDoNotOutliveTheTurn(t *testing.T) {
	if os.Getenv("FREEHAND_REAP_TEST") != "1" {
		t.Skip("FREEHAND_REAP_TEST is not set")
	}
	model := &fakeResponses{reply: func(body string) map[string]any {
		if strings.Contains(body, "function_call_output") {
			return say("started")
		}
		return bash("sleep 31337 > /dev/null 2>&1 & echo started")
	}}
	runner := newRunner(t, model)
	strays := func() int {
		out, _ := exec.Command("pgrep", "-f", "sleep 31337").Output()
		return len(strings.Fields(string(out)))
	}
	if _, err := runner.Run(context.Background(), runtime.Turn{Prompt: "start"}, newRecorder()); err != nil {
		t.Fatal(err)
	}
	if strays() == 0 {
		t.Fatal("without reaping the background job should survive; the test no longer exercises reaping")
	}
	runner.ReapUserProcesses = true
	if _, err := runner.Run(context.Background(), runtime.Turn{Prompt: "start"}, newRecorder()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := strays(); n != 0 {
		t.Fatalf("%d background jobs outlived the turn", n)
	}
}

// Reloading a session replays its whole history over ACP. Unpatched FreeHand drops the connection
// once the replay outruns its 128-frame output queue, so a long conversation could not continue.
func TestLongConversationStillContinues(t *testing.T) {
	model := &fakeResponses{}
	model.reply = func(body string) map[string]any {
		switch {
		case strings.Contains(body, "next question"):
			return say("still here")
		case len(model.requests()) <= 150:
			return bash("true")
		default:
			return say("done")
		}
	}
	runner := newRunner(t, model)
	first := newRecorder()
	first.called = make(chan struct{}, 200)
	if _, err := runner.Run(context.Background(), runtime.Turn{Prompt: "loop"}, first); err != nil {
		t.Fatal(err)
	}
	if len(first.calls) != 150 {
		t.Fatalf("first turn made %d tool calls, want 150", len(first.calls))
	}
	second := newRecorder()
	outcome, err := runner.Run(context.Background(), runtime.Turn{Prompt: "next question", ContinuationID: first.sessions[0]}, second)
	if err != nil || outcome.Failure != nil || second.text.String() != "still here" {
		t.Fatalf("second turn: outcome %+v, err %v, text %q", outcome, err, second.text.String())
	}
}

func TestUnknownSessionIsAbandoned(t *testing.T) {
	runner := newRunner(t, &fakeResponses{reply: func(string) map[string]any { return say("unused") }})
	_, err := runner.Run(context.Background(), runtime.Turn{Prompt: "hi", ContinuationID: "missing"}, newRecorder())
	if !errors.Is(err, runtime.ErrSessionAbandoned) {
		t.Fatalf("Run returned %v, want ErrSessionAbandoned", err)
	}
}
