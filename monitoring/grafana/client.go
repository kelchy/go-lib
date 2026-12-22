package grafana

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kelchy/go-lib/monitoring"
)

const (
	alertPath   = "/api/v1/provisioning/alert-rules"
	maxResponse = 16 << 20
)

var (
	clientsMu  sync.Mutex
	clients    = make(map[config]*Client)
	errMissing = errors.New("grafana resource not found")
)

type config struct {
	endpoint, token, folder, source, owner string
}

// Option configures a Grafana client at construction.
type Option func(*config)

// WithToken sets a Grafana service account's bearer token.
func WithToken(token string) Option { return func(c *config) { c.token = token } }

// WithFolder selects the destination folder by UID.
func WithFolder(uid string) Option { return func(c *config) { c.folder = uid } }

// WithDataSource selects an existing Prometheus data source by UID.
func WithDataSource(uid string) Option { return func(c *config) { c.source = uid } }

// WithOwner identifies the publisher within a shared folder. Defaults to the folder UID.
func WithOwner(owner string) Option { return func(c *config) { c.owner = owner } }

// Client serializes operations on a Grafana destination. Identical options
// share one client, including its shutdown lifetime.
type Client struct {
	cfg    *config
	http   *http.Client
	mu     sync.Mutex
	closed bool
}

// New returns the shared client for the endpoint and options.
func New(endpoint string, opts ...Option) (*Client, error) {
	return NewWithOptions(context.Background(), endpoint, opts...)
}

// NewContext is New with a caller-supplied context.
func NewContext(ctx context.Context, endpoint string, opts ...Option) (*Client, error) {
	return NewWithOptions(ctx, endpoint, opts...)
}

// NewWithOptions validates the target locally. Supply WithToken, WithFolder
// and WithDataSource. HTTP is allowed only on a literal loopback IP.
func NewWithOptions(ctx context.Context, endpoint string, opts ...Option) (*Client, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("expected a Grafana base URL without credentials, query or fragment")
	}
	localHTTP := u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !localHTTP {
		return nil, errors.New("grafana requires HTTPS outside loopback")
	}
	cfg := config{endpoint: strings.TrimRight(u.String(), "/")}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("nil Grafana option")
		}
		opt(&cfg)
	}
	if cfg.owner == "" {
		cfg.owner = cfg.folder
	}
	if strings.TrimSpace(cfg.token) == "" || strings.ContainsAny(cfg.token, " \t\r\n") ||
		!uid.MatchString(cfg.folder) || !uid.MatchString(cfg.source) || !uid.MatchString(cfg.owner) {
		return nil, errors.New("grafana requires a token and valid folder, data source and owner IDs")
	}

	clientsMu.Lock()
	defer clientsMu.Unlock()
	if c := clients[cfg]; c != nil {
		return c, nil
	}
	// Never forward a service account token to a redirect destination.
	c := &Client{cfg: &cfg, http: &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	clients[cfg] = c
	return c, nil
}

// Shutdown retires this client after its current operation. A later New
// can construct a fresh client even if old callers repeat Shutdown.
func (c *Client) Shutdown(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		clientsMu.Lock()
		delete(clients, *c.cfg)
		clientsMu.Unlock()
		c.closed = true
	}
	return nil
}

// Retain complete server documents on edit to preserve notification settings
// and fields that are not part of the public Rule definition.
type document = map[string]any

