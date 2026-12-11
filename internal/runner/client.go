package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/signals"
)

// ErrNotPending means the approval was already answered or withdrawn.
var ErrNotPending = errors.New("runner: approval not pending")

// hangarClient is the acp.Client implementation for one agent process.
// It forwards agent callbacks to the supervisor as signals.
type hangarClient struct {
	signals chan<- signals.Signal
	// nonce is the secret in the stdout marker, so an agent can't forge it.
	nonce string
	// stdoutDone closes when the marker is handled. Every message the agent wrote has been delivered.
	stdoutDone chan struct{}

	mu      sync.Mutex
	pending map[string]chan acp.RequestPermissionOutcome
	closed  bool
	active  sync.WaitGroup
}

var (
	_ acp.Client                 = (*hangarClient)(nil)
	_ acp.ExtensionMethodHandler = (*hangarClient)(nil)
)

// stdoutMarker is the method of the notification the runner appends once the agent's stdout ends.
const stdoutMarker = "_hangar/stdout_end"

// HandleExtensionMethod accepts only the runner's stdout marker.
func (c *hangarClient) HandleExtensionMethod(_ context.Context, method string, params json.RawMessage) (any, error) {
	var p struct {
		Nonce string `json:"nonce"`
	}
	if method != stdoutMarker || json.Unmarshal(params, &p) != nil || p.Nonce != c.nonce {
		return nil, acp.NewMethodNotFound(method)
	}
	close(c.stdoutDone)

	return nil, nil
}

func (c *hangarClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	if !c.enter() {
		// Only after the SDK stopped reading early. See Runner.shutdown.
		return nil
	}
	defer c.active.Done()

	c.send(signals.Signal{Update: &n})

	return nil
}

// RequestPermission blocks the agent until resolve is called with the same ID or ctx is done.
// If ctx ends first, the approval is withdrawn and the agent receives a cancelled outcome.
func (c *hangarClient) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	cancelled := acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Cancelled: &acp.RequestPermissionOutcomeCancelled{},
		},
	}

	if !c.enter() {
		return cancelled, nil
	}
	defer c.active.Done()

	id := rand.Text()
	answer := make(chan acp.RequestPermissionOutcome, 1)

	c.mu.Lock()
	if c.pending == nil {
		c.pending = make(map[string]chan acp.RequestPermissionOutcome)
	}
	c.pending[id] = answer
	c.mu.Unlock()

	c.send(signals.Signal{Approval: &signals.Approval{ID: id, ToolCall: req.ToolCall, Options: req.Options}})

	select {
	case outcome := <-answer:
		return acp.RequestPermissionResponse{Outcome: outcome}, nil
	case <-ctx.Done():
	}

	if _, ok := c.claim(id); !ok {
		// resolve claimed it first and is delivering a committed answer.
		return acp.RequestPermissionResponse{Outcome: <-answer}, nil
	}

	c.send(signals.Signal{Withdrawn: &signals.ApprovalWithdrawn{ID: id}})

	return cancelled, nil
}

// resolve answers a pending permission request.
// The decision must be committed before calling resolve.
func (c *hangarClient) resolve(id string, outcome acp.RequestPermissionOutcome) error {
	answer, ok := c.claim(id)
	if !ok {
		return ErrNotPending
	}
	answer <- outcome

	return nil
}

// claim removes the id from pending.
// Exactly one caller claims each ID, and that caller decides the request's outcome.
func (c *hangarClient) claim(id string) (chan acp.RequestPermissionOutcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	answer, ok := c.pending[id]
	delete(c.pending, id)

	return answer, ok
}

// enter registers a callback that may send. It returns false once drain has started.
func (c *hangarClient) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return false
	}
	c.active.Add(1)

	return true
}

// drain stops new callbacks and waits for the running ones to return.
func (c *hangarClient) drain() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()

	c.active.Wait()
}

// send blocks rather than drops: the supervisor reads until Exit, and a lost signal leaves a chat stuck forever.
func (c *hangarClient) send(s signals.Signal) { c.signals <- s }

// Hangar does not advertise these capabilities, so agents should never call them.

func (c *hangarClient) CreateElicitation(_ context.Context, _ acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, acp.NewMethodNotFound(acp.ClientMethodElicitationCreate)
}
func (c *hangarClient) CompleteElicitation(_ context.Context, _ acp.CompleteElicitationNotification) error {
	return nil
}
func (c *hangarClient) ReadTextFile(_ context.Context, _ acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsReadTextFile)
}
func (c *hangarClient) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound(acp.ClientMethodFsWriteTextFile)
}
func (c *hangarClient) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalCreate)
}
func (c *hangarClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalKill)
}
func (c *hangarClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalOutput)
}
func (c *hangarClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalRelease)
}
func (c *hangarClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound(acp.ClientMethodTerminalWaitForExit)
}
