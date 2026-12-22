package messaging

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type SendKind int

const (
	Outreach SendKind = iota
	CaseUpdate
	Reply
	Ack
)

// OptOutAckWindow is the fixed maximum delay for an opt-out acknowledgement.
const OptOutAckWindow = 5 * time.Minute

type sendKindKey struct{}

func WithSendKind(ctx context.Context, kind SendKind) context.Context {
	return context.WithValue(ctx, sendKindKey{}, kind)
}

// SendKindFrom reports an explicit send tag. Untagged sends use Outreach rules.
func SendKindFrom(ctx context.Context) (SendKind, bool) {
	kind, ok := ctx.Value(sendKindKey{}).(SendKind)
	return kind, ok
}

type Consent struct {
	At     time.Time
	Source string
	Text   string
}
type ConsentStore interface {
	Consent(context.Context, string) (Consent, bool, error)
	RecordConsent(context.Context, string, Consent) error
}
type OptOutStore interface {
	// RecordOptOut records or replaces the opt-out time.
	RecordOptOut(ctx context.Context, person string, at time.Time) error
	// ClearOptOut removes the opt-out and its acknowledgement claim.
	ClearOptOut(ctx context.Context, person string) error
	OptedOutAt(context.Context, string) (time.Time, bool, error)
	// ClaimAck atomically checks and records the acknowledgement claim, returning
	// true only for the first claim against this person's opt-out at optAt.
	ClaimAck(ctx context.Context, person string, optAt time.Time) (bool, error)
}

// MemoryConsentStore and MemoryOptOutStore are process-local stores. Their zero
// values are ready for concurrent use.
type MemoryConsentStore struct {
	mu      sync.Mutex
	records map[string]Consent
}

func (s *MemoryConsentStore) Consent(_ context.Context, person string) (Consent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.records[person]
	return c, ok, nil
}
func (s *MemoryConsentStore) RecordConsent(_ context.Context, person string, c Consent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]Consent)
	}
	s.records[person] = c
	return nil
}

type MemoryOptOutStore struct {
	mu      sync.Mutex
	records map[string]time.Time
	acked   map[string]time.Time
}

func (s *MemoryOptOutStore) OptedOutAt(_ context.Context, person string) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.records[person]
	return at, ok, nil
}
func (s *MemoryOptOutStore) ClaimAck(_ context.Context, person string, optAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.acked[person]; ok && at.Equal(optAt) {
		return false, nil
	}
	if s.acked == nil {
		s.acked = make(map[string]time.Time)
	}
	s.acked[person] = optAt
	return true, nil
}
func (s *MemoryOptOutStore) RecordOptOut(_ context.Context, person string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]time.Time)
	}
	s.records[person] = at
	return nil
}
func (s *MemoryOptOutStore) ClearOptOut(_ context.Context, person string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, person)
	delete(s.acked, person)
	return nil
}

// QuietHours allows outreach in [Start, End) local hours and resumes held work at
// Resume. Supply all hours explicitly. Midnight (0) is a valid Start or Resume.
type QuietHours struct {
	Start, End, Resume int
	Location           func(string) (*time.Location, bool)
}

func (h QuietHours) Validate() error {
	if h.Start < 0 || h.Start > 23 || h.End <= h.Start || h.End > 24 || h.Resume < h.Start || h.Resume >= h.End {
		return fmt.Errorf("messaging: require 0 <= Start <= Resume < End <= 24")
	}
	return nil
}

type Gate struct {
	Consent    ConsentStore
	OptOut     OptOutStore
	Hours      QuietHours
	TurnWindow time.Duration
	IsAck      func(string) bool
	Clock      func() time.Time
}

// Decision.Held distinguishes a hold with an unknown time zone (zero HoldUntil)
// from a block. Err preserves store failures, which always fail closed.
type Decision struct {
	Send      bool
	Held      bool
	HoldUntil time.Time
	Reason    string
	Err       error
}

func (g *Gate) Validate() error {
	if g.Consent == nil || g.OptOut == nil {
		return fmt.Errorf("messaging: consent and opt-out stores are required")
	}
	if g.TurnWindow <= 0 {
		return fmt.Errorf("messaging: TurnWindow must be positive")
	}
	return g.Hours.Validate()
}

// Decide checks whether an outbound message may be sent.
// A permitted opt-out acknowledgement is claimed when decided; call Decide only
// immediately before sending.
// Calling without sending or a failed downstream send consumes the
// acknowledgement claim.
func (g *Gate) Decide(ctx context.Context, to, text string) Decision {
	if err := g.Validate(); err != nil {
		return Decision{Reason: "configuration", Err: err}
	}
	now := time.Now()
	if g.Clock != nil {
		now = g.Clock()
	}
	kind, _ := SendKindFrom(ctx)
	optAt, optedOut, err := g.OptOut.OptedOutAt(ctx, to)
	if err != nil {
		return Decision{Reason: "opt_out_read", Err: err}
	}
	turn, inTurn := PersonTurnFrom(ctx)
	age := now.Sub(turn.At)
	if kind == Reply && inTurn && turn.Sender == to && age >= 0 && age <= g.TurnWindow && (!optedOut || !turn.At.Before(optAt)) {
		return Decision{Send: true}
	}
	if kind == Ack && optedOut && g.IsAck != nil && g.IsAck(text) {
		since := now.Sub(optAt)
		if since >= 0 && since <= OptOutAckWindow {
			claimed, err := g.OptOut.ClaimAck(ctx, to, optAt)
			if err != nil {
				return Decision{Reason: "opt_out_ack_claim", Err: err}
			}
			if claimed {
				return Decision{Send: true}
			}
		}
	}
	if optedOut {
		return Decision{Reason: "opt_out"}
	}
	_, consented, err := g.Consent.Consent(ctx, to)
	if err != nil {
		return Decision{Reason: "consent_read", Err: err}
	}
	if !consented {
		return Decision{Reason: "no_consent"}
	}
	// Acknowledgements and unrecognised kinds get the outreach rules.
	if kind != CaseUpdate && kind != Reply {
		var loc *time.Location
		var known bool
		if g.Hours.Location != nil {
			loc, known = g.Hours.Location(to)
		}
		if !known || loc == nil {
			return Decision{Held: true, Reason: "unknown_time_zone"}
		}
		local := now.In(loc)
		if local.Hour() < g.Hours.Start || local.Hour() >= g.Hours.End {
			resume := time.Date(local.Year(), local.Month(), local.Day(), g.Hours.Resume, 0, 0, 0, loc)
			if !resume.After(local) {
				resume = resume.AddDate(0, 0, 1)
			}
			return Decision{Held: true, HoldUntil: resume, Reason: "quiet_hours"}
		}
	}
	return Decision{Send: true}
}

type BlockedError struct {
	Reason string
	Err    error
}

func (e *BlockedError) Error() string { return "messaging: send blocked: " + e.Reason }
func (e *BlockedError) Unwrap() error { return e.Err }

type HeldError struct {
	Until  time.Time
	Reason string
}

func (e *HeldError) Error() string { return "messaging: send held: " + e.Reason }