func (c *Client) request(ctx context.Context, method, path string, input any) (document, error) {
	if c.closed {
		return nil, errors.New("grafana client is shut down")
	}
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.endpoint+path, body)
	if err != nil {
		return nil, errors.New("invalid Grafana request")
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("grafana %s %s transport failed", method, path)
	}
	defer func() { _ = resp.Body.Close() }()
	if method == http.MethodGet && resp.StatusCode == http.StatusNotFound {
		return nil, errMissing
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("grafana %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	if method != http.MethodGet {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	var result document
	if err != nil || len(b) > maxResponse || json.Unmarshal(b, &result) != nil || result == nil {
		return nil, fmt.Errorf("invalid Grafana response for %s", path)
	}
	return result, nil
}

// Render and GET both supply JSON-safe objects. Normalize typed slices and
// maps to the same representation used for decoded server responses.
func asDocument(v any) document {
	b, _ := json.Marshal(v)
	var result document
	_ = json.Unmarshal(b, &result)
	return result
}

func (c *Client) dashboard(ctx context.Context, id string) (document, error) {
	result, err := c.request(ctx, http.MethodGet, "/api/dashboards/uid/"+id, nil)
	if err != nil {
		return nil, err
	}
	current, _ := result["dashboard"].(document)
	meta, _ := result["meta"].(document)
	tags, _ := current["tags"].([]any)
	owner := ""
	for _, raw := range tags {
		tag, _ := raw.(string)
		if value, ok := strings.CutPrefix(tag, "go-lib:monitoring:"); ok {
			if owner != "" || value == "" {
				return nil, fmt.Errorf("dashboard %s has ambiguous ownership tags", id)
			}
			owner = value
		}
	}
	if current["uid"] != id || meta["folderUid"] != c.cfg.folder || owner != c.cfg.owner {
		return nil, fmt.Errorf("dashboard %s has a different identity, folder or owner", id)
	}
	return current, nil
}

func (c *Client) alert(ctx context.Context, id string) (document, error) {
	if !uid.MatchString(id) {
		return nil, errors.New("invalid alert UID")
	}
	rule, err := c.request(ctx, http.MethodGet, alertPath+"/"+id, nil)
	if err != nil {
		return nil, err
	}
	labels, _ := rule["labels"].(document)
	annotations, _ := rule["annotations"].(document)
	group, _ := rule["ruleGroup"].(string)
	if rule["uid"] != id || rule["folderUID"] != c.cfg.folder || labels["go_lib_owner"] != c.cfg.owner ||
		group == "" || annotations["__dashboardUid__"] != group {
		return nil, fmt.Errorf("alert %s has a different identity, folder, dashboard or owner", id)
	}
	if _, ok := rule["isPaused"].(bool); !ok {
		return nil, fmt.Errorf("alert %s has no pause state", id)
	}
	if p := rule["provenance"]; p != nil && p != "api" {
		return nil, fmt.Errorf("alert %s is managed outside the API", id)
	}
	return rule, nil
}

// Apply checks the dashboard and all alert owners before writing. New
// alerts start paused. A retry resumes after any successful writes.
func (c *Client) Apply(ctx context.Context, d monitoring.Dashboard, queries map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	bundle, err := Render(d, Target{FolderUID: c.cfg.folder, PrometheusUID: c.cfg.source, Queries: queries})
	if err != nil {
		return err
	}
	current, err := c.dashboard(ctx, d.ID)
	if err != nil && !errors.Is(err, errMissing) {
		return err
	}
	existing := make([]document, len(bundle.Alerts))
	for i, rule := range bundle.Alerts {
		live, err := c.alert(ctx, rule.UID)
		if errors.Is(err, errMissing) {
			continue
		}
		if err != nil {
			return err
		}
		if live["ruleGroup"] != d.ID {
			return fmt.Errorf("alert %s belongs to another dashboard", rule.UID)
		}
		// Replacing the query model would discard a custom recovery threshold.
		if _, err := thresholdEvaluator(live); err != nil {
			return fmt.Errorf("alert %s: %w", rule.UID, err)
		}
		existing[i] = live
	}
	bundle.Dashboard.Dashboard["tags"] = []string{"go-lib:monitoring:" + c.cfg.owner}
	if current != nil {
		bundle.Dashboard.Dashboard["tags"] = current["tags"]
	}
	if err := c.publishDashboard(ctx, bundle.Dashboard, current); err != nil {
		return err
	}
	for i, rule := range bundle.Alerts {
		rule.Labels["go_lib_owner"] = c.cfg.owner
		want := asDocument(rule)
		if live := existing[i]; live != nil {
			want["isPaused"] = live["isPaused"]
			// The operator can add labels and annotations for routing or runbooks.
			for _, field := range []string{"labels", "annotations"} {
				merged := maps.Clone(live[field].(document))
				maps.Copy(merged, want[field].(document))
				want[field] = merged
			}
		}
		if err := c.publishAlert(ctx, rule.UID, existing[i], want); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) publishDashboard(ctx context.Context, request DashboardRequest, live document) error {
	want := asDocument(request.Dashboard)
	if matches(live, want) {
		return nil
	}
	id := want["uid"].(string)
	if live != nil {
		version, ok := live["version"].(float64)
		if !ok || version < 1 {
			return fmt.Errorf("missing version for dashboard %s", id)
		}
		// Grafana checks this version when overwrite is false.
		request.Dashboard["version"] = version
	}
	if _, err := c.request(ctx, http.MethodPost, "/api/dashboards/db", request); err != nil {
		return err
	}
	stored, err := c.dashboard(ctx, id)
	if err != nil {
		return err
	}
	if !matches(stored, want) {
		return fmt.Errorf("dashboard %s readback differs from its definition", id)
	}
	return nil
}

// Grafana adds defaults to query models. Check every authored field and
// preserve array order, including panel and expression counts.
func matches(got, want any) bool {
	switch expected := want.(type) {
	case document:
		actual, ok := got.(document)
		if !ok {
			return false
		}
		for k, v := range expected {
			field, found := actual[k]
			if !found || !matches(field, v) {
				return false
			}
		}
		return true
	case []any:
		actual, ok := got.([]any)
		return ok && slices.EqualFunc(actual, expected, matches)
	default:
		return reflect.DeepEqual(got, want)
	}
}

// Grafana returns Prometheus durations such as 1d1h, 1w or 1y. Convert the
// leading calendar unit into hours before parsing the rest and checking overflow.
func parsePending(s string) (time.Duration, error) {
	for _, unit := range []struct {
		name  string
		hours uint64
	}{{"y", 365 * 24}, {"w", 7 * 24}, {"d", 24}} {
		if digits, rest, found := strings.Cut(s, unit.name); found {
			n, err := strconv.ParseUint(digits, 10, 32)
			if err != nil {
				return 0, err
			}
			s = fmt.Sprintf("%dh%s", n*unit.hours, rest)
			break
		}
	}
	return time.ParseDuration(s)
}

func ruleMatches(live, want document) bool {
	// Grafana may return "2m" for "120s". Normalize only the pending period.
	a, _ := live["for"].(string)
	b, _ := want["for"].(string)
	if a != b {
		actual, errA := parsePending(a)
		expected, errB := parsePending(b)
		if errA != nil || errB != nil || actual != expected {
			return false
		}
		live = maps.Clone(live)
		live["for"] = b
	}
	return matches(live, want)
}

func (c *Client) publishAlert(ctx context.Context, id string, live, want document) error {
	method, path := http.MethodPost, alertPath
	if live != nil {
		if ruleMatches(live, want) {
			return nil
		}
		method, path = http.MethodPut, alertPath+"/"+id
		// Grafana provisioning PUT has no conditional-write parameter. Reject
		// changes since preflight and serialize publishers outside this process.
		current, err := c.alert(ctx, id)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, live) {
			return fmt.Errorf("alert %s changed since it was read", id)
		}
		maps.Copy(current, want)
		for _, key := range []string{"id", "orgID", "updated", "provenance", "status"} {
			delete(current, key)
		}
		want = current
	}
	if _, err := c.request(ctx, method, path, want); err != nil {
		return err
	}
	stored, err := c.alert(ctx, id)
	if err != nil {
		return err
	}
	if !ruleMatches(stored, want) {
		return fmt.Errorf("alert %s readback differs from its definition", id)
	}
	return nil
}

// GetAlert reads a managed rule in this client's folder.
func (c *Client) GetAlert(ctx context.Context, id string) (Rule, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, err := c.alert(ctx, id)
	if err != nil {
		return Rule{}, err
	}
	b, _ := json.Marshal(current)
	var rule Rule
	if err := json.Unmarshal(b, &rule); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

// UpdateThreshold changes just the firing value of a single threshold rule.
func (c *Client) UpdateThreshold(ctx context.Context, id string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return errors.New("threshold must be finite")
	}
	return c.edit(ctx, id, func(rule document) error {
		evaluator, err := thresholdEvaluator(rule)
		if err != nil {
			return err
		}
		evaluator["params"] = []any{value}
		return nil
	})
}

func thresholdEvaluator(rule document) (document, error) {
	data, _ := rule["data"].([]any)
	ref, _ := rule["condition"].(string)
	var evaluator document
	for _, item := range data {
		query, _ := item.(document)
		if ref == "" || query["refId"] != ref {
			continue
		}
		model, _ := query["model"].(document)
		conditions, _ := model["conditions"].([]any)
		if evaluator != nil || model["type"] != "threshold" || len(conditions) != 1 {
			return nil, errors.New("expected one threshold expression")
		}
		condition, _ := conditions[0].(document)
		evaluator, _ = condition["evaluator"].(document)
		params, _ := evaluator["params"].([]any)
		if len(params) != 1 || (evaluator["type"] != "gt" && evaluator["type"] != "lt") {
			return nil, errors.New("expected a single above or below threshold")
		}
		if _, ok := params[0].(float64); !ok || condition["unloadEvaluator"] != nil {
			return nil, errors.New("expected a numeric threshold without a recovery override")
		}
	}
	if evaluator == nil {
		return nil, errors.New("missing alert threshold")
	}
	return evaluator, nil
}

// PauseAlert suspends evaluation without changing the rule's routing.
func (c *Client) PauseAlert(ctx context.Context, id string) error {
	return c.edit(ctx, id, func(rule document) error {
		rule["isPaused"] = true
		return nil
	})
}

// ResumeAlert enables evaluation of a managed rule.
func (c *Client) ResumeAlert(ctx context.Context, id string) error {
	return c.edit(ctx, id, func(rule document) error {
		rule["isPaused"] = false
		return nil
	})
}

func (c *Client) edit(ctx context.Context, id string, change func(document) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, err := c.alert(ctx, id)
	if err != nil {
		return err
	}
	desired := asDocument(current)
	if err := change(desired); err != nil {
		return err
	}
	return c.publishAlert(ctx, id, current, desired)
}
