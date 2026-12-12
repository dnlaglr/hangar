package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/signals"
)

// waitTimeout bounds every wait, so a broken runner fails the test instead of hanging it.
// It outlasts stopGrace, since an agent that ignores a stop is killed only after it.
const waitTimeout = 2 * stopGrace

// Fake agent messages. The session ID is always "s1" and the permission request ID is always 100.
const (
	initialized        = `{"jsonrpc":"2.0","id":$ID,"result":{"protocolVersion":1}}`
	sessionOpened      = `{"jsonrpc":"2.0","id":$ID,"result":{"sessionId":"s1"}}`
	turnEnded          = `{"jsonrpc":"2.0","id":$ID,"result":{"stopReason":"end_turn"}}`
	askPermission      = `{"jsonrpc":"2.0","id":100,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t1"},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}}`
	withdrawPermission = `{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":100}}`
)

var allow = acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{OptionId: "allow"}}

func handshake() []step {
	return []step{
		{Await: "initialize", Send: initialized},
		{Await: "session/new", Send: sessionOpened},
	}
}

func update(text string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`, text)
}

func TestPromptReturnsAfterItsUpdatesAreDelivered(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, append(handshake(),
		step{Await: "session/prompt", Send: update("one")},
		step{Send: update("two")},
		step{Send: turnEnded},
		step{Hold: true},
	))
	done := prompt(a.start())

	for _, want := range []string{"one", "two"} {
		select {
		case <-done:
			t.Fatalf("Prompt returned before update %q was delivered", want)
		default:
		}
		if got := a.nextText(); got != want {
			t.Fatalf("got update %q, want %q", got, want)
		}
	}

	res := await(t, done)
	if res.err != nil || res.reason != acp.StopReasonEndTurn {
		t.Fatalf("Prompt = %q, %v; want %q, nil", res.reason, res.err, acp.StopReasonEndTurn)
	}
}

func TestStartDeliversUpdatesSentDuringHandshake(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, []step{
		{Await: "initialize", Send: initialized},
		{Await: "session/new", Send: update("ready")},
		{Send: sessionOpened},
		{Hold: true},
	})
	started := a.startAsync()

	if got := a.nextText(); got != "ready" {
		t.Fatalf("got update %q, want %q", got, "ready")
	}
	if s := a.next(); s.Started == nil || s.Started.SessionID != "s1" {
		t.Fatalf("got %+v, want Started for session s1", s)
	}

	if err := await(t, started); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func TestAnswerDeliversDecisionOnce(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, append(handshake(),
		step{Await: "session/prompt", Send: askPermission},
		step{Await: "response", Send: turnEnded},
		step{Hold: true},
	))
	r := a.start()
	done := prompt(r)

	approval := a.next().Approval
	if approval == nil {
		t.Fatal("want an Approval signal")
	}
	if err := r.Answer(approval.ID, allow); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if err := r.Answer(approval.ID, allow); !errors.Is(err, ErrNotPending) {
		t.Fatalf("second Answer = %v, want ErrNotPending", err)
	}
	if res := await(t, done); res.err != nil {
		t.Fatalf("Prompt: %v", res.err)
	}

	a.stop()
	if received := a.received(); !strings.Contains(received, `"optionId":"allow"`) {
		t.Fatalf("agent never received the decision; it read:\n%s", received)
	}
}

func TestWithdrawnApprovalIsReportedAndCannotBeAnswered(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, append(handshake(),
		step{Await: "session/prompt", Send: askPermission},
		// Withdrawing only once the turn is cancelled guarantees Hangar saw the request first.
		step{Await: "session/cancel", Send: withdrawPermission},
		step{Send: turnEnded},
		step{Hold: true},
	))
	r := a.start()
	done := prompt(r)

	approval := a.next().Approval
	if approval == nil {
		t.Fatal("want an Approval signal")
	}

	if err := r.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	withdrawn := a.next().Withdrawn
	if withdrawn == nil || withdrawn.ID != approval.ID {
		t.Fatalf("got Withdrawn %+v, want ID %q", withdrawn, approval.ID)
	}

	if err := r.Answer(approval.ID, allow); !errors.Is(err, ErrNotPending) {
		t.Fatalf("Answer after withdrawal = %v, want ErrNotPending", err)
	}
	if res := await(t, done); res.err != nil {
		t.Fatalf("Prompt: %v", res.err)
	}
}

// An agent that exits mid-turn must not lose updates to a slow supervisor,
// and Exit must come after all of them.
func TestExitFollowsEveryUpdateWhenAgentExits(t *testing.T) {
	t.Parallel()
	const n = 50
	script := append(handshake(), step{Await: "session/prompt"})
	for i := range n {
		script = append(script, step{Send: update(strconv.Itoa(i))})
	}
	a := newFakeAgent(t, script) // the script ends mid-turn, so the agent exits
	done := prompt(a.start())

	// A supervisor slower than the agent: the agent exits while its updates are still queued.
	time.Sleep(200 * time.Millisecond)
	for i := range n {
		if got, want := a.nextText(), strconv.Itoa(i); got != want {
			t.Fatalf("got update %q, want %q", got, want)
		}
	}
	if s := a.next(); s.Exit == nil {
		t.Fatalf("got %+v after the last update, want Exit", s)
	}
	if res := await(t, done); res.err == nil {
		t.Fatal("Prompt succeeded, want an error once the agent exited")
	}
}

// When the SDK gives up on an agent, the supervisor must still get Exit instead of waiting forever.
func TestExitArrivesWhenSDKDropsConnection(t *testing.T) {
	t.Parallel()
	// More than the agent SDK queues.
	const n = 1100
	script := append(handshake(), step{Await: "session/prompt"})
	for i := range n {
		script = append(script, step{Send: update(strconv.Itoa(i))})
	}
	script = append(script, step{Hold: true})

	a := newFakeAgent(t, script)
	done := prompt(a.start())

	// A stalled supervisor.
	time.Sleep(500 * time.Millisecond)
	for !a.exited {
		a.next()
	}

	if res := await(t, done); res.err == nil {
		t.Fatal("Prompt succeeded, want an error once the connection dropped")
	}
}

func TestStopEndsAgentWithExit(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, append(handshake(), step{Hold: true}))
	a.start()
	a.stop()
}

func TestStartFailsOnUnsupportedProtocolVersion(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, []step{
		{Await: "initialize", Send: `{"jsonrpc":"2.0","id":$ID,"result":{"protocolVersion":2}}`},
		{Hold: true},
	})
	if err := await(t, a.startAsync()); err == nil {
		t.Fatal("Start succeeded, want a protocol version error")
	}
}

func TestAgentEnvironment(t *testing.T) {
	t.Setenv("HANGAR_TEST_INHERITED", "1")

	for _, tc := range []struct {
		name       string
		inheritEnv bool
		want       bool
	}{
		{"inherits Hangar's environment", true, true},
		{"gets only its own Env", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeAgent(t, append(handshake(), step{Hold: true}))
			a.opts.Spec.InheritEnv = tc.inheritEnv
			a.start()
			a.stop()

			if got := slices.Contains(a.env(), "HANGAR_TEST_INHERITED=1"); got != tc.want {
				t.Fatalf("agent sees HANGAR_TEST_INHERITED: %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeAgent launches the test binary as a scripted agent and plays the supervisor's side.
type fakeAgent struct {
	t          *testing.T
	opts       StartOptions
	signals    chan signals.Signal
	transcript string

	runner *Runner
	exited bool
}

func newFakeAgent(t *testing.T, script []step) *fakeAgent {
	t.Helper()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "script.json")
	raw, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	a := &fakeAgent{t: t, signals: make(chan signals.Signal), transcript: filepath.Join(dir, "transcript.jsonl")}
	a.opts = StartOptions{
		Spec: LaunchSpec{
			Command: exe,
			Env:     []string{fakeAgentEnv + "=" + scriptPath, fakeTranscriptEnv + "=" + a.transcript},
		},
		Dir:     dir,
		Stderr:  os.Stderr,
		Signals: a.signals,
	}

	// Registered after TempDir, so it runs first: Windows cannot delete files a live agent holds.
	t.Cleanup(func() {
		if a.runner != nil && !a.exited {
			a.stop()
		}
	})
	return a
}

// startAsync calls Start in the background, leaving the test free to read signals meanwhile.
func (a *fakeAgent) startAsync() <-chan error {
	started := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()

		r, err := Start(ctx, a.opts)
		a.runner = r // published to the test by the send below
		started <- err
	}()
	return started
}

func (a *fakeAgent) start() *Runner {
	a.t.Helper()
	started := a.startAsync()

	if s := a.next(); s.Started == nil {
		a.t.Fatalf("got %+v, wanted Started", s)
	}
	if err := await(a.t, started); err != nil {
		a.t.Fatalf("Start: %v", err)
	}

	return a.runner
}

// stop stops the agent and reads signals until Exit.
func (a *fakeAgent) stop() {
	a.t.Helper()
	a.runner.Stop()
	for !a.exited {
		a.next()
	}
}

func (a *fakeAgent) next() signals.Signal {
	a.t.Helper()
	s := await(a.t, a.signals)
	if s.Exit != nil {
		a.exited = true
	}
	return s
}

// nextText reads the next signal, which must be an agent message.
func (a *fakeAgent) nextText() string {
	a.t.Helper()
	s := a.next()
	if s.Update == nil || s.Update.Update.AgentMessageChunk == nil || s.Update.Update.AgentMessageChunk.Content.Text == nil {
		a.t.Fatalf("got %+v, want an agent message", s)
	}
	return s.Update.Update.AgentMessageChunk.Content.Text.Text
}

// env returns the agent's environment. Call it only after the agent has exited.
func (a *fakeAgent) env() []string {
	a.t.Helper()
	f, err := os.Open(a.transcript)
	if err != nil {
		a.t.Fatal(err)
	}
	defer f.Close()

	in := bufio.NewScanner(f)
	in.Buffer(nil, 10<<20)
	var env []string
	if !in.Scan() || json.Unmarshal(in.Bytes(), &env) != nil {
		a.t.Fatal("transcript has no environment line")
	}
	return env
}

// received returns every message the agent read. Call it only after the agent has exited.
func (a *fakeAgent) received() string {
	a.t.Helper()
	raw, err := os.ReadFile(a.transcript)
	if err != nil {
		a.t.Fatal(err)
	}
	_, messages, _ := strings.Cut(string(raw), "\n")
	return messages
}

type promptResult struct {
	reason acp.StopReason
	err    error
}

func prompt(r *Runner) <-chan promptResult {
	done := make(chan promptResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()

		reason, err := r.Prompt(ctx, "hi")
		done <- promptResult{reason, err}
	}()
	return done
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitTimeout):
		t.Fatal("timed out")
		panic("unreachable")
	}
}
