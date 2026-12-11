// Package trigger defines a wake ticket for the host's serialized prompt loop.
// The authoritative queue and delivery receipts live in the agent mailbox.
package trigger

type Event struct {
	ID        string
	SessionID string
	WorkDir   string
	Prompt    string
}
