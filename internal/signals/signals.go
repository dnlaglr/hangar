// Package signals defines the uncommitted announcements that components send to the orchestrator.
//
// signals does not handle the process of committing a Signal to an event.
// This is instead handled by the orchestrator.
package signals

import "github.com/coder/acp-go-sdk"

// Signal carries exactly one non-nil field.
type Signal struct {
	Update    *acp.SessionNotification
	Approval  *Approval
	Withdrawn *ApprovalWithdrawn
	Exit      *Exit
}

type Approval struct {
	ID       string
	ToolCall acp.ToolCallUpdate
	Options  []acp.PermissionOption
}

// ApprovalWithdrawn reports that the agent stopped waiting on an approval before Hangar's answer reached it.
type ApprovalWithdrawn struct {
	ID string
}

// Exit is always the last signal from a runner.
type Exit struct {
	Error error
}
