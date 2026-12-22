package messaging

import (
	"context"
	"strings"
)

// MessageDraft identifies one immutable outbound message. The host assigns a
// fresh ID even for identical text, including after edits or inbox changes.
// Recipient must be the canonical key used for opt-out and delivery.
type MessageDraft struct {
	ID, Recipient, Text string
}

// CheckMessageConsent checks an explicit decision against the host's current,
// unexpired, unclaimed draft. Pass nil once refused, invalidated or claimed.
// The reviewed snapshot must come from the trusted approval flow. Silence,
// general consent and inbound replies are not explicit approval.
//
// At opt-out the host must invalidate all pending drafts for that recipient
// and pass nil for them. Clearing the opt-out must never revive prior approvals.
// Require a new draft ID and fresh explicit approval even for identical text.
//
// The host must serialize this check with invalidation and atomically claim
// the pending ID before delivery. This read-only check cannot prevent replay
// of an unchanged snapshot and does not replace the normal send gate.
func CheckMessageConsent(ctx context.Context, optOut OptOutStore, pending *MessageDraft, reviewed MessageDraft, approved bool) (bool, error) {
	if !approved || pending == nil || *pending != reviewed || optOut == nil {
		return false, nil
	}
	if strings.TrimSpace(reviewed.ID) == "" || strings.TrimSpace(reviewed.Text) == "" {
		return false, nil
	}
	if reviewed.Recipient == "" || strings.TrimSpace(reviewed.Recipient) != reviewed.Recipient {
		return false, nil
	}
	_, stopped, err := optOut.OptedOutAt(ctx, reviewed.Recipient)
	return err == nil && !stopped, err
}
