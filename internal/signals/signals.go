// Package signals defines the uncommitted announcements that components send to the orchestrator.
package signals

import "github.com/coder/acp-go-sdk"

// Signal carries exactly one non-nil field.
type Signal struct {
	Started   *Started
	Update    *acp.SessionNotification
	Approval  *Approval
	Withdrawn *ApprovalWithdrawn
	TurnEnded *TurnEnded
	Exit      *Exit
}

// ChatSignal is a Signal tagged with the chat it belongs to.
// Only the supervisor builds one.
type ChatSignal struct {
	ChatID string
	Signal
}

// Started reports that the agent finished its handshake. Exit never comes before it.
type Started struct {
	// SessionID is the agent's own ID for the conversation, needed to resume it later.
	SessionID acp.SessionId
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

// TurnEnded reports that a prompt turn is over. It comes after every update the turn produced.
// Error is set if the turn failed, for example because the agent exited.
type TurnEnded struct {
	StopReason acp.StopReason
	Error      error
}

// Exit is always an agent's last signal.
type Exit struct {
	Error error
}
