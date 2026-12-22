package messaging

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testGate(hour int) (*Gate, *MemoryConsentStore, *MemoryOptOutStore) {
	c, o := &MemoryConsentStore{}, &MemoryOptOutStore{}
	return &Gate{Consent: c, OptOut: o, Hours: QuietHours{Start: 8, End: 21, Resume: 9, Location: func(string) (*time.Location, bool) { return time.UTC, true }}, TurnWindow: 5 * time.Minute, Clock: func() time.Time { return time.Date(2026, 1, 5, hour, 0, 0, 0, time.UTC) }, IsAck: func(s string) bool { return s == "Acknowledged." }}, c, o
}
func TestGateBlocksFirstTextWithoutConsent(t *testing.T) {
	g, _, _ := testGate(10)
	next := &testFakeMessageConnector{}
	sender := &GatedSender{Gate: g, Next: next}
	var blocked *BlockedError
	if err := sender.Send(context.Background(), testOutboundMessage{To: "person", Text: "hello"}); !errors.As(err, &blocked) {
		t.Fatal(err)
	}
	if len(next.Sent()) != 0 {
		t.Fatal("sent without consent")
	}
}
func TestGateDefaultKindIsOutreach(t *testing.T) {
	g, c, _ := testGate(22)
	ctx := context.Background()
	if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
		t.Fatal(err)
	}
	next := &testFakeMessageConnector{}
	sender := &GatedSender{Gate: g, Next: next}
	var held *HeldError
	if err := sender.Send(ctx, testOutboundMessage{To: "person", Text: "hello"}); !errors.As(err, &held) {
		t.Fatal(err)
	}
	if len(next.Sent()) != 0 {
		t.Fatal("held send escaped")
	}
}
func TestGateQuietHours(t *testing.T) {
	for _, tc := range []struct {
		name                string
		hour                int
		kind                SendKind
		turn, unknown, want bool
	}{
		{"late", 22, Outreach, false, false, false}, {"day", 10, Outreach, false, false, true}, {"unknown", 10, Outreach, false, true, false},
		{"reply", 23, Reply, true, false, true}, {"case", 23, CaseUpdate, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, c, _ := testGate(tc.hour)
			ctx := context.Background()
			if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
				t.Fatal(err)
			}
			if tc.unknown {
				g.Hours.Location = nil
			}
			ctx = WithSendKind(ctx, tc.kind)
			if tc.turn {
				ctx = WithPersonTurn(ctx, "person", g.Clock())
			}
			d := g.Decide(ctx, "person", "hello")
			if d.Send != tc.want {
				t.Fatal(d)
			}
			if tc.name == "late" && !d.HoldUntil.Equal(time.Date(2026, 1, 6, 9, 0, 0, 0, time.UTC)) {
				t.Fatal(d)
			}
			if tc.unknown && (!d.Held || !d.HoldUntil.IsZero()) {
				t.Fatal(d)
			}
		})
	}
}
func TestGateOptOut(t *testing.T) {
	g, c, o := testGate(23)
	ctx := context.Background()
	if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
		t.Fatal(err)
	}
	if err := o.RecordOptOut(ctx, "person", g.Clock().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		kind SendKind
		text string
		age  time.Duration
		turn bool
		want bool
	}{
		{"outreach", Outreach, "hello", 0, false, false}, {"case", CaseUpdate, "hello", 0, false, false},
		{"outreach ack text", Outreach, "Acknowledged.", 0, false, false}, {"case ack text", CaseUpdate, "Acknowledged.", 0, false, false},
		{"unrecognised ack", Ack, "hello", 0, false, false}, {"new reply", Reply, "hello", 0, true, true}, {"old turn", Reply, "hello", 2 * time.Minute, true, false}, {"stale turn", Reply, "hello", 6 * time.Minute, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := WithSendKind(ctx, tc.kind)
			if tc.turn {
				call = WithPersonTurn(call, "person", g.Clock().Add(-tc.age))
			}
			if got := g.Decide(call, "person", tc.text); got.Send != tc.want {
				t.Fatal(got)
			}
		})
	}
	if claimed, err := o.ClaimAck(ctx, "person", g.Clock().Add(-time.Minute)); err != nil || !claimed {
		t.Fatalf("non-exempt messages claimed the acknowledgement: claimed=%v err=%v", claimed, err)
	}
	if err := o.ClearOptOut(ctx, "person"); err != nil {
		t.Fatal(err)
	}
	if got := g.Decide(WithSendKind(WithPersonTurn(ctx, "stranger", g.Clock()), Reply), "other", "hello"); got.Send {
		t.Fatal("wrong person's turn exempted")
	}
}

