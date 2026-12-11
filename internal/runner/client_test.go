package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/dnlaglr/hangar/internal/signals"
)

// An answer racing the agent's withdrawal must give exactly one outcome, and
// the supervisor must learn which. A real agent cannot hit this race on
// demand, so the client is driven directly.
func TestApprovalRaceHasExactlyOneOutcome(t *testing.T) {
	for range 1000 {
		sig := make(chan signals.Signal, 2) // Approval, then possibly Withdrawn
		c := &hangarClient{signals: sig}

		ctx, withdraw := context.WithCancel(context.Background())
		resp := make(chan acp.RequestPermissionResponse, 1)
		go func() {
			r, _ := c.RequestPermission(ctx, acp.RequestPermissionRequest{})
			resp <- r
		}()
		id := (<-sig).Approval.ID

		go withdraw()
		err := c.resolve(id, allow)
		got := (<-resp).Outcome
		reported := len(sig) == 1 // Withdrawn is sent before RequestPermission returns

		switch {
		case err == nil && (got.Selected == nil || reported):
			t.Fatalf("answer delivered, but agent got %+v and withdrawal reported: %v", got, reported)
		case errors.Is(err, ErrNotPending) && (got.Cancelled == nil || !reported):
			t.Fatalf("withdrawal won, but agent got %+v and withdrawal reported: %v", got, reported)
		case err != nil && !errors.Is(err, ErrNotPending):
			t.Fatalf("resolve: %v", err)
		}
		withdraw()
	}
}
