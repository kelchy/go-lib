// Package grafana binds monitoring definitions to Prometheus queries.
// Render builds request bodies offline. Client publishes them to Grafana.
package grafana

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kelchy/go-lib/monitoring"
)

// Target names existing Grafana resources. Queries maps each panel's Signal
// to a complete PromQL expression, including the service's scope.
type Target struct {
	FolderUID     string
	PrometheusUID string
	Queries       map[string]string
}

// Bundle separates the dashboard creation request from the individual
// alert creation requests. The dashboard must exist before its linked alerts.
type Bundle struct {
	Dashboard DashboardRequest `json:"dashboard"`
	Alerts    []Rule           `json:"alerts"`
}

// DashboardRequest is the body for POST /api/dashboards/db.
type DashboardRequest struct {
	FolderUID string         `json:"folderUid"`
	Overwrite bool           `json:"overwrite"`
	Dashboard map[string]any `json:"dashboard"`
}

// Rule is the body for POST /api/v1/provisioning/alert-rules.
type Rule struct {
	UID          string            `json:"uid"`
	Title        string            `json:"title"`
	FolderUID    string            `json:"folderUID"`
	RuleGroup    string            `json:"ruleGroup"`
	Condition    string            `json:"condition"`
	For          string            `json:"for"`
	NoDataState  string            `json:"noDataState"`
	ExecErrState string            `json:"execErrState"`
	IsPaused     bool              `json:"isPaused"`
	Annotations  map[string]string `json:"annotations"`
	Labels       map[string]string `json:"labels"`
	Data         []Query           `json:"data"`
}

// Query holds either a Prometheus query or a Grafana expression.
type Query struct {
	RefID             string           `json:"refId"`
	DatasourceUID     string           `json:"datasourceUid"`
	RelativeTimeRange map[string]int64 `json:"relativeTimeRange"`
	Model             map[string]any   `json:"model"`
}

var (
	uid               = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)
	dashboardVariable = regexp.MustCompile(`\$[a-zA-Z_0-9{]|\[\[[a-zA-Z_]`)
)

// Render uses the same query for the time series and its optional alert.
// A failed definition returns an empty bundle, so callers cannot accidentally
// publish a partial dashboard. All generated alerts start paused.
func Render(d monitoring.Dashboard, target Target) (Bundle, error) {
	if err := d.Validate(); err != nil {
		return Bundle{}, err
	}
	if !uid.MatchString(d.ID) || !uid.MatchString(target.FolderUID) || !uid.MatchString(target.PrometheusUID) {
		return Bundle{}, errors.New("dashboard, folder and Prometheus UIDs must each contain 1–40 letters, digits, underscores or hyphens")
	}

	panels := make([]map[string]any, 0, len(d.Panels))
	rules := make([]Rule, 0)
	for i, panel := range d.Panels {
		expr := target.Queries[panel.Signal]
		if strings.TrimSpace(expr) == "" {
			return Bundle{}, fmt.Errorf("missing PromQL for signal %q", panel.Signal)
		}
		panelID := i + 1
		panels = append(panels, timeSeries(panelID, panel.Title, target.PrometheusUID, expr))
		if panel.Alert == nil {
			continue
		}
		alert := *panel.Alert
		if !uid.MatchString(alert.ID) {
			return Bundle{}, fmt.Errorf("invalid Grafana alert UID %q", alert.ID)
		}
		if alert.Duration%time.Second != 0 {
			return Bundle{}, fmt.Errorf("alert %q requires a whole number of seconds", alert.ID)
		}
		// A scheduled evaluation has no viewer to select dashboard variables.
		if dashboardVariable.MatchString(expr) {
			return Bundle{}, fmt.Errorf("alert %q depends on a dashboard variable", alert.ID)
		}
		rules = append(rules, thresholdRule(target, d.ID, panelID, alert, expr))
	}

	return Bundle{
		Dashboard: DashboardRequest{
			FolderUID: target.FolderUID,
			Overwrite: false,
			Dashboard: map[string]any{
				"uid": d.ID, "title": d.Title, "schemaVersion": 39, "panels": panels,
			},
		},
		Alerts: rules,
	}, nil
}

func timeSeries(id int, title, datasourceUID, expr string) map[string]any {
	source := map[string]string{"type": "prometheus", "uid": datasourceUID}
	return map[string]any{
		"id": id, "title": title, "type": "timeseries", "datasource": source,
		"gridPos": map[string]int{"x": 0, "y": (id - 1) * 8, "w": 24, "h": 8},
		"targets": []map[string]any{{
			"refId": "A", "datasource": source, "expr": expr, "range": true,
		}},
	}
}

