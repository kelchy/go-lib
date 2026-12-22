package monitoring_test

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/monitoring"
)

func temperatureDashboard() monitoring.Dashboard {
	return monitoring.Dashboard{
		ID:    "cold-storage",
		Title: "Cold storage",
		Panels: []monitoring.Panel{
			{Title: "Temperature", Signal: "temperature"},
			{Title: "Too warm", Signal: "temperature", Alert: &monitoring.Alert{
				ID: "warm", Name: "Above freezing", Comparison: monitoring.Above,
				Threshold: 0, Duration: 0, Severity: "critical",
			}},
			{Title: "Too cold", Signal: "temperature", Alert: &monitoring.Alert{
				ID: "cold", Name: "Below range", Comparison: monitoring.Below,
				Threshold: -12.5, Duration: time.Minute, Severity: "warning",
			}},
		},
	}
}

func TestNew(t *testing.T) {
	want := temperatureDashboard()
	got, err := monitoring.New(want.ID,
		monitoring.WithTitle("Previous name"),
		monitoring.WithTitle(want.Title),
		monitoring.WithPanel(want.Panels[0]),
		monitoring.WithPanel(monitoring.Panel{Title: "Too warm", Signal: "temperature"}),
		monitoring.WithAlert(*want.Panels[1].Alert),
		monitoring.WithPanel(want.Panels[2]),
	)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("New() = %+v, %v, want %+v", got, err, want)
	}
}

func TestReusableOptionsOwnTheirAlerts(t *testing.T) {
	original := temperatureDashboard()
	opts := []monitoring.Option{
		monitoring.WithPanel(original.Panels[1]),
		monitoring.WithPanel(original.Panels[0]),
		monitoring.WithAlert(*original.Panels[2].Alert),
	}
	original.Panels[1].Alert.Threshold = 50
	first, err := monitoring.New("storage", opts...)
	if err != nil {
		t.Fatal(err)
	}
	second, err := monitoring.New("storage", opts...)
	if err != nil {
		t.Fatal(err)
	}
	first.Panels[0].Alert.Threshold = 5
	first.Panels[1].Alert.Threshold = 6
	first.Panels[0].Title = "Changed"
	if second.Title != "storage" || second.Panels[0].Title != "Too warm" ||
		second.Panels[0].Alert.Threshold != 0 || second.Panels[1].Alert.Threshold != -12.5 {
		t.Fatalf("reusing options changed another dashboard: %+v", second)
	}
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	panels := temperatureDashboard().Panels
	panel := monitoring.WithPanel(panels[0])
	alert := monitoring.WithAlert(*panels[1].Alert)
	for name, opts := range map[string][]monitoring.Option{
		"empty":              nil,
		"nil option":         {panel, nil},
		"blank title":        {panel, monitoring.WithTitle(" ")},
		"alert before panel": {alert, panel},
		"second alert":       {panel, alert, alert},
		"existing alert":     {monitoring.WithPanel(panels[2]), alert},
		"duplicate ID":       {panel, alert, panel, alert},
		"invalid alert":      {panel, monitoring.WithAlert(monitoring.Alert{})},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := monitoring.New("storage", opts...)
			if err == nil || !reflect.DeepEqual(d, monitoring.Dashboard{}) {
				t.Fatalf("expected error and empty dashboard, got %+v, %v", d, err)
			}
		})
	}
}

func TestDashboardValidate(t *testing.T) {
	dashboard := temperatureDashboard()
	if err := dashboard.Validate(); err != nil {
		t.Fatalf("shared signal with independent alerts: %v", err)
	}
	dashboard.Panels = dashboard.Panels[:1]
	if err := dashboard.Validate(); err != nil {
		t.Fatalf("dashboard without alerts: %v", err)
	}
}