func TestGateOptOutAck(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"first in window", time.Minute, true},
		{"late", 6 * time.Minute, false},
		{"at opt-out", 0, true},
		{"at window end", OptOutAckWindow, true},
		{"future opt-out", -time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, c, o := testGate(23)
			ctx := WithSendKind(context.Background(), Ack)
			if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
				t.Fatal(err)
			}
			optAt := g.Clock().Add(-tc.age)
			if err := o.RecordOptOut(ctx, "person", optAt); err != nil {
				t.Fatal(err)
			}
			d := g.Decide(ctx, "person", "Acknowledged.")
			if d.Send != tc.want || d.Err != nil || (!tc.want && d.Reason != "opt_out") {
				t.Fatal(d)
			}
			if !tc.want {
				if claimed, err := o.ClaimAck(ctx, "person", optAt); err != nil || !claimed {
					t.Fatalf("out-of-window acknowledgement claimed: claimed=%v err=%v", claimed, err)
				}
			}
		})
	}
	t.Run("without consent", func(t *testing.T) {
		g, _, o := testGate(23)
		ctx := WithSendKind(context.Background(), Ack)
		if err := o.RecordOptOut(ctx, "person", g.Clock().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		next := &testFakeMessageConnector{}
		sender := &GatedSender{Gate: g, Next: next}
		if err := sender.Send(ctx, testOutboundMessage{To: "person", Text: "Acknowledged."}); err != nil {
			t.Fatal(err)
		}
		if len(next.Sent()) != 1 {
			t.Fatal(next.Sent())
		}
	})
	t.Run("second", func(t *testing.T) {
		g, c, o := testGate(23)
		ctx := WithSendKind(context.Background(), Ack)
		if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
			t.Fatal(err)
		}
		if err := o.RecordOptOut(ctx, "person", g.Clock().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		next := &testFakeMessageConnector{}
		sender := &GatedSender{Gate: g, Next: next}
		msg := testOutboundMessage{To: "person", Text: "Acknowledged."}
		if err := sender.Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
		var blocked *BlockedError
		if err := sender.Send(ctx, msg); !errors.As(err, &blocked) || blocked.Reason != "opt_out" {
			t.Fatal(err)
		}
		if len(next.Sent()) != 1 {
			t.Fatal(next.Sent())
		}
	})
	t.Run("new opt-out", func(t *testing.T) {
		g, c, o := testGate(23)
		ctx := WithSendKind(context.Background(), Ack)
		if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
			t.Fatal(err)
		}
		if err := o.RecordOptOut(ctx, "person", g.Clock().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if d := g.Decide(ctx, "person", "Acknowledged."); !d.Send {
			t.Fatal(d)
		}
		if err := o.RecordOptOut(ctx, "person", g.Clock()); err != nil {
			t.Fatal(err)
		}
		if d := g.Decide(ctx, "person", "Acknowledged."); !d.Send {
			t.Fatal(d)
		}
	})
	t.Run("cleared opt-out", func(t *testing.T) {
		g, c, o := testGate(23)
		ctx := WithSendKind(context.Background(), Ack)
		if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
			t.Fatal(err)
		}
		optAt := g.Clock().Add(-time.Minute)
		if err := o.RecordOptOut(ctx, "person", optAt); err != nil {
			t.Fatal(err)
		}
		if d := g.Decide(ctx, "person", "Acknowledged."); !d.Send {
			t.Fatal(d)
		}
		if err := o.ClearOptOut(ctx, "person"); err != nil {
			t.Fatal(err)
		}
		if err := o.RecordOptOut(ctx, "person", optAt); err != nil {
			t.Fatal(err)
		}
		if d := g.Decide(ctx, "person", "Acknowledged."); !d.Send {
			t.Fatal(d)
		}
	})
}

