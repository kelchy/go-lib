package grafana_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/monitoring"
	"github.com/kelchy/go-lib/monitoring/grafana"
)

func exampleDashboard() (monitoring.Dashboard, grafana.Target) {
	d := monitoring.Dashboard{
		ID: "shipping", Title: "Shipping",
		Panels: []monitoring.Panel{
			{Title: "Queue size", Signal: "queue"},
			{Title: "Pending orders", Signal: "queue", Alert: &monitoring.Alert{
				ID: "backlog", Name: "Growing backlog", Comparison: monitoring.Above,
				Threshold: 0, Duration: 5 * time.Minute, Severity: "warning",
			}},
		},
	}
	target := grafana.Target{
		FolderUID: "ops", PrometheusUID: "metrics",
		Queries: map[string]string{"queue": `sum(queue_depth{service=~"ship$"})`},
	}
	return d, target
}

func TestRender(t *testing.T) {
	d, target := exampleDashboard()
	bundle, err := grafana.Render(d, target)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Dashboard.Overwrite || bundle.Dashboard.FolderUID != "ops" || len(bundle.Alerts) != 1 {
		t.Fatalf("unexpected creation request: %+v", bundle)
	}
	rule := bundle.Alerts[0]
	if !rule.IsPaused || rule.For != "300s" || rule.NoDataState != "NoData" || rule.ExecErrState != "Error" ||
		rule.Annotations["__dashboardUid__"] != "shipping" || rule.Annotations["__panelId__"] != "2" ||
		rule.UID != "backlog" || rule.Labels["severity"] != "warning" || rule.FolderUID != "ops" {
		t.Fatalf("unexpected rule: %+v", rule)
	}
	if rule.Condition != "B" || rule.Data[0].DatasourceUID != "metrics" ||
		rule.Data[0].Model["expr"] != target.Queries["queue"] || rule.Data[0].Model["instant"] != true ||
		rule.Data[1].Model["expression"] != "A" {
		t.Fatalf("unexpected query chain: %+v", rule.Data)
	}
	// Inspect the actual wire representation to catch misspelled Grafana keys.
	body, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`"folderUid":"ops"`, `"folderUID":"ops"`, `"isPaused":true`, `"overwrite":false`,
		`"evaluator":{"params":[0],"type":"gt"}`, `"datasourceUid":"metrics"`,
	} {
		if !strings.Contains(string(body), part) {
			t.Errorf("missing %s in %s", part, body)
		}
	}
	var dashboard struct {
		Panels []struct {
			ID      int
			GridPos struct{ Y int }
			Targets []struct{ Expr string }
		}
	}
	raw, err := json.Marshal(bundle.Dashboard.Dashboard)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatal(err)
	}
	if len(dashboard.Panels) != 2 || dashboard.Panels[1].ID != 2 || dashboard.Panels[1].GridPos.Y != 8 ||
		dashboard.Panels[1].Targets[0].Expr != rule.Data[0].Model["expr"] {
		t.Fatalf("rule and panel disagree: %+v", dashboard.Panels)
	}
}

func TestRenderBelowAndDashboardOnly(t *testing.T) {
	d, target := exampleDashboard()
	alert := d.Panels[1].Alert
	alert.Duration = 0
	alert.Comparison = monitoring.Below
	alert.Threshold = -1.5
	bundle, err := grafana.Render(d, target)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(bundle.Alerts[0])
	if err != nil || bundle.Alerts[0].For != "0s" || !strings.Contains(string(body), `"evaluator":{"params":[-1.5],"type":"lt"}`) {
		t.Fatalf("unexpected threshold: %s, %v", body, err)
	}
	d.Panels = d.Panels[:1]
	bundle, err = grafana.Render(d, target)
	if err != nil || bundle.Alerts == nil || len(bundle.Alerts) != 0 {
		t.Fatalf("dashboard-only render: %+v, %v", bundle, err)
	}
}

func TestRenderRejectsInvalidInputWithoutPartialOutput(t *testing.T) {
	for name, change := range map[string]func(*monitoring.Dashboard, *grafana.Target){
		"invalid definition": func(d *monitoring.Dashboard, _ *grafana.Target) { d.Title = "" },
		"dashboard UID":      func(d *monitoring.Dashboard, _ *grafana.Target) { d.ID = "bad/id" },
		"long folder UID":    func(_ *monitoring.Dashboard, g *grafana.Target) { g.FolderUID = strings.Repeat("a", 41) },
		"missing datasource": func(_ *monitoring.Dashboard, g *grafana.Target) { g.PrometheusUID = "" },
		"no binding":         func(d *monitoring.Dashboard, _ *grafana.Target) { d.Panels[1].Signal = "missing" },
		"blank expression":   func(_ *monitoring.Dashboard, g *grafana.Target) { g.Queries["queue"] = " " },
		"bad alert UID":      func(d *monitoring.Dashboard, _ *grafana.Target) { d.Panels[1].Alert.ID = "bad id" },
		"subsecond":          func(d *monitoring.Dashboard, _ *grafana.Target) { d.Panels[1].Alert.Duration = time.Millisecond },
		"dashboard variable": func(_ *monitoring.Dashboard, g *grafana.Target) { g.Queries["queue"] = `queue{env="$env"}` },
		"template":           func(_ *monitoring.Dashboard, g *grafana.Target) { g.Queries["queue"] = `queue{env="${env}"}` },
		"legacy variable":    func(_ *monitoring.Dashboard, g *grafana.Target) { g.Queries["queue"] = `queue{env="[[env]]"}` },
	} {
		t.Run(name, func(t *testing.T) {
			d, target := exampleDashboard()
			change(&d, &target)
			bundle, err := grafana.Render(d, target)
			if err == nil || !reflect.DeepEqual(bundle, grafana.Bundle{}) {
				t.Fatalf("got partial output or no error: %+v, %v", bundle, err)
			}
		})
	}
}