func TestDashboardRejectsInvalidDefinitions(t *testing.T) {
	tests := []struct {
		want   string
		change func(*monitoring.Dashboard)
	}{
		{"dashboard ID", func(d *monitoring.Dashboard) { d.ID = " " }},
		{"dashboard title", func(d *monitoring.Dashboard) { d.Title = "" }},
		{"at least one panel", func(d *monitoring.Dashboard) { d.Panels = nil }},
		{"panel 1: title", func(d *monitoring.Dashboard) { d.Panels[0].Title = "\t" }},
		{"panel 1: signal", func(d *monitoring.Dashboard) { d.Panels[0].Signal = " " }},
		{"panel 3: duplicate alert ID", func(d *monitoring.Dashboard) { d.Panels[2].Alert.ID = "warm" }},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			dashboard := temperatureDashboard()
			tt.change(&dashboard)
			if err := dashboard.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestDashboardRejectsInvalidAlerts(t *testing.T) {
	tests := []struct {
		name   string
		change func(*monitoring.Alert)
	}{
		{"missing ID", func(a *monitoring.Alert) { a.ID = " " }},
		{"missing name", func(a *monitoring.Alert) { a.Name = "" }},
		{"missing comparison", func(a *monitoring.Alert) { a.Comparison = "" }},
		{"unsupported comparison", func(a *monitoring.Alert) { a.Comparison = "equal" }},
		{"NaN", func(a *monitoring.Alert) { a.Threshold = math.NaN() }},
		{"positive infinity", func(a *monitoring.Alert) { a.Threshold = math.Inf(1) }},
		{"negative infinity", func(a *monitoring.Alert) { a.Threshold = math.Inf(-1) }},
		{"negative duration", func(a *monitoring.Alert) { a.Duration = -time.Nanosecond }},
		{"missing severity", func(a *monitoring.Alert) { a.Severity = "\n" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dashboard := temperatureDashboard()
			tt.change(dashboard.Panels[1].Alert)
			if err := dashboard.Validate(); err == nil || !strings.Contains(err.Error(), "panel 2: alert") {
				t.Fatalf("Validate() = %v, want alert error for panel 2", err)
			}
		})
	}
}

func TestSharedCounterLabels(t *testing.T) {
	s := monitoring.SLO{
		Total:  monitoring.Counter{Name: "requests", Labels: map[string]string{"env": "prod"}},
		Good:   monitoring.Counter{Name: "requests", Labels: map[string]string{"env": "prod", "result": "ok"}},
		Window: time.Minute,
		Target: 0.99,
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.Good.Labels["env"] = "staging"
	if err := s.Validate(); err == nil {
		t.Fatal("accepted different environments for good and total events")
	}
	delete(s.Good.Labels, "env")
	if err := s.Validate(); err == nil {
		t.Fatal("accepted a missing filter on good events")
	}
}

func TestSLO(t *testing.T) {
	s := monitoring.SLO{
		Good:   monitoring.Counter{Name: "success_total"},
		Total:  monitoring.Counter{Name: "attempts_total"},
		Window: time.Second,
		Target: 1,
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.Target = 0.999
	alert := s.Alert("success", "Low success", "warning", time.Minute)
	want := monitoring.Alert{
		ID: "success", Name: "Low success", Severity: "warning",
		Comparison: monitoring.Below, Threshold: 0.999, Duration: time.Minute,
	}
	if alert != want {
		t.Fatalf("alert = %+v, want %+v", alert, want)
	}

	for name, invalidate := range map[string]func(*monitoring.SLO){
		"missing good":      func(s *monitoring.SLO) { s.Good.Name = "" },
		"blank total":       func(s *monitoring.SLO) { s.Total.Name = " " },
		"zero window":       func(s *monitoring.SLO) { s.Window = 0 },
		"negative window":   func(s *monitoring.SLO) { s.Window = -time.Second },
		"fractional window": func(s *monitoring.SLO) { s.Window += time.Millisecond },
		"zero target":       func(s *monitoring.SLO) { s.Target = 0 },
		"negative target":   func(s *monitoring.SLO) { s.Target = -1 },
		"large target":      func(s *monitoring.SLO) { s.Target = 1.01 },
		"NaN target":        func(s *monitoring.SLO) { s.Target = math.NaN() },
		"infinite target":   func(s *monitoring.SLO) { s.Target = math.Inf(1) },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := s
			invalidate(&invalid)
			if err := invalid.Validate(); err == nil {
				t.Fatal("expected invalid SLO to be rejected")
			}
		})
	}
}
