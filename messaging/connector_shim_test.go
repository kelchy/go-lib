package messaging

import (
	"context"
	"sync"
)

type GatedSender struct {
	Gate *Gate
	Next testMessageConnector
}

func (*GatedSender) Name() string { return "gated" }
func (s *GatedSender) Send(ctx context.Context, msg testOutboundMessage) error {
	if s.Gate == nil || s.Next == nil {
		return &BlockedError{Reason: "configuration"}
	}
	d := s.Gate.Decide(ctx, msg.To, msg.Text)
	if d.Held {
		return &HeldError{Until: d.HoldUntil, Reason: d.Reason}
	}
	if !d.Send {
		return &BlockedError{Reason: d.Reason, Err: d.Err}
	}
	return s.Next.Send(ctx, msg)
}

type testOutboundMessage struct{ To, Text string }
type testMessageConnector interface {
	Send(context.Context, testOutboundMessage) error
}
type testFakeMessageConnector struct {
	mu   sync.Mutex
	sent []testOutboundMessage
}

func (f *testFakeMessageConnector) Send(_ context.Context, m testOutboundMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return nil
}
func (f *testFakeMessageConnector) Sent() []testOutboundMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]testOutboundMessage(nil), f.sent...)
}
