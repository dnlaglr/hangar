// Package runner spawns and manages a single agent process.
//
// The runner package utilizes the agent client protocol (ACP) to communicate with a supported agent.
// It never communicates with anything outside the single agent process it manages and only reports to the supervisor through its signal channel.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/signals"
)

// stopGrace is how long an agent has to exit on its own before it is killed.
const stopGrace = 5 * time.Second

type LaunchSpec struct {
	Command string
	Args    []string
	Env     []string
	// InheritEnv starts from Hangar's environment, with Env entries overriding it.
	InheritEnv bool
}

type StartOptions struct {
	Spec LaunchSpec
	// Dir is both the process working directory and the ACP session cwd.
	Dir    string
	Stderr io.Writer
	// Signals receives every signal from the agent.
	// Started follows a successful handshake and Exit is always last.
	// The caller must keep reading it, including during Prompt, from before Start until Start fails or Exit arrives.
	Signals chan<- signals.Signal
}

type Runner struct {
	SessionID acp.SessionId
	conn      *acp.ClientSideConnection
	client    *hangarClient

	signals chan<- signals.Signal
	stdout  *markedStdout
	stop    context.CancelFunc
}

// Start launches the agent and opens an ACP session in opts.Dir.
// ctx bounds only the handshake. The agent runs until Stop is called or it exits.
func Start(ctx context.Context, opts StartOptions) (*Runner, error) {
	if opts.Signals == nil {
		return nil, errors.New("runner: StartOptions.Signals is nil")
	}

	procCtx, stop := context.WithCancel(context.Background())

	cmd := exec.CommandContext(procCtx, opts.Spec.Command, opts.Spec.Args...)
	cmd.Dir = opts.Dir
	if opts.Spec.InheritEnv {
		cmd.Env = append(os.Environ(), opts.Spec.Env...)
	} else {
		cmd.Env = append([]string{}, opts.Spec.Env...)
	}
	cmd.Stderr = opts.Stderr
	cmd.WaitDelay = stopGrace

	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}

	cmd.Cancel = stdin.Close

	if err := cmd.Start(); err != nil {
		stop()
		return nil, err
	}

	r := &Runner{signals: opts.Signals, stop: stop}
	r.client = &hangarClient{signals: opts.Signals, nonce: rand.Text(), stdoutDone: make(chan struct{})}
	r.stdout = &markedStdout{stdout: stdout, nonce: r.client.nonce}
	r.conn = acp.NewClientSideConnection(r.client, stdin, r.stdout)

	if err := r.handshake(ctx, opts.Dir); err != nil {
		stop()
		_ = r.shutdown(cmd)

		return nil, err
	}

	// Sent before wait starts, so Exit can never come first.
	r.signals <- signals.Signal{Started: &signals.Started{SessionID: r.SessionID}}

	go r.wait(cmd)

	return r, nil
}

func (r *Runner) handshake(ctx context.Context, dir string) error {
	// No client capabilities are advertised, so the agent never calls the fs or terminal methods.
	res, err := r.conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}

	if res.ProtocolVersion != acp.ProtocolVersionNumber {
		return fmt.Errorf("agent speaks ACP v%d, Hangar speaks v%d", res.ProtocolVersion, acp.ProtocolVersionNumber)
	}

	sess, err := r.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: dir, McpServers: []acp.McpServer{}})
	if err != nil {
		return fmt.Errorf("new session: %w", err)
	}
	r.SessionID = sess.SessionId

	return nil
}

// wait sends Exit as the last signal, once the agent has exited.
func (r *Runner) wait(cmd *exec.Cmd) {
	err := r.shutdown(cmd)
	r.signals <- signals.Signal{Exit: &signals.Exit{Error: err}}
}

// shutdown returns once the agent has exited and every signal it caused has been sent.
func (r *Runner) shutdown(cmd *exec.Cmd) error {
	// Stop closes stdin, so stdout ends when the agent exits or is killed after stopGrace.
	<-r.conn.Done()

	// stdout can also close while the agent keeps running.
	t := time.AfterFunc(stopGrace, r.stop)
	defer t.Stop()

	// If the SDK reads to the end, the marker is queued behind every agent message.
	// If it stopped early (queue overflow, oversized line), it has already lost messages.
	// The marker never comes, and the agent can no longer be reached.
	if r.stdout.ended.Load() {
		<-r.client.stdoutDone
	} else {
		r.stop()
	}
	r.client.drain()

	return cmd.Wait()
}

// markedStdout reads the agent's stdout, then one marker notification once stdout ends for any reason.
// The SDK handles notifications in order, so the client sees the marker only after every message the agent wrote.
type markedStdout struct {
	stdout io.Reader
	nonce  string
	// Set when stdout ends
	marker *bytes.Reader
	// The SDK has read past the marker
	ended atomic.Bool
}

func (m *markedStdout) Read(p []byte) (int, error) {
	if m.marker == nil {
		n, err := m.stdout.Read(p)
		if err == nil {
			return n, nil
		}
		// The leading newline stops a partial last line from swallowing the marker.
		m.marker = bytes.NewReader(fmt.Appendf(nil, "\n{\"jsonrpc\":\"2.0\",\"method\":%q,\"params\":{\"nonce\":%q}}\n", stdoutMarker, m.nonce))
		if n > 0 {
			return n, nil
		}
	}

	n, err := m.marker.Read(p)
	if err == io.EOF {
		m.ended.Store(true)
	}

	return n, err
}

// Prompt sends one user turn and blocks until the agent ends it.
func (r *Runner) Prompt(ctx context.Context, text string) (acp.StopReason, error) {
	res, err := r.conn.Prompt(ctx, acp.PromptRequest{
		SessionId: r.SessionID,
		Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
	})

	return res.StopReason, err
}

// Cancel asks the agent to end the current turn.
// ACP also requires every pending approval to be answered as cancelled.
func (r *Runner) Cancel(ctx context.Context) error {
	return r.conn.Cancel(ctx, acp.CancelNotification{SessionId: r.SessionID})
}

// Answer delivers a committed approval decision to the agent.
// It returns ErrNotPending if the approval was already answered or withdrawn.
func (r *Runner) Answer(approvalID string, outcome acp.RequestPermissionOutcome) error {
	return r.client.resolve(approvalID, outcome)
}

// Stop closes the agent's stdin and kills it after stopGrace.
// It does not wait: the Exit signal reports when the agent is gone.
func (r *Runner) Stop() { r.stop() }
