package text

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Route reads channel and keeps one Session per conversation key
// (by default the sender, Metadata["sender"]), connecting it on
// the key's first message with connect. Replies go back through
// channel with the inbound message's Metadata, as Bridge does, so
// each reply is addressed to its own sender.
//
// Each key's messages reach its session in order; different keys
// run concurrently. connect is the project's: typically
// pipeline.Connect(ctx, Config{SessionID: key, Memory: ...}), so
// memory is per sender and survives restarts. Route owns every
// session it opens and closes them all before returning: on
// channel EOF pending replies drain first, on ctx done sessions
// close at once. Route returns nil on EOF or ctx done, and the
// channel's error otherwise.
//
// A message with no key is dropped and reported through
// WithRouteEvent, never routed to a shared session. A connect
// failure, a session error or a failed reply likewise closes only
// that key's session and is reported; the next message for the
// key reconnects.
func Route(ctx context.Context, channel Channel, connect func(ctx context.Context, key string) (Session, error), opts ...RouteOption) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if channel == nil || connect == nil {
		return errors.New("text route requires channel and connect")
	}
	cfg := routeConfig{key: func(msg Message) string { return msg.Metadata["sender"] }}
	for _, opt := range opts {
		opt(&cfg)
	}
	r := &router{
		ctx: ctx, channel: channel, connect: connect, cfg: cfg,
		entries: map[string]*routeEntry{}, changed: make(chan struct{}),
	}
	return r.run()
}

type routeConfig struct {
	key         func(Message) string
	idleTimeout time.Duration
	maxSessions int
	onEvent     func(key string, e Event)
}

// RouteOption configures Route.
type RouteOption func(*routeConfig)

// WithKey sets the conversation key for a message. The default is
// Metadata["sender"]. A message whose key is empty is dropped and
// reported, not routed.
func WithKey(fn func(Message) string) RouteOption {
	return func(c *routeConfig) {
		if fn != nil {
			c.key = fn
		}
	}
}

// WithIdleTimeout closes a session after no messages for this
// long; its pending replies drain first, and the next message for
// the key reconnects. Zero or less disables the timeout.
func WithIdleTimeout(d time.Duration) RouteOption {
	return func(c *routeConfig) { c.idleTimeout = d }
}

// WithMaxSessions bounds open sessions. At the bound, a message
// for a new key closes the least recently used idle session to
// make room; if none is idle, Route waits for one to finish
// (backpressure on the channel) rather than exceeding the bound.
// Zero or less means no bound.
func WithMaxSessions(n int) RouteOption {
	return func(c *routeConfig) { c.maxSessions = n }
}

// WithRouteEvent observes every session event Route consumes,
// tagged with its conversation key, plus an EventError for each
// dropped message or failed session. Calls are serialised.
func WithRouteEvent(fn func(key string, e Event)) RouteOption {
	return func(c *routeConfig) { c.onEvent = fn }
}

type router struct {
	ctx     context.Context
	channel Channel
	connect func(ctx context.Context, key string) (Session, error)
	cfg     routeConfig

	mu      sync.Mutex
	entries map[string]*routeEntry
	changed chan struct{} // closed and replaced on every state change
	seq     uint64

	writeMu sync.Mutex // serialises replies on the shared channel
	eventMu sync.Mutex // serialises WithRouteEvent calls
}

type routeEntry struct {
	key     string
	session Session // nil while connecting
	channel *routedChannel
	cancel  context.CancelFunc
	done    chan struct{} // closed once the session is closed and forgotten

	pending     int    // dispatched turns not yet complete
	lastSeq     uint64 // last dispatch, for least-recently-used eviction
	closing     bool   // no new messages; draining or shutting down
	idleExpired bool   // idle timeout fired with turns still pending
	sessionErr  bool   // session already reported its own EventError
	timer       *time.Timer
	timerGen    uint64
}

type readResult struct {
	msg Message
	err error
}

