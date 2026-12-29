package text

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
)

// Bridge pumps messages between channel and session until ctx is
// done, the channel ends, or the session closes. Inbound messages
// become user turns; agent replies are written back to the channel
// carrying a copy of the inbound message's Metadata, so the channel
// can address each reply to its sender.
// Bridge consumes Events itself — projects that need tool-call or
// usage events use OnEvent.
func Bridge(ctx context.Context, channel Channel, session Session, opts ...BridgeOption) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if channel == nil || session == nil {
		return errors.New("text bridge requires channel and session")
	}
	cfg := bridgeConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	state := &bridgeState{done: make(chan struct{})}
	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		err := pumpIn(ctx, channel, session, state)
		errs <- err
		if !errors.Is(err, io.EOF) {
			cancel()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- pumpOut(ctx, channel, session, cfg.onEvent, state)
		cancel()
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			return err
		}
	}
	return nil
}

type bridgeConfig struct {
	onEvent func(Event)
}

// BridgeOption configures Bridge.
type BridgeOption func(*bridgeConfig)

// OnEvent observes every session event Bridge consumes without
// taking over the pump.
func OnEvent(fn func(Event)) BridgeOption {
	return func(c *bridgeConfig) { c.onEvent = fn }
}

// bridgeState tracks in-flight turns so a channel that ends (EOF)
// still receives replies to messages already accepted. metadata is
// a FIFO of inbound message metadata, one entry per pending turn:
// turns are answered in order, so the front entry belongs to the
// turn currently producing replies. Attaching it to each reply lets
// a channel address the reply back to its sender.
type bridgeState struct {
	mu        sync.Mutex
	pending   int
	metadata  []map[string]string
	inputDone bool
	done      chan struct{}
	once      sync.Once
}

// replyMetadata returns a copy of the metadata for the turn
// currently producing replies, or nil when that turn's inbound
// message carried none (or no turn is in flight).
func (s *bridgeState) replyMetadata() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.metadata) == 0 || len(s.metadata[0]) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.metadata[0]))
	for k, v := range s.metadata[0] {
		out[k] = v
	}
	return out
}

// finishTurn records one turn ending, dropping its metadata.
func (s *bridgeState) finishTurn() {
	s.mu.Lock()
	s.pending--
	if len(s.metadata) > 0 {
		s.metadata = s.metadata[1:]
	}
	s.mu.Unlock()
	s.check()
}

func (s *bridgeState) check() {
	s.mu.Lock()
	ready := s.inputDone && s.pending == 0
	s.mu.Unlock()
	if ready {
		s.once.Do(func() { close(s.done) })
	}
}

func pumpIn(ctx context.Context, channel Channel, session Session, state *bridgeState) error {
	for {
		msg, err := channel.ReadMessage(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				state.mu.Lock()
				state.inputDone = true
				state.mu.Unlock()
				state.check()
			}
			return err
		}
		if strings.TrimSpace(msg.Text) == "" {
			continue // blank messages start no turn; counting one would hang EOF drain
		}
		state.mu.Lock()
		state.pending++
		state.metadata = append(state.metadata, msg.Metadata)
		state.mu.Unlock()
		if err := session.SendText(ctx, msg.Text); err != nil {
			state.mu.Lock()
			state.pending--
			state.metadata = state.metadata[:len(state.metadata)-1]
			state.mu.Unlock()
			return err
		}
	}
}

func pumpOut(ctx context.Context, channel Channel, session Session, onEvent func(Event), state *bridgeState) error {
	events := session.Events()
	for {
		var event Event
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state.done:
			return nil
		case received, ok := <-events:
			if !ok {
				return nil
			}
			event = received
		}
		if onEvent != nil {
			onEvent(event)
		}
		switch event.Type {
		case EventAgentMessage:
			reply := Message{Text: event.Text, Metadata: state.replyMetadata()}
			if err := writeReply(ctx, channel, event, reply); err != nil {
				return err
			}
		case EventTurnComplete:
			state.finishTurn()
		case EventError:
			state.finishTurn()
			if event.Err != nil {
				return event.Err
			}
		case EventClosed:
			return nil
		}
	}
}

// writeReply writes one reply in the context of the session that
// produced it, so an observed channel's send joins the turn's
// trace, while still cancelling with Bridge's own context.
// Sessions that carry no context fall back to Bridge's.
func writeReply(ctx context.Context, channel Channel, event Event, reply Message) error {
	if event.ctx == nil {
		return channel.WriteMessage(ctx, reply)
	}
	writeCtx, cancel := context.WithCancel(event.ctx)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	return channel.WriteMessage(writeCtx, reply)
}
