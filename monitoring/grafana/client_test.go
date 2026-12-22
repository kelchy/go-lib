package grafana

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/monitoring"
)

func testOptions() []Option {
	return []Option{WithToken("test-token"), WithFolder("ops"), WithDataSource("metrics")}
}

func testClient(t *testing.T, endpoint string, opts ...Option) *Client {
	t.Helper()
	client, err := NewWithOptions(t.Context(), endpoint, append(testOptions(), opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	return client
}

func TestClientLifecycle(t *testing.T) {
	ctx := t.Context()
	endpoint := "http://127.0.0.1:1/grafana"
	client, err := New(endpoint, testOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	same, err := NewContext(ctx, endpoint+"/", testOptions()...)
	if err != nil || same != client {
		t.Fatalf("expected the same client for equivalent endpoints, got %p and %p, %v", client, same, err)
	}

	for _, opt := range []Option{WithToken("other"), WithFolder("other"), WithDataSource("other"), WithOwner("other")} {
		if testClient(t, endpoint, opt) == client {
			t.Fatal("different credentials or targets shared a client")
		}
	}
	if err := client.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if testClient(t, endpoint) == client {
		t.Fatal("Shutdown left a closed client in the cache")
	}
	if err := client.PauseAlert(ctx, "backlog"); err == nil {
		t.Fatal("closed client accepted an edit")
	}
}

func TestConcurrentNew(t *testing.T) {
	const endpoint = "https://example.org/concurrent"
	clients := make(chan *Client, 12)
	for range cap(clients) {
		go func() {
			client, err := New(endpoint, testOptions()...)
			if err != nil {
				t.Error(err)
			}
			clients <- client
		}()
	}
	first := <-clients
	for range cap(clients) - 1 {
		if <-clients != first {
			t.Error("concurrent callers received different clients")
		}
	}
	if first != nil {
		_ = first.Shutdown(t.Context())
	}
}

func TestClientRejectsInvalidConfiguration(t *testing.T) {
	for _, endpoint := range []string{
		"", "%", "http://example.org", "ftp://example.org", "https://",
		"https://some-secret@example.org", "https://example.org/?token=some-secret", "https://example.org/#some-secret",
	} {
		if _, err := New(endpoint, testOptions()...); err == nil || strings.Contains(err.Error(), "some-secret") {
			t.Errorf("expected an error without endpoint credentials, got %v", err)
		}
	}
	for _, opts := range [][]Option{
		nil,
		{nil},
		{WithToken("test-token"), WithFolder("ops")},
		{WithToken("test-token"), WithDataSource("metrics")},
		{WithFolder("ops"), WithDataSource("metrics")},
		append(testOptions(), WithToken("injected\r\nheader")),
		append(testOptions(), WithDataSource("../metrics")),
		append(testOptions(), WithFolder(" ")),
	} {
		if _, err := New("https://example.org", opts...); err == nil {
			t.Error("accepted incomplete or invalid configuration")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewContext(ctx, "https://example.org", testOptions()...); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

const (
	dashboardPath = "/api/dashboards/uid/shipping"
	savePath      = "/api/dashboards/db"
	rulesPath     = "/api/v1/provisioning/alert-rules"
	rulePath      = rulesPath + "/backlog"
)

// Keep the received JSON as Grafana would. Tests can then simulate edits by
// another writer, including fields the client's public Rule does not expose.
type grafanaServer struct {
	t         *testing.T
	mu        sync.Mutex
	dashboard map[string]any
	rule      map[string]any
	folder    string
	saves     []string
	fail      string
	before    func(string)
}

func (g *grafanaServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		g.t.Error("unexpected authorization")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	request := r.Method + " " + r.URL.Path
	if g.before != nil {
		g.before(request)
	}
	if g.fail == request {
		http.Error(w, "private failure details", http.StatusForbidden)
		return
	}
	var body map[string]any
	if r.Method != http.MethodGet {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			g.t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		g.saves = append(g.saves, request)
	}
	var response any
	switch request {
	case "GET " + dashboardPath:
		if g.dashboard == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		response = map[string]any{"dashboard": g.dashboard, "meta": map[string]string{"folderUid": g.folder}}
	case "POST " + savePath:
		if body["folderUid"] != "ops" || body["overwrite"] != false {
			g.t.Errorf("unexpected dashboard destination or overwrite setting: %v", body)
		}
		dashboard := body["dashboard"].(map[string]any)
		version, _ := g.dashboard["version"].(float64)
		if g.dashboard != nil && dashboard["version"] != version {
			g.t.Error("missing optimistic version on update")
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		dashboard["version"] = version + 1
		dashboard["id"] = 27
		g.dashboard, g.folder = dashboard, "ops"
		response = map[string]string{"status": "success"}
	case "GET " + rulePath:
		if g.rule == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		response = g.rule
	case "POST " + rulesPath, "PUT " + rulePath:
		if (r.Method == http.MethodPost) != (g.rule == nil) {
			g.t.Error("create/update mismatch")
		}
		if body["for"] == "300s" {
			body["for"] = "5m"
		}
		body["provenance"] = "api"
		body["id"] = 72
		g.rule = body
		response = body
	default:
		g.t.Errorf("unexpected request %q", request)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		g.t.Error(err)
	}
}

func (g *grafanaServer) checkWrites(want ...string) {
	g.t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !reflect.DeepEqual(g.saves, want) {
		g.t.Fatalf("writes %v, want %v", g.saves, want)
	}
	g.saves = nil
}

func publishFixture(t *testing.T) (*grafanaServer, *Client, monitoring.Dashboard, map[string]string) {
	t.Helper()
	g := &grafanaServer{t: t}
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	client := testClient(t, server.URL)
	dashboard, err := monitoring.New("shipping",
		monitoring.WithPanel(monitoring.Panel{Title: "Queue depth", Signal: "queue"}),
		monitoring.WithAlert(monitoring.Alert{
			ID: "backlog", Name: "Growing backlog", Duration: 5 * time.Minute,
			Comparison: monitoring.Above, Threshold: 100, Severity: "warning",
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	queries := map[string]string{"queue": "sum(queue_depth)"}
	if err := client.Apply(t.Context(), dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("POST "+savePath, "POST "+rulesPath)
	return g, client, dashboard, queries
}

func TestApply(t *testing.T) {
	g, client, dashboard, queries := publishFixture(t)
	ctx := t.Context()
	if err := client.Apply(ctx, dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites()
	rule, err := client.GetAlert(ctx, "backlog")
	if err != nil || !rule.IsPaused || rule.UID != "backlog" || rule.Labels["go_lib_owner"] != "ops" {
		t.Fatalf("initial alert: %+v, %v", rule, err)
	}
	if err := client.ResumeAlert(ctx, "backlog"); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("PUT " + rulePath)
	queries["queue"] = "max(queue_depth)"
	if err := client.Apply(ctx, dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("POST "+savePath, "PUT "+rulePath)
	rule, err = client.GetAlert(ctx, "backlog")
	if err != nil || rule.IsPaused || rule.Data[0].Model["expr"] != queries["queue"] {
		t.Fatalf("changed query or active state was lost: %+v, %v", rule, err)
	}
	if err := client.Apply(ctx, dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites()
}

func TestAlertEdits(t *testing.T) {
	g, client, _, _ := publishFixture(t)
	ctx := t.Context()
	route := map[string]any{"receiver": "on-call"}
	g.mu.Lock()
	g.rule["notification_settings"] = route
	g.mu.Unlock()
	if err := client.UpdateThreshold(ctx, "backlog", 0); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("PUT " + rulePath)
	if err := client.UpdateThreshold(ctx, "backlog", 0); err != nil {
		t.Fatal(err)
	}
	if err := client.PauseAlert(ctx, "backlog"); err != nil {
		t.Fatal(err)
	}
	g.checkWrites()
	if err := client.ResumeAlert(ctx, "backlog"); err != nil {
		t.Fatal(err)
	}
	if err := client.PauseAlert(ctx, "backlog"); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("PUT "+rulePath, "PUT "+rulePath)
	rule, err := client.GetAlert(ctx, "backlog")
	if err != nil || !rule.IsPaused {
		t.Fatalf("paused rule: %+v, %v", rule, err)
	}
	condition := rule.Data[1].Model["conditions"].([]any)[0].(map[string]any)
	evaluator := condition["evaluator"].(map[string]any)
	if evaluator["type"] != "gt" || evaluator["params"].([]any)[0] != float64(0) {
		t.Fatalf("unexpected evaluator %v", evaluator)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !reflect.DeepEqual(g.rule["notification_settings"], route) {
		t.Fatal("alert edit changed notification routing")
	}
}

func TestApplyPreservesOperatorSettings(t *testing.T) {
	g, client, dashboard, queries := publishFixture(t)
	tags := []any{"ops", "go-lib:monitoring:ops"}
	route := document{"receiver": "operations"}
	g.mu.Lock()
	g.dashboard["tags"] = tags
	g.rule["notification_settings"] = route
	g.rule["labels"].(document)["team"] = "ops"
	g.mu.Unlock()
	queries["queue"] = "avg(queue_depth)"
	if err := client.Apply(t.Context(), dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("POST "+savePath, "PUT "+rulePath)
	g.mu.Lock()
	defer g.mu.Unlock()
	if !reflect.DeepEqual(g.dashboard["tags"], tags) || !reflect.DeepEqual(g.rule["notification_settings"], route) ||
		g.rule["labels"].(document)["team"] != "ops" {
		t.Fatal("publication changed operator settings")
	}
}

func TestUnownedResourcesPreventAllWrites(t *testing.T) {
	for name, edit := range map[string]func(*grafanaServer){
		"conflicting tags": func(g *grafanaServer) {
			g.dashboard["tags"] = []any{"go-lib:monitoring:ops", "go-lib:monitoring:someone-else"}
		},
		"recovery override": func(g *grafanaServer) {
			model := g.rule["data"].([]any)[1].(document)["model"].(document)
			model["conditions"].([]any)[0].(document)["unloadEvaluator"] = document{"type": "lt", "params": []int{5}}
		},
		"dashboard tag":         func(g *grafanaServer) { delete(g.dashboard, "tags") },
		"dashboard folder":      func(g *grafanaServer) { g.folder = "foreign" },
		"alert owner":           func(g *grafanaServer) { g.rule["labels"] = map[string]string{"go_lib_owner": "foreign"} },
		"alert folder":          func(g *grafanaServer) { g.rule["folderUID"] = "foreign" },
		"alert UID":             func(g *grafanaServer) { g.rule["uid"] = "foreign" },
		"alert group":           func(g *grafanaServer) { g.rule["ruleGroup"] = "foreign" },
		"missing pause state":   func(g *grafanaServer) { delete(g.rule, "isPaused") },
		"external provisioning": func(g *grafanaServer) { g.rule["provenance"] = "file" },
		"another dashboard": func(g *grafanaServer) {
			g.rule["ruleGroup"] = "other"
			g.rule["annotations"].(document)["__dashboardUid__"] = "other"
		},
		"missing version": func(g *grafanaServer) { delete(g.dashboard, "version") },
	} {
		t.Run(name, func(t *testing.T) {
			g, client, dashboard, queries := publishFixture(t)
			g.mu.Lock()
			edit(g)
			g.mu.Unlock()
			dashboard.Title = "Replacement"
			if err := client.Apply(t.Context(), dashboard, queries); err == nil {
				t.Fatal("accepted a conflicting resource")
			}
			g.checkWrites()
		})
	}
}

func TestReadbackAndConcurrentEdits(t *testing.T) {
	// A dashboard save is followed by a verification GET. Alert updates
	// also check the original rule again immediately before PUT.
	for _, tc := range []struct {
		name, path string
		read       int
		change     func(*grafanaServer)
		writes     []string
	}{
		{"dashboard read failed", dashboardPath, 2, func(g *grafanaServer) { g.fail = "GET " + dashboardPath }, []string{"POST " + savePath}},
		{"dashboard mismatch", dashboardPath, 2, func(g *grafanaServer) { g.dashboard["panels"] = []any{nil} }, []string{"POST " + savePath}},
		{"rule reread failed", rulePath, 2, func(g *grafanaServer) { g.fail = "GET " + rulePath }, nil},
		{"concurrent rule edit", rulePath, 2, func(g *grafanaServer) { g.rule["title"] = "edited" }, nil},
		{"rule readback failed", rulePath, 3, func(g *grafanaServer) { g.fail = "GET " + rulePath }, []string{"PUT " + rulePath}},
		{"rule mismatch", rulePath, 3, func(g *grafanaServer) { g.rule["for"] = "30s" }, []string{"PUT " + rulePath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, client, dashboard, queries := publishFixture(t)
			g.mu.Lock()
			reads := 0
			g.before = func(request string) {
				if request == "GET "+tc.path {
					reads++
					if reads == tc.read {
						tc.change(g)
					}
				}
			}
			g.mu.Unlock()
			if tc.path == dashboardPath {
				dashboard.Title = "Updated"
			} else {
				dashboard.Panels[0].Alert.Threshold++
			}
			if err := client.Apply(t.Context(), dashboard, queries); err == nil {
				t.Fatal("accepted stale or unverified state")
			}
			g.checkWrites(tc.writes...)
		})
	}
}

func TestGrafanaPendingPeriods(t *testing.T) {
	for stored, authored := range map[string]string{
		"1h": "3600s", "1d": "86400s", "1d1h": "90000s", "1w": "604800s", "1y": "31536000s",
	} {
		if !ruleMatches(document{"for": stored}, document{"for": authored}) {
			t.Errorf("Grafana's %s should match %s", stored, authored)
		}
	}
	for _, stored := range []string{"oops", "1dfoo", "88888888888888888888888888d", "1d1s", "0d"} {
		if ruleMatches(document{"for": stored}, document{"for": "86400s"}) {
			t.Errorf("accepted %s as one day", stored)
		}
	}
}

func TestUnsupportedThresholds(t *testing.T) {
	for name, change := range map[string]func(document){
		"wrong expression": func(model document) { model["type"] = "math" },
		"no comparison":    func(model document) { model["conditions"] = []any{document{}} },
		"recovery override": func(model document) {
			model["conditions"].([]any)[0].(document)["unloadEvaluator"] = document{"type": "lt", "params": []int{5}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, client, _, _ := publishFixture(t)
			g.mu.Lock()
			change(g.rule["data"].([]any)[1].(document)["model"].(document))
			g.mu.Unlock()
			if err := client.UpdateThreshold(t.Context(), "backlog", 1); err == nil {
				t.Fatal("rewrote an unsupported evaluator")
			}
			g.checkWrites()
		})
	}
	g, client, _, _ := publishFixture(t)
	g.mu.Lock()
	g.rule["data"] = "invalid"
	g.mu.Unlock()
	if _, err := client.GetAlert(t.Context(), "backlog"); err == nil {
		t.Fatal("accepted malformed query list")
	}
	if err := client.UpdateThreshold(t.Context(), "backlog", 1); err == nil {
		t.Fatal("edited a missing threshold")
	}
	g.checkWrites()
}

func TestHTTPFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/grafana" + rulePath:
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "/grafana" + rulesPath + "/malformed":
			http.Error(w, "sensitive data", http.StatusOK)
		default:
			t.Errorf("unexpected request or followed redirect: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	client := testClient(t, server.URL+"/grafana")
	for _, id := range []string{"backlog", "malformed"} {
		if _, err := client.GetAlert(t.Context(), id); err == nil || strings.Contains(err.Error(), "sensitive data") {
			t.Fatalf("%s: expected sanitized error, got %v", id, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.GetAlert(ctx, "backlog"); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	server.Close()
	if _, err := client.GetAlert(t.Context(), "backlog"); err == nil || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("expected safe transport error, got %v", err)
	}
	if _, err := client.request(t.Context(), http.MethodPost, savePath, math.Inf(1)); err == nil {
		t.Fatal("accepted an invalid JSON value")
	}
	if _, err := client.request(t.Context(), "invalid method", savePath, nil); err == nil {
		t.Fatal("accepted an invalid HTTP method")
	}
}

func TestClientFailures(t *testing.T) {
	g, client, dashboard, queries := publishFixture(t)
	ctx := t.Context()
	if err := client.Apply(ctx, dashboard, nil); err == nil {
		t.Fatal("expected missing query to fail before publication")
	}
	if err := client.UpdateThreshold(ctx, "backlog", math.NaN()); err == nil {
		t.Fatal("accepted NaN threshold")
	}
	if _, err := client.GetAlert(ctx, "../x"); err == nil {
		t.Fatal("accepted path in UID")
	}
	g.checkWrites()
	for _, failure := range []string{"GET " + dashboardPath, "GET " + rulePath, "POST " + savePath, "PUT " + rulePath} {
		g.mu.Lock()
		g.fail = failure
		g.mu.Unlock()
		queries["queue"] = "max(queue_depth)"
		err := client.Apply(ctx, dashboard, queries)
		if err == nil || strings.Contains(err.Error(), "private failure details") || strings.Contains(err.Error(), "test-token") {
			t.Fatalf("%s: expected sanitized error, got %v", failure, err)
		}
	}
	g.mu.Lock()
	g.fail = ""
	g.mu.Unlock()
	if err := client.Apply(ctx, dashboard, queries); err != nil {
		t.Fatal(err)
	}
	g.checkWrites("POST "+savePath, "PUT "+rulePath)
}