func thresholdRule(target Target, dashboardID string, panelID int, alert monitoring.Alert, expr string) Rule {
	operator := "gt"
	if alert.Comparison == monitoring.Below {
		operator = "lt"
	}
	// A returns one current value per series. B tests each value independently,
	// preserving the series labels on the resulting alert instances.
	source := Query{
		RefID: "A", DatasourceUID: target.PrometheusUID,
		RelativeTimeRange: map[string]int64{"from": 600, "to": 0},
		Model: map[string]any{
			"refId": "A", "expr": expr, "instant": true, "range": false,
			"datasource": map[string]string{"type": "prometheus", "uid": target.PrometheusUID},
		},
	}
	threshold := Query{
		RefID: "B", DatasourceUID: "__expr__",
		RelativeTimeRange: map[string]int64{"from": 0, "to": 0},
		Model: map[string]any{
			"refId": "B", "type": "threshold", "expression": "A",
			"datasource": map[string]string{"type": "__expr__", "uid": "__expr__"},
			"conditions": []map[string]any{{
				"type":      "query",
				"evaluator": map[string]any{"type": operator, "params": []float64{alert.Threshold}},
				"operator":  map[string]string{"type": "and"},
				"query":     map[string][]string{"params": {"B"}},
				"reducer":   map[string]any{"type": "last", "params": []any{}},
			}},
		},
	}
	return Rule{
		UID: alert.ID, Title: alert.Name, FolderUID: target.FolderUID, RuleGroup: dashboardID,
		Condition: "B", Data: []Query{source, threshold},
		For:         fmt.Sprintf("%ds", alert.Duration/time.Second),
		NoDataState: "NoData", ExecErrState: "Error", IsPaused: true,
		Labels: map[string]string{"severity": alert.Severity},
		Annotations: map[string]string{
			"__dashboardUid__": dashboardID,
			"__panelId__":      strconv.Itoa(panelID),
			"summary":          alert.Name,
		},
	}
}

// SuccessRatio returns PromQL for the fraction of eligible events that succeeded.
// Zero or absent traffic yields no data. With traffic, a missing success label on
// the same counter means zero successes. A missing separate counter stays unknown.
func SuccessRatio(s monitoring.SLO) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	good, err := counterIncrease(s.Good, s.Window)
	if err != nil {
		return "", fmt.Errorf("good counter: %w", err)
	}
	total, err := counterIncrease(s.Total, s.Window)
	if err != nil {
		return "", fmt.Errorf("total counter: %w", err)
	}
	if s.Good.Name == s.Total.Name {
		good = "(" + good + " or vector(0))"
	}
	// Without bool, PromQL keeps the positive count as the divisor.
	return good + " / (" + total + " > 0)", nil
}

var (
	counterName  = regexp.MustCompile("^[a-zA-Z_:][a-zA-Z0-9_:]*$")
	counterLabel = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$")
)

func counterIncrease(c monitoring.Counter, window time.Duration) (string, error) {
	if !counterName.MatchString(c.Name) {
		return "", fmt.Errorf("invalid Prometheus metric name %q", c.Name)
	}
	// An explicit name matcher also works for names that are PromQL keywords.
	matchers := []string{"__name__=" + strconv.Quote(c.Name)}
	for _, key := range slices.Sorted(maps.Keys(c.Labels)) {
		if key == "__name__" || !counterLabel.MatchString(key) {
			return "", fmt.Errorf("invalid Prometheus label name %q", key)
		}
		if !utf8.ValidString(c.Labels[key]) {
			return "", fmt.Errorf("invalid UTF-8 in label %q", key)
		}
		// Grafana expands both $name and [[name]] inside quoted values.
		// Prometheus decodes the hex escapes after dashboard interpolation.
		quoted := strconv.Quote(c.Labels[key])
		quoted = strings.ReplaceAll(quoted, "$", `\x24`)
		quoted = strings.ReplaceAll(quoted, "[[", `\x5b\x5b`)
		matchers = append(matchers, key+"="+quoted)
	}
	// Apply increase before summation to account for per-replica counter resets.
	return fmt.Sprintf("sum(increase({%s}[%ds]))", strings.Join(matchers, ","), window/time.Second), nil
}
