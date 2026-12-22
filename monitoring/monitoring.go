// Package monitoring describes dashboards and threshold alerts independently
// of the system that collects metrics or displays the results.
package monitoring

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Dashboard groups panels in display order. Callers choose stable IDs so
// renaming a dashboard or alert preserves its identity.
type Dashboard struct {
	ID     string
	Title  string
	Panels []Panel
}

// Panel displays one signal. The backend adapter binds Signal to a query
// shared by the panel and its optional alert. Several panels can use the same key.
type Panel struct {
	Title  string
	Signal string
	Alert  *Alert
}

// Alert fires when the signal stays strictly above or below Threshold for
// Duration. A zero duration fires on the first matching evaluation.
type Alert struct {
	ID         string
	Name       string
	Comparison Comparison
	Threshold  float64
	Duration   time.Duration
	Severity   string
}

// Comparison specifies which side of a threshold triggers the alert.
type Comparison string

const (
	Above Comparison = "above"
	Below Comparison = "below"
)

type config struct {
	dashboard Dashboard
	err       error
}

// Option configures a dashboard at construction.
type Option func(*config)

// WithTitle overrides the default dashboard title, which is its ID.
func WithTitle(title string) Option {
	return func(c *config) { c.dashboard.Title = title }
}

// WithPanel appends a panel in display order. Copy the alert when capturing
// the option and again on use so dashboards can reuse options independently.
func WithPanel(panel Panel) Option {
	panel = panel.clone()
	return func(c *config) {
		c.dashboard.Panels = append(c.dashboard.Panels, panel.clone())
	}
}

func (p Panel) clone() Panel {
	if p.Alert != nil {
		alert := *p.Alert
		p.Alert = &alert
	}
	return p
}

// WithAlert attaches an alert to the last panel added by WithPanel.
// A second alert on the same panel would replace the first, so New rejects it.
func WithAlert(alert Alert) Option {
	return func(c *config) {
		panels := c.dashboard.Panels
		if len(panels) == 0 {
			c.err = errors.New("WithAlert requires a preceding panel")
			return
		}
		last := &panels[len(panels)-1]
		if last.Alert != nil {
			c.err = fmt.Errorf("panel %d already has an alert", len(panels))
			return
		}
		panelAlert := alert
		last.Alert = &panelAlert
	}
}

// New builds and validates an independent dashboard. Options apply in order.
// Each dashboard needs a stable ID and at least one panel.
func New(id string, opts ...Option) (Dashboard, error) {
	cfg := config{dashboard: Dashboard{ID: id, Title: id}}
	for _, opt := range opts {
		if opt == nil {
			return Dashboard{}, errors.New("nil dashboard option")
		}
		opt(&cfg)
		if cfg.err != nil {
			return Dashboard{}, cfg.err
		}
	}
	if err := cfg.dashboard.Validate(); err != nil {
		return Dashboard{}, err
	}
	return cfg.dashboard, nil
}

// Validate checks the caller's definition without modifying it. Adapters
// check query bindings and any provider-specific limits when rendering.
func (d Dashboard) Validate() error {
	if strings.TrimSpace(d.ID) == "" {
		return errors.New("dashboard ID is required")
	}
	if strings.TrimSpace(d.Title) == "" {
		return errors.New("dashboard title is required")
	}
	if len(d.Panels) == 0 {
		return errors.New("dashboard requires at least one panel")
	}

	alertIDs := make(map[string]bool)
	for i, panel := range d.Panels {
		if strings.TrimSpace(panel.Title) == "" {
			return fmt.Errorf("panel %d: title is required", i+1)
		}
		if strings.TrimSpace(panel.Signal) == "" {
			return fmt.Errorf("panel %d: signal is required", i+1)
		}
		if panel.Alert == nil {
			continue
		}
		if err := panel.Alert.validate(); err != nil {
			return fmt.Errorf("panel %d: %w", i+1, err)
		}
		if alertIDs[panel.Alert.ID] {
			return fmt.Errorf("panel %d: duplicate alert ID %q", i+1, panel.Alert.ID)
		}
		alertIDs[panel.Alert.ID] = true
	}
	return nil
}

func (a Alert) validate() error {
	if strings.TrimSpace(a.ID) == "" {
		return errors.New("alert ID is required")
	}
	if strings.TrimSpace(a.Name) == "" {
		return errors.New("alert name is required")
	}
	if a.Comparison != Above && a.Comparison != Below {
		return errors.New("alert comparison must be above or below")
	}
	if math.IsNaN(a.Threshold) || math.IsInf(a.Threshold, 0) {
		return errors.New("alert threshold must be finite")
	}
	if a.Duration < 0 {
		return errors.New("alert duration cannot be negative")
	}
	if strings.TrimSpace(a.Severity) == "" {
		return errors.New("alert severity is required")
	}
	return nil
}

// Counter selects a monotonically increasing event count by name and exact labels.
type Counter struct {
	Name   string
	Labels map[string]string
}

// SLO describes a rolling success ratio. The caller must count a subset of
// Total events in Good. A target of 0.999 means 99.9% of eligible events.
type SLO struct {
	Good, Total Counter
	Window      time.Duration
	Target      float64
}

// Validate checks the definition. Only the service knows which events qualify.
func (s SLO) Validate() error {
	if strings.TrimSpace(s.Good.Name) == "" || strings.TrimSpace(s.Total.Name) == "" {
		return errors.New("SLO requires both good and total counter names")
	}
	// For a shared counter, successes must retain every filter on eligible events.
	if s.Good.Name == s.Total.Name {
		for name, value := range s.Total.Labels {
			if goodValue, ok := s.Good.Labels[name]; !ok || goodValue != value {
				return errors.New("SLO good counter must include every total counter label")
			}
		}
	}
	if s.Window <= 0 || s.Window%time.Second != 0 {
		return errors.New("SLO window must be a positive whole number of seconds")
	}
	if !(s.Target > 0 && s.Target <= 1) {
		return errors.New("SLO target must be greater than zero and at most one")
	}
	return nil
}

// Alert fires when the rolling success ratio stays below the target for pending.
func (s SLO) Alert(id, name, severity string, pending time.Duration) Alert {
	return Alert{
		ID:         id,
		Name:       name,
		Severity:   severity,
		Comparison: Below,
		Threshold:  s.Target,
		Duration:   pending,
	}
}
