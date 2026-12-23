// Package fallback is an optional agent.Model that sends each completion to
// a primary model and, when that fails, sends the same request to a backup
// model. A project that wants no backup keeps passing its single model.
//
// It switches per model call, not per run: a run that already ran tools
// carries on with the backup from where it stopped, so no tool runs twice.
package fallback

import (
	"context"
	"errors"
	"fmt"

	"github.com/kelchy/go-lib/agent"
)

// Model completes with a primary model, and with a backup when the primary
// fails.
type Model struct {
	primary  agent.Model
	backup   agent.Model
	should   func(error) bool
	onSwitch func(error)
}

// Option configures a Model at construction.
type Option func(*Model)

// WithShouldFallback decides which primary errors switch to the backup; by
// default every error does, except the caller's own cancellation. A nil
// function keeps the default.
func WithShouldFallback(should func(error) bool) Option {
	return func(m *Model) { m.should = should }
}

// WithOnFallback is called with the primary's error each time the backup is
// used, for example to log or count switches.
func WithOnFallback(onSwitch func(error)) Option {
	return func(m *Model) { m.onSwitch = onSwitch }
}

// New returns a Model over primary and backup; both are required.
func New(primary, backup agent.Model, opts ...Option) (*Model, error) {
	if primary == nil || backup == nil {
		return nil, errors.New("fallback: primary and backup models are required")
	}
	m := &Model{primary: primary, backup: backup}
	for _, opt := range opts {
		opt(m)
	}
	if m.should == nil {
		m.should = func(error) bool { return true }
	}
	return m, nil
}

// Complete sends req to the primary model, and to the backup when the
// primary fails with an error that should fall back. A cancelled or expired
// ctx never falls back. When both fail, the error holds both causes.
func (m *Model) Complete(ctx context.Context, req agent.Request) (agent.Response, error) {
	res, err := m.primary.Complete(ctx, req)
	if err == nil || ctx.Err() != nil || !m.should(err) {
		return res, err
	}
	if m.onSwitch != nil {
		m.onSwitch(err)
	}
	res, berr := m.backup.Complete(ctx, req)
	if berr != nil {
		return agent.Response{}, fmt.Errorf("fallback: primary: %w; backup: %w", err, berr)
	}
	return res, nil
}