func TestGateConcurrentOptOutAck(t *testing.T) {
	g, c, o := testGate(23)
	ctx := WithSendKind(context.Background(), Ack)
	if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
		t.Fatal(err)
	}
	if err := o.RecordOptOut(ctx, "person", g.Clock().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	next := &testFakeMessageConnector{}
	sender := &GatedSender{Gate: g, Next: next}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			results <- sender.Send(ctx, testOutboundMessage{To: "person", Text: "Acknowledged."})
		}()
	}
	close(start)
	blockedCount := 0
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			var blocked *BlockedError
			if !errors.As(err, &blocked) || blocked.Reason != "opt_out" {
				t.Fatal(err)
			}
			blockedCount++
		}
	}
	if blockedCount != 1 || len(next.Sent()) != 1 {
		t.Fatalf("blocked=%d sent=%d", blockedCount, len(next.Sent()))
	}
}

func TestGateAckWithoutOptOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hour      int
		consented bool
		want      bool
		reason    string
	}{
		{"no consent", 10, false, false, "no_consent"},
		{"quiet hours", 23, true, false, "quiet_hours"},
		{"day", 10, true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, c, _ := testGate(tc.hour)
			ctx := WithSendKind(context.Background(), Ack)
			if tc.consented {
				if err := c.RecordConsent(ctx, "person", Consent{}); err != nil {
					t.Fatal(err)
				}
			}
			if d := g.Decide(ctx, "person", "Acknowledged."); d.Send != tc.want || d.Reason != tc.reason || d.Err != nil {
				t.Fatal(d)
			}
		})
	}
}

type brokenConsent struct{ MemoryConsentStore }

func (*brokenConsent) Consent(context.Context, string) (Consent, bool, error) {
	return Consent{}, false, errors.New("unavailable")
}

type brokenOptOut struct{ MemoryOptOutStore }

func (*brokenOptOut) ClaimAck(context.Context, string, time.Time) (bool, error) {
	return false, errors.New("unavailable")
}

func TestGateStoreFailure(t *testing.T) {
	g, _, _ := testGate(10)
	g.Consent = &brokenConsent{}
	d := g.Decide(context.Background(), "person", "hello")
	if d.Send || d.Err == nil {
		t.Fatal(d)
	}
	o := &brokenOptOut{}
	if err := o.RecordOptOut(context.Background(), "person", g.Clock().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	g.OptOut = o
	d = g.Decide(WithSendKind(context.Background(), Ack), "person", "Acknowledged.")
	if d.Send || d.Err == nil || d.Reason != "opt_out_ack_claim" {
		t.Fatal(d)
	}
}

func TestMemoryOptOutRecordAndClear(t *testing.T) {
	ctx := context.Background()
	o := &MemoryOptOutStore{}
	at := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	if err := o.RecordOptOut(ctx, "person", at); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := o.OptedOutAt(ctx, "person"); err != nil || !ok || !got.Equal(at) {
		t.Fatalf("opt-out: at=%v ok=%v err=%v", got, ok, err)
	}
	if claimed, err := o.ClaimAck(ctx, "person", at); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	if err := o.ClearOptOut(ctx, "person"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := o.OptedOutAt(ctx, "person"); err != nil || ok {
		t.Fatalf("cleared opt-out: ok=%v err=%v", ok, err)
	}
	if err := o.RecordOptOut(ctx, "person", at); err != nil {
		t.Fatal(err)
	}
	if claimed, err := o.ClaimAck(ctx, "person", at); err != nil || !claimed {
		t.Fatalf("claim after clearing: claimed=%v err=%v", claimed, err)
	}
}
