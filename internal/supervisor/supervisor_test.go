package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/signals"
)

// fakeAgentEnv makes the test binary run as a fake agent. Its value is the mode: "normal" or "hang".
const fakeAgentEnv = "HANGAR_SUPERVISOR_FAKE_AGENT"

// timeout bounds every wait. It outlasts the runner's stopGrace.
const timeout = 15 * time.Second

var allow = acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{OptionId: "allow"}}

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeAgentEnv); mode != "" {
		a := &fakeAgent{hang: mode == "hang"}
		a.conn = acp.NewAgentSideConnection(a, os.Stdout, os.Stdin)
		<-a.conn.Done() // Hangar closed stdin
		os.Stdout.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestTurnsArriveTaggedAndInOrder(t *testing.T) {
	t.Parallel()
	s, out, fake := newSupervisor(t)
	ctx := context.Background()

	if err := s.Start(ctx, "c1", fake("normal")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Start(ctx, "c1", fake("normal")); !errors.Is(err, ErrRunning) {
		t.Fatalf("second Start = %v, want ErrRunning", err)
	}
	if sig := next(t, out); sig.ChatID != "c1" || sig.Started == nil {
		t.Fatalf("got %+v, want Started for c1", sig)
	}

	// The second turn starts the moment the first one's TurnEnded arrives.
	for turn := 1; turn <= 2; turn++ {
		if err := s.Prompt("c1", "hello"); err != nil {
			t.Fatalf("turn %d: Prompt: %v", turn, err)
		}
		if err := s.Prompt("c1", "again"); !errors.Is(err, ErrTurnRunning) {
			t.Fatalf("turn %d: second Prompt = %v, want ErrTurnRunning", turn, err)
		}
		if sig := next(t, out); sig.ChatID != "c1" || sig.Update == nil {
			t.Fatalf("turn %d: got %+v, want an update for c1", turn, sig)
		}
		sig := next(t, out)
		if sig.Approval == nil {
			t.Fatalf("turn %d: got %+v, want an approval", turn, sig)
		}
		if err := s.Answer("c1", sig.Approval.ID, allow); err != nil {
			t.Fatalf("turn %d: Answer: %v", turn, err)
		}
		if sig := next(t, out); sig.TurnEnded == nil || sig.TurnEnded.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("turn %d: got %+v, want TurnEnded with end_turn", turn, sig)
		}
	}

	if err := s.Stop(ctx, "c1"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if sig := next(t, out); sig.Exit == nil {
		t.Fatalf("got %+v, want Exit", sig)
	}
}

// forward must update the Supervisor's state before it passes a signal on, and hold Exit back
// until the running turn has reported. A real agent rarely produces these orderings, so forward is driven directly.
func TestForwardOrdering(t *testing.T) {
	t.Parallel()
	out := make(chan signals.ChatSignal) // unbuffered: each receive below completes forward's send
	s := New(out)
	a := &agent{signals: make(chan signals.Signal, 2), gone: make(chan struct{}), turn: true}
	s.agents["c1"] = a
	go s.forward("c1", a)

	// The agent exits before its turn reports, as it can when it crashes mid-turn.
	a.signals <- signals.Signal{Exit: &signals.Exit{}}
	a.signals <- signals.Signal{TurnEnded: &signals.TurnEnded{}}

	if sig := next(t, out); sig.TurnEnded == nil {
		t.Fatalf("got %+v, want TurnEnded before Exit", sig)
	}
	s.mu.Lock()
	turn := a.turn
	s.mu.Unlock()
	if turn {
		t.Fatal("turn still marked running when TurnEnded arrived")
	}

	if sig := next(t, out); sig.Exit == nil {
		t.Fatalf("got %+v, want Exit", sig)
	}
	if s.has("c1") {
		t.Fatal("chat still had an agent when Exit arrived")
	}
}

// An agent that dies mid-turn ends the turn with an error, then exits, and the chat can start again.
func TestCrashEndsTurnBeforeExit(t *testing.T) {
	t.Parallel()
	s, out, fake := newSupervisor(t)
	ctx := context.Background()

	if err := s.Start(ctx, "c1", fake("normal")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	next(t, out) // Started
	if err := s.Prompt("c1", "crash"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	if sig := next(t, out); sig.TurnEnded == nil || sig.TurnEnded.Error == nil {
		t.Fatalf("got %+v, want TurnEnded with an error", sig)
	}
	if sig := next(t, out); sig.Exit == nil || sig.Exit.Error == nil {
		t.Fatalf("got %+v, want Exit with an error", sig)
	}
	// The chat was removed before Exit was passed on.
	if err := s.Start(ctx, "c1", fake("normal")); err != nil {
		t.Fatalf("Start after Exit: %v", err)
	}
}

func TestFailedStartLeavesNoAgent(t *testing.T) {
	t.Parallel()
	s, out, _ := newSupervisor(t)
	missing := StartOptions{Spec: LaunchSpec{Command: filepath.Join(t.TempDir(), "missing")}, Dir: t.TempDir()}

	// The second Start would get ErrRunning if the first had left its entry behind.
	for range 2 {
		if err := s.Start(context.Background(), "c1", missing); err == nil || errors.Is(err, ErrRunning) {
			t.Fatalf("Start = %v, want the launch error", err)
		}
	}
	select {
	case sig := <-out:
		t.Fatalf("got %+v, want no signals", sig)
	default:
	}
}

// Quit must also stop an agent that is still in its handshake.
func TestStopAllAbortsHandshake(t *testing.T) {
	t.Parallel()
	s, out, fake := newSupervisor(t)
	opts := fake("hang")

	started := make(chan error, 1)
	go func() { started <- s.Start(context.Background(), "c1", opts) }()
	for !s.has("c1") {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.StopAll(ctx); err != nil {
		t.Fatalf("StopAll: %v", err)
	}
	if err := <-started; err == nil {
		t.Fatal("Start succeeded, want the aborted handshake's error")
	}
	select {
	case sig := <-out:
		t.Fatalf("got %+v, want no signals", sig)
	default:
	}
}

// newSupervisor returns a Supervisor whose agents are stopped when the test ends,
// and a function that makes StartOptions for the fake agent in a given mode.
func newSupervisor(t *testing.T) (*Supervisor, <-chan signals.ChatSignal, func(mode string) StartOptions) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	// Buffered, so a test can call Stop without reading at the same time.
	out := make(chan signals.ChatSignal, 64)
	s := New(out)
	// Registered after TempDir, so it runs first: Windows cannot delete a directory a live agent is in.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_ = s.StopAll(ctx)
	})

	fake := func(mode string) StartOptions {
		return StartOptions{Spec: LaunchSpec{Command: exe, Env: []string{fakeAgentEnv + "=" + mode}}, Dir: dir}
	}
	return s, out, fake
}

func next(t *testing.T, out <-chan signals.ChatSignal) signals.ChatSignal {
	t.Helper()
	select {
	case sig := <-out:
		return sig
	case <-time.After(timeout):
		t.Fatal("timed out waiting for a signal")
		return signals.ChatSignal{}
	}
}

func (s *Supervisor) has(chatID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.agents[chatID]
	return ok
}

// fakeAgent embeds the nil interface to satisfy acp.Agent. A method it doesn't define panics if called.
type fakeAgent struct {
	acp.Agent
	conn *acp.AgentSideConnection
	hang bool // never answer initialize
}

func (a *fakeAgent) Initialize(ctx context.Context, _ acp.InitializeRequest) (acp.InitializeResponse, error) {
	if a.hang {
		<-ctx.Done()
		return acp.InitializeResponse{}, ctx.Err()
	}
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}, nil
}

func (a *fakeAgent) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "s1"}, nil
}

func (a *fakeAgent) Cancel(context.Context, acp.CancelNotification) error { return nil }

// Prompt "crash" exits mid-turn. Anything else streams one chunk, asks permission, and ends the turn.
func (a *fakeAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	if req.Prompt[0].Text.Text == "crash" {
		os.Stdout.Close() // a race-enabled binary waits a second before it exits
		os.Exit(3)
	}
	_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: req.SessionId, Update: acp.UpdateAgentMessageText("hi")})
	res, err := a.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: req.SessionId,
		ToolCall:  acp.ToolCallUpdate{ToolCallId: "t1"},
		Options:   []acp.PermissionOption{{OptionId: "allow", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
	})
	if err != nil || res.Outcome.Selected == nil {
		return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}
