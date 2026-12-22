package messaging

import (
	"context"
	"errors"
	"testing"
	"time"
)

type unreadableOptOut struct{ MemoryOptOutStore }

func (*unreadableOptOut) OptedOutAt(context.Context, string) (time.Time, bool, error) {
	return time.Time{}, false, errors.New("offline")
}
func TestEdges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = WithSendKind(WithPersonTurn(ctx, "recipient", time.Now()), Reply)
	cleared := WithoutPersonTurn(ctx)
	if _, ok := PersonTurnFrom(cleared); ok {
		t.Fatal("turn retained")
	}
	if k, ok := SendKindFrom(cleared); !ok || k != Reply {
		t.Fatal("kind lost")
	}
	cancel()
	if cleared.Err() != context.Canceled {
		t.Fatal("cancellation lost")
	}
	g, _, _ := testGate(10)
	g.TurnWindow = 0
	if g.Validate() == nil {
		t.Fatal("invalid window")
	}
	g.Consent = nil
	if d := g.Decide(ctx, "recipient", ""); d.Send || d.Err == nil || d.Reason != "configuration" {
		t.Fatal(d)
	}
	g, _, _ = testGate(10)
	g.Hours = QuietHours{}
	if g.Validate() == nil {
		t.Fatal("invalid hours")
	}
	g, _, _ = testGate(10)
	g.OptOut = &unreadableOptOut{}
	if d := g.Decide(ctx, "recipient", ""); d.Send || d.Err == nil || d.Reason != "opt_out_read" {
		t.Fatal(d)
	}
	g, c, _ := testGate(10)
	g.Clock = nil
	_ = c.RecordConsent(ctx, "recipient", Consent{})
	g.Hours = QuietHours{Start: 0, End: 24, Resume: 0, Location: func(string) (*time.Location, bool) { return time.UTC, true }}
	if !g.Decide(ctx, "recipient", "").Send {
		t.Fatal("full day")
	}
	cause := errors.New("offline")
	blocked := &BlockedError{Reason: "test", Err: cause}
	if blocked.Error() != "messaging: send blocked: test" || !errors.Is(blocked, cause) {
		t.Fatal(blocked)
	}
	if (&HeldError{Reason: "test"}).Error() != "messaging: send held: test" {
		t.Fatal("held error")
	}
	for _, h := range []QuietHours{{Start: -1, End: 24}, {Start: 24, End: 24}, {Start: 0, End: 25}, {Start: 1, End: 2, Resume: 0}, {Start: 0, End: 2, Resume: 2}} {
		if h.Validate() == nil {
			t.Fatal(h)
		}
	}
}
