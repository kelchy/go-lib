package text

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// BurstConfig configures NewBurstChannel. Configure callbacks before use.
type BurstConfig struct {
	QuietPeriod time.Duration
	// Key defaults to Metadata["sender"]. Empty keys are ignored.
	Key func(Message) string
	// EventTime defaults to arrival time. Zero timestamps use arrival time.
	EventTime func(Message) time.Time
	// Now defaults to time.Now.
	Now func() time.Time
	// AfterFunc defaults to time.AfterFunc. It must not invoke f synchronously.
	AfterFunc func(time.Duration, func()) func() bool
}

type burstItem struct {
	message Message
	at      time.Time
}
type burstGroup struct {
	items      []burstItem
	stop       func() bool
	generation uint64
}
type burstChannel struct {
	Channel
	ctx     context.Context
	cfg     BurstConfig
	mu      sync.Mutex
	pending map[string]*burstGroup
	seen    map[string]bool
	ids     []string
	ready   []Message
	changed chan struct{}
	err     error
}

// NewBurstChannel groups inbound texts independently per key. ctx owns its
// reader and timers; cancel it when finished. The underlying channel must obey
// read cancellation. EOF flushes pending groups; other errors and cancellation
// discard undelivered groups. Writes pass through unchanged.
func NewBurstChannel(ctx context.Context, channel Channel, cfg BurstConfig) (Channel, error) {
	if ctx == nil || channel == nil || cfg.QuietPeriod <= 0 {
		return nil, errors.New("text burst requires context, channel and positive QuietPeriod")
	}
	// Do not introduce a second grouping delay on an enabled channel.
	switch c := channel.(type) {
	case *burstChannel:
		return c, nil
	case *RESTChannel:
		if c.burstConfig.QuietPeriod > 0 {
			return c, nil
		}
	}
	return newBurstChannel(ctx, channel, cfg), nil
}

func newBurstChannel(ctx context.Context, channel Channel, cfg BurstConfig) *burstChannel {
	if cfg.Key == nil {
		cfg.Key = func(m Message) string { return m.Metadata["sender"] }
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.EventTime == nil {
		cfg.EventTime = func(Message) time.Time { return time.Time{} }
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	b := &burstChannel{Channel: channel, ctx: ctx, cfg: cfg, pending: map[string]*burstGroup{}, seen: map[string]bool{}, changed: make(chan struct{})}
	go b.run()
	return b
}
func (b *burstChannel) signal() { close(b.changed); b.changed = make(chan struct{}) }
func (b *burstChannel) run() {
	stop := context.AfterFunc(b.ctx, func() { b.finish(b.ctx.Err()) })
	defer stop()
	for {
		m, err := b.Channel.ReadMessage(b.ctx)
		if err != nil {
			b.finish(err)
			return
		}
		b.accept(m)
	}
}
func (b *burstChannel) accept(m Message) {
	key := b.cfg.Key(m)
	if strings.TrimSpace(key) == "" || strings.TrimSpace(m.Text) == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	if m.ID != "" {
		if b.seen[m.ID] {
			return
		}
		b.seen[m.ID] = true
		b.ids = append(b.ids, m.ID)
		if len(b.ids) > 5000 {
			for _, id := range b.ids[:2500] {
				delete(b.seen, id)
			}
			b.ids = append([]string(nil), b.ids[2500:]...)
		}
	}
	at := b.cfg.EventTime(m)
	if at.IsZero() {
		at = b.cfg.Now()
	}
	metadata := make(map[string]string, len(m.Metadata))
	for k, v := range m.Metadata {
		metadata[k] = v
	}
	m.Metadata = metadata
	p := b.pending[key]
	if p == nil {
		p = &burstGroup{}
		b.pending[key] = p
	}
	p.items = append(p.items, burstItem{m, at})
	if p.stop != nil {
		p.stop()
	}
	p.generation++
	generation := p.generation
	p.stop = b.cfg.AfterFunc(b.cfg.QuietPeriod, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.pending[key] == p && p.generation == generation {
			b.flush(key, p)
		}
	})
}
func (b *burstChannel) flush(key string, p *burstGroup) {
	delete(b.pending, key)
	p.stop()
	sort.SliceStable(p.items, func(i, j int) bool { return p.items[i].at.Before(p.items[j].at) })
	parts := make([]string, len(p.items))
	for i, item := range p.items {
		parts[i] = item.message.Text
	}
	m := p.items[len(p.items)-1].message
	m.Text = strings.Join(parts, "\n")
	b.ready = append(b.ready, m)
	b.signal()
}
func (b *burstChannel) finish(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	if errors.Is(err, io.EOF) {
		keys := make([]string, 0, len(b.pending))
		for key := range b.pending {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			b.flush(key, b.pending[key])
		}
	} else {
		for _, p := range b.pending {
			p.stop()
		}
		b.pending = nil
		b.ready = nil
	}
	b.err = err
	b.signal()
}
func (b *burstChannel) ReadMessage(ctx context.Context) (Message, error) {
	for {
		b.mu.Lock()
		if err := b.ctx.Err(); err != nil {
			b.mu.Unlock()
			return Message{}, err
		}
		if len(b.ready) > 0 {
			m := b.ready[0]
			b.ready[0] = Message{}
			b.ready = b.ready[1:]
			b.mu.Unlock()
			return m, nil
		}
		if b.err != nil {
			err := b.err
			b.mu.Unlock()
			return Message{}, err
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-changed:
		}
	}
}
