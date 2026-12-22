package messaging_test

import (
	"context"
	"errors"
	"testing"
	"time"

	messaging "github.com/kelchy/go-lib/messaging"
)

func TestCheckMessageConsent(t *testing.T) {
	ctx := context.Background()
	store := &messaging.MemoryOptOutStore{}
	draft := messaging.MessageDraft{ID: "one", Recipient: "recipient-a", Text: "Hello"}
	check := func(pending *messaging.MessageDraft, approved bool, want bool) {
		t.Helper()
		got, err := messaging.CheckMessageConsent(ctx, store, pending, draft, approved)
		if err != nil || got != want {
			t.Fatalf("pending=%+v approved=%v: got %v, %v, want %v", pending, approved, got, err, want)
		}
	}
	pending := draft
	check(&pending, false, false)
	check(nil, true, false) // delayed approval after host recorded refusal
	check(&pending, true, true)
	check(nil, true, false) // host consumed or expired the draft
	next := draft
	next.ID = "two"
	check(&next, true, false)
	edited := draft
	edited.Text += " "
	check(&edited, true, false)
	redirected := draft
	redirected.Recipient = "recipient-b"
	check(&redirected, true, false)

	if err := store.RecordOptOut(ctx, "recipient-b", time.Now()); err != nil {
		t.Fatal(err)
	}
	check(&draft, true, true)
	if err := store.RecordOptOut(ctx, "recipient-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	check(&draft, true, false)
	padded := draft
	padded.Recipient += " "
	if ok, err := messaging.CheckMessageConsent(ctx, store, &padded, padded, true); ok || err != nil {
		t.Fatalf("padded opt-out key: got %v, %v", ok, err)
	}

	// The host invalidates recipient-a's pending draft when recording her opt-out.
	var current *messaging.MessageDraft
	if err := store.ClearOptOut(ctx, draft.Recipient); err != nil {
		t.Fatal(err)
	}
	check(current, true, false)
	current = &next
	check(current, true, false) // old approval, identical text
	if ok, err := messaging.CheckMessageConsent(ctx, store, current, next, true); !ok || err != nil {
		t.Fatalf("fresh approval after opt-in: got %v, %v", ok, err)
	}
}

type failedOptOutRead struct {
	messaging.OptOutStore
	err error
}

func (s failedOptOutRead) OptedOutAt(context.Context, string) (time.Time, bool, error) {
	return time.Time{}, false, s.err
}

func TestMessageConsentFailsClosed(t *testing.T) {
	ctx := context.Background()
	for _, d := range []messaging.MessageDraft{
		{},
		{Recipient: "recipient-a", Text: "Hello"},
		{ID: "one", Text: "Hello"},
		{ID: "one", Recipient: " ", Text: "Hello"},
		{ID: "one", Recipient: "recipient-a", Text: "\t"},
	} {
		if ok, err := messaging.CheckMessageConsent(ctx, &messaging.MemoryOptOutStore{}, &d, d, true); ok || err != nil {
			t.Fatalf("incomplete draft %+v: got %v, %v", d, ok, err)
		}
	}
	d := messaging.MessageDraft{ID: "one", Recipient: "recipient-a", Text: "Hello"}
	if ok, err := messaging.CheckMessageConsent(ctx, nil, &d, d, true); ok || err != nil {
		t.Fatalf("missing store: got %v, %v", ok, err)
	}
	failure := errors.New("opt-out unavailable")
	if ok, err := messaging.CheckMessageConsent(ctx, failedOptOutRead{err: failure}, &d, d, true); ok || !errors.Is(err, failure) {
		t.Fatalf("failed lookup: got %v, %v", ok, err)
	}
}
