package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// BearerToken holds a raw credential and its absolute expiration time.
// Use Value only where the credential is needed.
type BearerToken struct {
	Value     string `json:"-"`
	ExpiresAt time.Time
}

func (BearerToken) String() string   { return "[redacted]" }
func (BearerToken) GoString() string { return "[redacted]" }

// BearerTokenSource fetches a fresh token. It should honor cancellation.
type BearerTokenSource func(context.Context) (BearerToken, error)

// BearerTokenCache shares one credential across concurrent callers.
// Use a separate cache for each identity and scope.
type BearerTokenCache struct {
	source  BearerTokenSource
	skew    time.Duration
	mu      sync.Mutex
	token   BearerToken
	refresh *tokenRefresh
}

func (*BearerTokenCache) String() string   { return "[redacted]" }
func (*BearerTokenCache) GoString() string { return "[redacted]" }

type tokenRefresh struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	token   BearerToken
	err     error
}

// NewBearerTokenCache requires tokens to have strictly more than skew left to live.
func NewBearerTokenCache(source BearerTokenSource, skew time.Duration) (*BearerTokenCache, error) {
	if source == nil || skew < 0 {
		return nil, errors.New("bearer token source and nonnegative expiry skew required")
	}
	return &BearerTokenCache{source: source, skew: skew}, nil
}

// Token returns a cached token or joins a refresh. The source receives the first
// caller's context values and is canceled when all callers leave. Source errors
// are replaced with a generic error because they may contain credentials.
func (c *BearerTokenCache) Token(ctx context.Context) (BearerToken, error) {
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return BearerToken{}, err
	}
	if c.token.ExpiresAt.After(time.Now().Add(c.skew)) {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	r := c.refresh
	if r == nil {
		ctxRefresh, cancel := context.WithCancel(context.WithoutCancel(ctx))
		r = &tokenRefresh{done: make(chan struct{}), cancel: cancel}
		c.refresh = r
		go c.fetch(ctxRefresh, r)
	}
	r.waiters++
	c.mu.Unlock()

	select {
	case <-r.done:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		c.mu.Lock()
		r.waiters--
		if r.waiters == 0 && c.refresh == r {
			c.refresh = nil
			r.cancel()
		}
		c.mu.Unlock()
		return BearerToken{}, err
	}
	return r.token, r.err
}

func (c *BearerTokenCache) fetch(ctx context.Context, r *tokenRefresh) {
	defer r.cancel()
	token, err := c.source(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	// An abandoned source may finish after its replacement.
	if c.refresh != r {
		return
	}
	if err != nil || strings.TrimSpace(token.Value) == "" || !token.ExpiresAt.After(time.Now().Add(c.skew)) {
		r.err = errors.New("failed to obtain a usable bearer token")
	} else {
		c.token = token
		r.token = token
	}
	c.refresh = nil
	close(r.done)
}

// Invalidate clears the cached token only if it matches the rejected credential.
func (c *BearerTokenCache) Invalidate(rejected string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rejected == "" || c.token.Value != rejected {
		return false
	}
	c.token = BearerToken{}
	return true
}