func (r *router) run() error {
	stop := make(chan struct{})
	results := make(chan readResult)
	go func() {
		for {
			msg, err := r.channel.ReadMessage(r.ctx)
			select {
			case results <- readResult{msg, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var runErr error
	drain := false
loop:
	for {
		select {
		case <-r.ctx.Done():
			break loop
		case res := <-results:
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					drain = true
				} else if !errors.Is(res.err, context.Canceled) {
					runErr = res.err
				}
				break loop
			}
			if err := r.dispatch(res.msg); err != nil {
				break loop // ctx done while waiting for a session slot
			}
		}
	}
	close(stop)
	r.shutdown(drain)
	return runErr
}

// shutdown closes every session Route opened and waits for them:
// gracefully (inbox EOF, replies drain) on channel EOF, at once
// (entry ctx cancelled) otherwise.
func (r *router) shutdown(drain bool) {
	r.mu.Lock()
	entries := make([]*routeEntry, 0, len(r.entries))
	for _, e := range r.entries {
		e.closing = true
		entries = append(entries, e)
	}
	r.mu.Unlock()
	for _, e := range entries {
		if drain {
			e.channel.closeInbox()
		} else {
			e.cancel()
		}
	}
	for _, e := range entries {
		<-e.done
	}
}

// dispatch routes one inbound message to its key's session,
// connecting or evicting as needed. It returns an error only when
// ctx ends while waiting.
func (r *router) dispatch(msg Message) error {
	if strings.TrimSpace(msg.Text) == "" {
		return nil // blank messages start no turn, as in Bridge
	}
	key := r.cfg.key(msg)
	if key == "" {
		r.report("", fmt.Errorf("text route: dropping message with no conversation key"))
		return nil
	}
	for {
		r.mu.Lock()
		e, ok := r.entries[key]
		if ok && e.closing {
			// Draining after idle timeout or eviction: wait for it
			// to close, then reconnect, so one key never has two
			// sessions at once.
			done := e.done
			r.mu.Unlock()
			select {
			case <-done:
				continue
			case <-r.ctx.Done():
				return r.ctx.Err()
			}
		}
		if ok {
			r.enqueueLocked(e, msg)
			r.mu.Unlock()
			return nil
		}
		if r.cfg.maxSessions > 0 && len(r.entries) >= r.cfg.maxSessions {
			victim := r.lruIdleLocked()
			if victim == nil {
				changed := r.changed
				r.mu.Unlock()
				select {
				case <-changed:
					continue
				case <-r.ctx.Done():
					return r.ctx.Err()
				}
			}
			victim.closing = true
			victim.channel.closeInbox()
			done := victim.done
			r.mu.Unlock()
			select {
			case <-done:
				continue
			case <-r.ctx.Done():
				return r.ctx.Err()
			}
		}
		// Reserve the slot before connecting so the bound holds
		// while connect runs outside the lock.
		e = &routeEntry{key: key, done: make(chan struct{})}
		e.channel = &routedChannel{router: r, changed: make(chan struct{})}
		r.entries[key] = e
		r.enqueueLocked(e, msg)
		r.mu.Unlock()
		r.connectEntry(e)
		return nil
	}
}

func (r *router) enqueueLocked(e *routeEntry, msg Message) {
	e.pending++
	r.seq++
	e.lastSeq = r.seq
	e.idleExpired = false
	r.armIdleLocked(e)
	e.channel.push(msg)
}

// connectEntry opens e's session and starts its Bridge. A failure
// drops the queued message, reports, and forgets the key so the
// next message retries.
func (r *router) connectEntry(e *routeEntry) {
	session, err := r.connect(r.ctx, e.key)
	if err == nil && session == nil {
		err = errors.New("text route: connect returned no session")
	}
	if err != nil {
		r.mu.Lock()
		if e.timer != nil {
			e.timer.Stop()
		}
		if r.entries[e.key] == e {
			delete(r.entries, e.key)
		}
		r.notifyLocked()
		r.mu.Unlock()
		close(e.done)
		if r.ctx.Err() == nil {
			r.report(e.key, err)
		}
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.mu.Lock()
	e.session = session
	e.cancel = cancel
	r.mu.Unlock()
	go r.serve(e, ctx)
}

// serve bridges one session until it ends, then closes and
// forgets it. Bridge errors that Route did not cause (session
// error, failed reply, failed send) are reported; the key
// reconnects on its next message.
func (r *router) serve(e *routeEntry, ctx context.Context) {
	err := Bridge(ctx, e.channel, e.session, OnEvent(func(ev Event) {
		r.onSessionEvent(e, ev)
	}))
	r.mu.Lock()
	closing := e.closing
	e.closing = true
	sessionErr := e.sessionErr
	if e.timer != nil {
		e.timer.Stop()
	}
	r.mu.Unlock()
	if err != nil && !closing && !sessionErr && r.ctx.Err() == nil {
		r.report(e.key, err)
	}
	_ = e.session.Close()
	e.cancel()
	r.mu.Lock()
	if r.entries[e.key] == e {
		delete(r.entries, e.key)
	}
	r.notifyLocked()
	r.mu.Unlock()
	close(e.done)
}

func (r *router) onSessionEvent(e *routeEntry, ev Event) {
	closeIdle := false
	if ev.Type == EventError || ev.Type == EventClosed {
		r.mu.Lock()
		e.closing = true // dead session: next message waits, then reconnects
		if ev.Type == EventError {
			e.sessionErr = true
		}
		r.mu.Unlock()
	}
	if ev.Type == EventTurnComplete || ev.Type == EventError {
		r.mu.Lock()
		if e.pending > 0 {
			e.pending--
		}
		if e.pending == 0 {
			r.notifyLocked() // a session slot may have freed
			if e.idleExpired && !e.closing {
				e.closing = true
				closeIdle = true
			}
		}
		r.mu.Unlock()
	}
	r.emit(e.key, ev)
	if closeIdle {
		e.channel.closeInbox() // replies already drained: pending hit zero
	}
}

// armIdleLocked (re)starts e's idle timer. The generation guards
// against a timer callback already waiting on the lock when a new
// message re-arms it.
func (r *router) armIdleLocked(e *routeEntry) {
	if r.cfg.idleTimeout <= 0 {
		return
	}
	if e.timer != nil {
		e.timer.Stop()
	}
	e.timerGen++
	gen := e.timerGen
	e.timer = time.AfterFunc(r.cfg.idleTimeout, func() { r.idleFired(e, gen) })
}

func (r *router) idleFired(e *routeEntry, gen uint64) {
	r.mu.Lock()
	if e.timerGen != gen || e.closing || r.entries[e.key] != e {
		r.mu.Unlock()
		return
	}
	if e.pending > 0 {
		e.idleExpired = true // close once the pending replies drain
		r.mu.Unlock()
		return
	}
	e.closing = true
	r.mu.Unlock()
	e.channel.closeInbox()
}

// lruIdleLocked returns the least recently used session with no
// pending turns, or nil when every session is busy.
func (r *router) lruIdleLocked() *routeEntry {
	var victim *routeEntry
	for _, e := range r.entries {
		if e.closing || e.session == nil || e.pending > 0 {
			continue
		}
		if victim == nil || e.lastSeq < victim.lastSeq {
			victim = e
		}
	}
	return victim
}

func (r *router) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *router) emit(key string, ev Event) {
	if r.cfg.onEvent == nil {
		return
	}
	r.eventMu.Lock()
	r.cfg.onEvent(key, ev)
	r.eventMu.Unlock()
}

func (r *router) report(key string, err error) {
	r.emit(key, Event{Type: EventError, Err: err})
}

// routedChannel is one key's view of the shared channel: inbound
// messages queue for its Bridge, replies write through to the
// shared channel one at a time.
type routedChannel struct {
	router *router

	mu      sync.Mutex
	queue   []Message
	closed  bool
	changed chan struct{}
}

func (c *routedChannel) push(msg Message) {
	c.mu.Lock()
	c.queue = append(c.queue, msg)
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

func (c *routedChannel) closeInbox() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.changed)
		c.changed = make(chan struct{})
	}
	c.mu.Unlock()
}

func (c *routedChannel) ReadMessage(ctx context.Context) (Message, error) {
	for {
		c.mu.Lock()
		if len(c.queue) > 0 {
			msg := c.queue[0]
			c.queue = c.queue[1:]
			c.mu.Unlock()
			return msg, nil
		}
		if c.closed {
			c.mu.Unlock()
			return Message{}, io.EOF
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return Message{}, ctx.Err()
		}
	}
}

func (c *routedChannel) WriteMessage(ctx context.Context, msg Message) error {
	c.router.writeMu.Lock()
	defer c.router.writeMu.Unlock()
	return c.router.channel.WriteMessage(ctx, msg)
}