func TestSuccessRatio(t *testing.T) {
	s := monitoring.SLO{
		Good: monitoring.Counter{Name: "requests_total", Labels: map[string]string{
			"result": "ok", "env": "dev\"\\\n$region",
		}},
		Total:  monitoring.Counter{Name: "requests_total", Labels: map[string]string{"env": "dev\"\\\n$region"}},
		Window: 5 * time.Minute,
		Target: 0.99,
	}
	query, err := grafana.SuccessRatio(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `(sum(increase({__name__="requests_total",env="dev\"\\\n\x24region",result="ok"}[300s])) or vector(0)) / ` +
		`(sum(increase({__name__="requests_total",env="dev\"\\\n\x24region"}[300s])) > 0)`
	if query != want {
		t.Fatalf("query = %s, want %s", query, want)
	}

	s.Good = monitoring.Counter{Name: "success_total"}
	s.Total = monitoring.Counter{Name: "on"}
	query, err = grafana.SuccessRatio(s)
	if err != nil {
		t.Fatal(err)
	}
	want = `sum(increase({__name__="success_total"}[300s])) / (sum(increase({__name__="on"}[300s])) > 0)`
	if query != want {
		t.Fatalf("query = %s, want %s", query, want)
	}
}

func TestLiteralVariablesInAlertLabels(t *testing.T) {
	s := monitoring.SLO{
		Good:   monitoring.Counter{Name: "events", Labels: map[string]string{"result": "[[region]]-$env"}},
		Total:  monitoring.Counter{Name: "events"},
		Window: time.Minute,
		Target: 0.95,
	}
	query, err := grafana.SuccessRatio(s)
	if err != nil {
		t.Fatal(err)
	}
	d, target := exampleDashboard()
	target.Queries["queue"] = query
	bundle, err := grafana.Render(d, target)
	if err != nil {
		t.Fatal(err)
	}
	got := bundle.Alerts[0].Data[0].Model["expr"]
	if got != query || !strings.Contains(query, `result="\x5b\x5bregion]]-\x24env"`) {
		t.Fatalf("lost literal template characters: %s", got)
	}
}

func TestInvalidSuccessRatio(t *testing.T) {
	for name, invalidate := range map[string]func(*monitoring.SLO){
		"invalid SLO":    func(s *monitoring.SLO) { s.Window = 0 },
		"invalid metric": func(s *monitoring.SLO) { s.Good.Name = "1invalid" },
		"invalid label":  func(s *monitoring.SLO) { s.Total.Labels = map[string]string{"x} or vector(0)": ""} },
		"reserved name":  func(s *monitoring.SLO) { s.Good.Labels = map[string]string{"__name__": "other"} },
		"invalid UTF-8":  func(s *monitoring.SLO) { s.Good.Labels = map[string]string{"a": "\xff"} },
	} {
		t.Run(name, func(t *testing.T) {
			s := monitoring.SLO{
				Good:   monitoring.Counter{Name: "success_total"},
				Total:  monitoring.Counter{Name: "attempts_total"},
				Window: time.Minute,
				Target: 0.99,
			}
			invalidate(&s)
			if q, err := grafana.SuccessRatio(s); err == nil || q != "" {
				t.Fatalf("invalid SLO returned %q, %v", q, err)
			}
		})
	}
}

func ExampleRender() {
	success := monitoring.SLO{
		Total: monitoring.Counter{
			Name:   "checkout_requests_total",
			Labels: map[string]string{"environment": "demo"},
		},
		Good: monitoring.Counter{
			Name:   "checkout_requests_total",
			Labels: map[string]string{"environment": "demo", "result": "success"},
		},
		Window: 5 * time.Minute,
		Target: 0.99,
	}
	dashboard, err := monitoring.New("checkout",
		monitoring.WithTitle("Checkout"),
		monitoring.WithPanel(monitoring.Panel{Title: "Successful checkouts (fraction)", Signal: "success"}),
		monitoring.WithAlert(success.Alert("checkout-low-success", "Checkout success below 99%", "warning", 2*time.Minute)),
	)
	if err != nil {
		panic(err)
	}
	query, err := grafana.SuccessRatio(success)
	if err != nil {
		panic(err)
	}
	bundle, err := grafana.Render(dashboard, grafana.Target{
		FolderUID:     "checkout-team",
		PrometheusUID: "demo-prometheus",
		Queries:       map[string]string{"success": query},
	})
	if err != nil {
		panic(err)
	}
	rule := bundle.Alerts[0]
	fmt.Println(bundle.Dashboard.Dashboard["title"], rule.Title)
	fmt.Println("Paused:", rule.IsPaused, "Pending:", rule.For)
	// Output:
	// Checkout Checkout success below 99%
	// Paused: true Pending: 120s
}
