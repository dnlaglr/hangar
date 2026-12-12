// Package supervisor runs one agent per chat through the runner package.
//
// Each agent's signals are passed on to the Orchestrator in order, tagged with their chat.
package supervisor

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/runner"
	"github.com/dnlaglr/hangar/internal/signals"
)

var (
	ErrRunning     = errors.New("supervisor: chat already has an agent")
	ErrNotRunning  = errors.New("supervisor: chat has no running agent")
	ErrTurnRunning = errors.New("supervisor: chat is already in a turn")

	// ErrNotPending means the approval was already answered or withdrawn.
	// It is the runner's error, re-exported so the Orchestrator never has to import runner.
	ErrNotPending = runner.ErrNotPending
)

// LaunchSpec is an alias, not a new type, so the Orchestrator can build one without importing runner.
type LaunchSpec = runner.LaunchSpec

// StartOptions says how to launch a chat's agent. The Supervisor provides the signal channel itself.
type StartOptions struct {
	Spec   LaunchSpec
	Dir    string
	Stderr io.Writer
}

// Supervisor owns the set of running agents, one per chat.
// Its methods are safe to call concurrently.
// Start, Stop, and StopAll wait on signals being read, so never call them from the goroutine that reads out.
type Supervisor struct {
	out chan<- signals.ChatSignal

	mu sync.Mutex
	// Keyed by ChatID, from Start until the agent's Exit has been passed on.
	agents map[string]*agent
}

type agent struct {
	// From the runner and the turn goroutine. Only forward reads it.
	signals     chan signals.Signal
	gone        chan struct{}
	cancelStart context.CancelFunc

	// Guarded by Supervisor.mu.
	runner  *runner.Runner
	turn    bool
	closing bool
}

// New returns a Supervisor that sends every agent's signals to out.
// The caller must keep reading out for as long as any agent runs.
func New(out chan<- signals.ChatSignal) *Supervisor {
	return &Supervisor{out: out, agents: make(map[string]*agent)}
}

// Start launches an agent for the chat and waits for its handshake.
// It fails with ErrRunning until the chat's previous agent's Exit has been passed on.
func (s *Supervisor) Start(ctx context.Context, chatID string, opts StartOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	a := &agent{signals: make(chan signals.Signal), gone: make(chan struct{}), cancelStart: cancel}

	s.mu.Lock()
	if _, ok := s.agents[chatID]; ok {
		s.mu.Unlock()
		return ErrRunning
	}
	// Reserved before the handshake, so a second Start is refused and StopAll can abort this one.
	s.agents[chatID] = a
	s.mu.Unlock()

	// The runner sends during the handshake, so forward must already be running.
	go s.forward(chatID, a)

	r, err := runner.Start(ctx, runner.StartOptions{Spec: opts.Spec, Dir: opts.Dir, Stderr: opts.Stderr, Signals: a.signals})

	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		delete(s.agents, chatID)
		// This is safe because a failed runner.Start doesn't keep sending and no turn can start without a runner.
		close(a.signals)
		return err
	}
	a.runner = r
	// Stop was called too late for cancelStart to abort the handshake.
	if a.closing {
		r.Stop()
	}

	return nil
}

// Prompt starts a turn and returns once it has started.
// The turn's result arrives later as a TurnEnded signal, after every update the turn produced.
// To end a turn early, call Cancel.
func (s *Supervisor) Prompt(chatID, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.agents[chatID]
	switch {
	case !ok || a.runner == nil || a.closing:
		return ErrNotRunning
	case a.turn:
		return ErrTurnRunning
	}
	a.turn = true

	r := a.runner
	go func() {
		reason, err := r.Prompt(context.Background(), text)
		// Through a.signals, not s.out: it must stay behind the turn's updates, and forward holds Exit for it.
		a.signals <- signals.Signal{TurnEnded: &signals.TurnEnded{StopReason: reason, Error: err}}
	}()

	return nil
}

// Cancel asks the agent to end its current turn.
// ACP also requires every pending approval to be answered as cancelled.
func (s *Supervisor) Cancel(ctx context.Context, chatID string) error {
	r, err := s.running(chatID)
	if err != nil {
		return err
	}

	return r.Cancel(ctx)
}

func (s *Supervisor) Answer(chatID, approvalID string, outcome acp.RequestPermissionOutcome) error {
	r, err := s.running(chatID)
	if err != nil {
		return err
	}

	return r.Answer(approvalID, outcome)
}

// Stop returns once the chat's agent has exited and its last signal has been passed on.
// It returns nil at once if the chat has no agent.
func (s *Supervisor) Stop(ctx context.Context, chatID string) error {
	s.mu.Lock()
	a, ok := s.agents[chatID]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	a.stop()
	s.mu.Unlock()

	return wait(ctx, a)
}

func (s *Supervisor) StopAll(ctx context.Context) error {
	s.mu.Lock()
	all := make([]*agent, 0, len(s.agents))
	for _, a := range s.agents {
		a.stop()
		all = append(all, a)
	}
	s.mu.Unlock()

	for _, a := range all {
		if err := wait(ctx, a); err != nil {
			return err
		}
	}

	return nil
}

// forward holds Exit back until the running turn has reported, so Exit is always the chat's last signal.
// It updates state before passing a signal on, so the Orchestrator can prompt or start again as soon as it gets one.
func (s *Supervisor) forward(chatID string, a *agent) {
	defer close(a.gone)

	var exit *signals.Exit
	for sig := range a.signals {
		s.mu.Lock()
		if sig.TurnEnded != nil {
			a.turn = false
		}
		if sig.Exit != nil {
			exit, a.closing = sig.Exit, true
		}

		last := exit != nil && !a.turn
		if last {
			delete(s.agents, chatID)
		}
		s.mu.Unlock()

		if sig.Exit == nil {
			s.out <- signals.ChatSignal{ChatID: chatID, Signal: sig}
		}
		if last {
			s.out <- signals.ChatSignal{ChatID: chatID, Signal: signals.Signal{Exit: exit}}
			return
		}
	}
}

func (s *Supervisor) running(chatID string) (*runner.Runner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if a, ok := s.agents[chatID]; ok && a.runner != nil {
		return a.runner, nil
	}

	return nil, ErrNotRunning
}

func (a *agent) stop() {
	a.closing = true
	if a.runner != nil {
		a.runner.Stop()
	} else {
		a.cancelStart()
	}
}

func wait(ctx context.Context, a *agent) error {
	select {
	case <-a.gone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
