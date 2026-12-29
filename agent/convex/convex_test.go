package agentconvex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/convex"
)

// fakeConvex mirrors template/agentMemory.ts semantics in memory.
type fakeConvex struct {
	sessions map[string][]storedMessage
	loadErr  error
	saveErr  error
	status   string // forced save status when non-empty
	calls    []string
}

func newFake() *fakeConvex { return &fakeConvex{sessions: map[string][]storedMessage{}} }

func (f *fakeConvex) QueryInto(_ context.Context, path string, args convex.Args, out interface{}) error {
	f.calls = append(f.calls, "query "+path)
	if f.loadErr != nil {
		return f.loadErr
	}
	rows := f.sessions[args["sessionId"].(string)]
	raw, _ := json.Marshal(rows)
	if rows == nil {
		raw = []byte("[]")
	}
	return json.Unmarshal(raw, out)
}

func (f *fakeConvex) MutationInto(_ context.Context, path string, args convex.Args, out interface{}, _ ...convex.MutationOptions) error {
	f.calls = append(f.calls, "mutation "+path)
	if f.saveErr != nil {
		return f.saveErr
	}
	sessionID := args["sessionId"].(string)
	rows := f.sessions[sessionID]
	var incoming []storedMessage
	raw, _ := json.Marshal(args["messages"])
	_ = json.Unmarshal(raw, &incoming)
	result := saveResult{Status: "ok"}
	switch args["mode"] {
	case "replace":
		expectedCount, _ := args["expectedCount"].(int)
		expectedLast, _ := args["expectedLastHash"].(string)
		if len(rows) != expectedCount || lastHash(hashesOf(rows)) != expectedLast {
			result = saveResult{Status: "conflict", Count: len(rows)}
			break
		}
		rows = incoming
		result.Count = len(rows)
	case "append":
		stored := map[string]bool{}
		for _, row := range rows {
			stored[row.Hash] = true
		}
		for _, message := range incoming {
			if !stored[message.Hash] {
				rows = append(rows, message)
				stored[message.Hash] = true
			}
		}
		result.Count = len(rows)
	}
	if f.status != "" {
		result.Status = f.status
	}
	f.sessions[sessionID] = rows
	raw, _ = json.Marshal(result)
	return json.Unmarshal(raw, out)
}

func hashesOf(rows []storedMessage) []string {
	hashes := make([]string, len(rows))
	for i, row := range rows {
		hashes[i] = row.Hash
	}
	return hashes
}

func memoryWith(fake *fakeConvex) *Memory {
	m := FromEnv(WithLogger("empty"))
	m.client = fake
	return m
}

func msg(role agent.Role, content string) agent.Message {
	return agent.Message{Role: role, Content: content}
}

func TestSaveLoadRoundTripAcrossInstances(t *testing.T) {
	fake := newFake()
	a := memoryWith(fake)
	b := memoryWith(fake)

	history := []agent.Message{
		msg(agent.RoleUser, "hi"),
		{Role: agent.RoleAssistant, Content: "", ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "current_time", Arguments: json.RawMessage(`{}`)},
		}},
		{Role: agent.RoleTool, ToolCallID: "1", Content: "noon"},
		msg(agent.RoleAssistant, "it is noon"),
	}
	if err := a.Save(context.Background(), "s1", history); err != nil {
		t.Fatal(err)
	}
	loaded, err := b.Load(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != len(history) || loaded[0].Content != "hi" ||
		loaded[1].ToolCalls[0].Name != "current_time" || loaded[3].Content != "it is noon" {
		t.Fatalf("loaded %+v", loaded)
	}

	// Extension sends only the tail and appends.
	history = append(history, msg(agent.RoleUser, "thanks"), msg(agent.RoleAssistant, "any time"))
	if err := b.Save(context.Background(), "s1", history); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s1"]) != 6 {
		t.Fatalf("stored %d rows", len(fake.sessions["s1"]))
	}

	// Nil ctx is part of the API contract.
	if _, err := b.Load(nil, "s1"); err != nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal(err)
	}
	if err := b.Save(nil, "s1", history); err != nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal(err)
	}
	// Unknown session loads empty.
	empty, err := a.Load(context.Background(), "nope")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty load %v %v", empty, err)
	}
}

func TestConcurrentAppendKeepsBothTurns(t *testing.T) {
	fake := newFake()
	a, b := memoryWith(fake), memoryWith(fake)
	base := []agent.Message{msg(agent.RoleUser, "hi"), msg(agent.RoleAssistant, "hello")}
	if err := a.Save(context.Background(), "s", base); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	// Both instances extend the same loaded history concurrently.
	if err := a.Save(context.Background(), "s", append(append([]agent.Message{}, base...),
		msg(agent.RoleUser, "from a"), msg(agent.RoleAssistant, "a reply"))); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(context.Background(), "s", append(append([]agent.Message{}, base...),
		msg(agent.RoleUser, "from b"), msg(agent.RoleAssistant, "b reply"))); err != nil {
		t.Fatal(err)
	}
	loaded, err := a.Load(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 6 {
		t.Fatalf("want both turns kept, got %d: %+v", len(loaded), loaded)
	}
	contents := map[string]bool{}
	for _, m := range loaded {
		contents[m.Content] = true
	}
	for _, want := range []string{"from a", "a reply", "from b", "b reply"} {
		if !contents[want] {
			t.Fatalf("missing %q in %+v", want, loaded)
		}
	}
}

// Regression: after two instances extend the same base, the second
// tail is hash-chained from that base, not from the first tail.
// Re-encoding the full stored history from scratch would give it new
// hashes and duplicate it; a no-snapshot Save must reconcile first.
func TestConcurrentAppendRetryAndNoLoadSaveNoDuplicates(t *testing.T) {
	fake := newFake()
	a, b := memoryWith(fake), memoryWith(fake)
	base := []agent.Message{msg(agent.RoleUser, "hi"), msg(agent.RoleAssistant, "hello")}
	if err := a.Save(context.Background(), "s", base); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	aHistory := append(append([]agent.Message{}, base...),
		msg(agent.RoleUser, "from a"), msg(agent.RoleAssistant, "a reply"))
	bHistory := append(append([]agent.Message{}, base...),
		msg(agent.RoleUser, "from b"), msg(agent.RoleAssistant, "b reply"))
	if err := a.Save(context.Background(), "s", aHistory); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(context.Background(), "s", bHistory); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s"]) != 6 {
		t.Fatalf("stored %d rows, want 6", len(fake.sessions["s"]))
	}

	// Retry after a successful Save: the snapshot was forgotten, so
	// this takes the reconcile path and must insert nothing.
	if err := b.Save(context.Background(), "s", bHistory); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(context.Background(), "s", aHistory); err != nil {
		t.Fatal(err)
	}
	// No-Load Save of the full stored history, from a fresh instance.
	full, err := memoryWith(fake).Load(context.Background(), "s")
	if err != nil {
		t.Fatal(err)
	}
	if err := memoryWith(fake).Save(context.Background(), "s", full); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s"]) != 6 {
		t.Fatalf("retry/no-load save duplicated: %d rows", len(fake.sessions["s"]))
	}

	// A no-snapshot Save still appends genuinely new messages,
	// counting identical repeats: one more "from b" is new, the
	// stored one is not duplicated.
	withRepeat := append(append([]agent.Message{}, full...), msg(agent.RoleUser, "from b"))
	if err := memoryWith(fake).Save(context.Background(), "s", withRepeat); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s"]) != 7 {
		t.Fatalf("stored %d rows, want 7", len(fake.sessions["s"]))
	}

	// Reconcile surfaces a load failure instead of appending blind.
	fake.loadErr = errors.New("boom")
	if err := memoryWith(fake).Save(context.Background(), "s", full); err == nil {
		t.Fatal("want reconcile load error")
	}
	fake.loadErr = nil
}

func TestSaveRetryIdempotentAndIdenticalMessages(t *testing.T) {
	fake := newFake()
	a := memoryWith(fake)
	history := []agent.Message{msg(agent.RoleUser, "yes"), msg(agent.RoleAssistant, "yes"), msg(agent.RoleUser, "yes")}
	if err := a.Save(context.Background(), "s", history); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(context.Background(), "s", history); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s"]) != 3 {
		t.Fatalf("retry duplicated: %d rows", len(fake.sessions["s"]))
	}
}

func TestReplaceAfterCompactionAndConflict(t *testing.T) {
	fake := newFake()
	a, b := memoryWith(fake), memoryWith(fake)
	base := []agent.Message{msg(agent.RoleUser, "one"), msg(agent.RoleAssistant, "two"), msg(agent.RoleUser, "three")}
	if err := a.Save(context.Background(), "s", base); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	// a compacts and replaces.
	compacted := []agent.Message{msg(agent.RoleSystem, "summary"), msg(agent.RoleUser, "three")}
	if err := a.Save(context.Background(), "s", compacted); err != nil {
		t.Fatal(err)
	}
	loaded, err := a.Load(context.Background(), "s")
	if err != nil || len(loaded) != 2 || loaded[0].Content != "summary" {
		t.Fatalf("after replace %+v %v", loaded, err)
	}
	// b still holds the pre-compaction snapshot; its rewrite conflicts
	// instead of overwriting.
	err = b.Save(context.Background(), "s", []agent.Message{msg(agent.RoleSystem, "other summary")})
	if err == nil || !strings.Contains(err.Error(), "changed in another instance") {
		t.Fatalf("want conflict, got %v", err)
	}
	// Clearing a session is a replace with no messages.
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(context.Background(), "s", nil); err != nil {
		t.Fatal(err)
	}
	if len(fake.sessions["s"]) != 0 {
		t.Fatalf("clear left %d rows", len(fake.sessions["s"]))
	}
}

func TestNoChangeAndEmptySavesSkipMutation(t *testing.T) {
	fake := newFake()
	a := memoryWith(fake)
	if err := a.Save(context.Background(), "s", nil); err != nil {
		t.Fatal(err)
	}
	history := []agent.Message{msg(agent.RoleUser, "hi")}
	if err := a.Save(context.Background(), "s", history); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	calls := len(fake.calls)
	if err := a.Save(context.Background(), "s", history); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != calls {
		t.Fatalf("unchanged save called mutation: %v", fake.calls)
	}
}

func TestLoadSaveErrors(t *testing.T) {
	fake := newFake()
	a := memoryWith(fake)
	if _, err := a.Load(context.Background(), " "); err == nil {
		t.Fatal("empty session load")
	}
	if err := a.Save(context.Background(), "", nil); err == nil {
		t.Fatal("empty session save")
	}
	fake.loadErr = errors.New("boom")
	if _, err := a.Load(context.Background(), "s"); err == nil {
		t.Fatal("load error")
	}
	fake.loadErr = nil
	fake.sessions["s"] = []storedMessage{{Hash: "x", Message: "{not json"}}
	if _, err := a.Load(context.Background(), "s"); err == nil || !strings.Contains(err.Error(), "does not decode") {
		t.Fatalf("decode error: %v", err)
	}
	delete(fake.sessions, "s")
	fake.saveErr = errors.New("boom")
	if err := a.Save(context.Background(), "s", []agent.Message{msg(agent.RoleUser, "hi")}); err == nil {
		t.Fatal("save error")
	}
	fake.saveErr = nil
	fake.status = "weird"
	if err := a.Save(context.Background(), "s", []agent.Message{msg(agent.RoleUser, "hi")}); err == nil ||
		!strings.Contains(err.Error(), "unexpected save status") {
		t.Fatalf("status error: %v", err)
	}
	// Unmarshalable message (invalid raw JSON arguments) in both the
	// append-merge and extension/replace paths.
	fake.status = ""
	bad := agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
		{ID: "1", Name: "t", Arguments: json.RawMessage(`{invalid`)},
	}}
	if err := a.Save(context.Background(), "fresh", []agent.Message{bad}); err == nil {
		t.Fatal("encode error append-merge")
	}
	if _, err := a.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	loaded, _ := a.Load(context.Background(), "s")
	if err := a.Save(context.Background(), "s", append(loaded, bad)); err == nil {
		t.Fatal("encode error extension")
	}
	if err := a.Save(context.Background(), "s", []agent.Message{bad}); err == nil {
		t.Fatal("encode error replace")
	}
}

// mockConvexServer answers the convex client's HTTP API and records
// auth headers, implementing the template semantics over the wire.
func mockConvexServer(t *testing.T, fake *fakeConvex, auth *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*auth = append(*auth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/query_ts" {
			_, _ = w.Write([]byte(`{"ts":"1"}`))
			return
		}
		var req struct {
			Path string            `json:"path"`
			Args []json.RawMessage `json:"args"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		var args convex.Args
		_ = json.Unmarshal(req.Args[0], &args)
		var value interface{}
		switch r.URL.Path {
		case "/api/query":
			var rows []storedMessage
			if err := fake.QueryInto(r.Context(), req.Path, args, &rows); err != nil {
				t.Error(err)
			}
			value = rows
		case "/api/mutation":
			// Numbers arrive as float64 over JSON; normalise the one
			// integer arg the fake reads as int.
			if n, ok := args["expectedCount"].(float64); ok {
				args["expectedCount"] = int(n)
			}
			var result saveResult
			if err := fake.MutationInto(r.Context(), req.Path, args, &result); err != nil {
				t.Error(err)
			}
			value = result
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		raw, _ := json.Marshal(value)
		_, _ = w.Write([]byte(`{"status":"success","value":` + string(raw) + `}`))
	}))
}

func TestFromEnvOneLine(t *testing.T) {
	fake := newFake()
	var auth []string
	server := mockConvexServer(t, fake, &auth)
	defer server.Close()
	t.Setenv(EnvURL, server.URL)
	t.Setenv(EnvDeployKey, "deploy-key-1")

	m := FromEnv(WithLogger("empty"))
	history := []agent.Message{msg(agent.RoleUser, "hi"), msg(agent.RoleAssistant, "hello")}
	if err := m.Save(context.Background(), "s", history); err != nil {
		t.Fatal(err)
	}
	loaded, err := m.Load(context.Background(), "s")
	if err != nil || len(loaded) != 2 {
		t.Fatalf("loaded %+v %v", loaded, err)
	}
	found := false
	for _, header := range auth {
		if header == "Convex deploy-key-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("deploy key not sent: %v", auth)
	}
}

func TestFromEnvMissingConfigSurfacesOnUse(t *testing.T) {
	t.Setenv(EnvURL, "")
	t.Setenv(EnvDeployKey, "")
	m := FromEnv(WithLogger("empty"))
	if _, err := m.Load(context.Background(), "s"); err == nil || !strings.Contains(err.Error(), EnvURL) {
		t.Fatalf("want missing URL error, got %v", err)
	}
	if err := m.Save(context.Background(), "s", []agent.Message{msg(agent.RoleUser, "hi")}); err == nil {
		t.Fatal("want missing URL error on save")
	}
	// Invalid options also surface on first use, keeping the one line.
	bad := FromEnv(WithFunctions("", ""), WithLogger("empty"))
	if _, err := bad.Load(context.Background(), "s"); err == nil {
		t.Fatal("want option error on load")
	}
}

func TestNewEagerAndOptions(t *testing.T) {
	fake := newFake()
	var auth []string
	server := mockConvexServer(t, fake, &auth)
	defer server.Close()

	m, err := New(nil, server.URL, //nolint:staticcheck // nil ctx is part of the API contract
		WithDeployKey("k"), WithFunctions("agentMemory:load", "agentMemory:save"),
		WithHTTPClient(server.Client()), WithTimeout(5*time.Second), WithLogger("empty"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Save(context.Background(), "s", []agent.Message{msg(agent.RoleUser, "hi")}); err != nil {
		t.Fatal(err)
	}

	// Auth token instead of deploy key.
	m, err = New(context.Background(), server.URL, WithAuthToken("jwt"), WithLogger("empty"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, header := range auth {
		if header == "Bearer jwt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("jwt not sent: %v", auth)
	}

	// Existing client: URL may be empty, in both constructors.
	client, err := convex.NewWithOptions(context.Background(), server.URL, convex.WithAdminAuth("k2", nil))
	if err != nil {
		t.Fatal(err)
	}
	if m, err = New(context.Background(), "", WithClient(client), WithLogger("empty")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := FromEnv(WithClient(client), WithLogger("empty")).Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}

	// Option override of the deploy key in FromEnv.
	t.Setenv(EnvURL, server.URL)
	t.Setenv(EnvDeployKey, "")
	if _, err := FromEnv(WithDeployKey("k3"), WithLogger("empty")).Load(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}

	if _, err := New(context.Background(), "", WithLogger("empty")); err == nil {
		t.Fatal("empty URL")
	}
	if _, err := New(context.Background(), "not a url", WithLogger("empty")); err == nil {
		t.Fatal("invalid URL")
	}
	if _, err := New(context.Background(), server.URL, WithFunctions("", "x"), WithLogger("empty")); err == nil {
		t.Fatal("empty load function")
	}
	if _, err := New(context.Background(), server.URL, WithTimeout(-time.Second), WithLogger("empty")); err == nil {
		t.Fatal("negative timeout")
	}
	if _, err := New(context.Background(), server.URL, WithLogger("bogus")); err == nil {
		t.Fatal("invalid logger")
	}
}

func TestWriteTemplate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "convex")
	if err := WriteTemplate(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"schema.ts", "agentMemory.ts"} {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(content) == 0 {
			t.Fatalf("%s: %v", name, err)
		}
	}
	files := TemplateFiles()
	if !strings.Contains(string(files["schema.ts"]), "agentMessages") ||
		!strings.Contains(string(files["agentMemory.ts"]), "internalMutation") {
		t.Fatal("template content")
	}
	// Refuses to overwrite.
	if err := WriteTemplate(dir); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrite: %v", err)
	}
	// Unwritable destination surfaces the mkdir/write error.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteTemplate(filepath.Join(file, "convex")); err == nil {
		t.Fatal("mkdir under a file")
	}
	readonly := t.TempDir()
	if err := os.Chmod(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(readonly, 0o755) }()
	if err := WriteTemplate(readonly); err == nil {
		t.Fatal("write into read-only dir")
	}
}

func TestExtendsAndSameMessage(t *testing.T) {
	tool := agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
		{ID: "1", Name: "t", Arguments: json.RawMessage(`{"a":1}`), Signature: []byte("sig")},
	}}
	cases := []struct {
		known, messages []agent.Message
		want            bool
	}{
		{nil, nil, true},
		{[]agent.Message{msg(agent.RoleUser, "a")}, nil, false},
		{[]agent.Message{msg(agent.RoleUser, "a")}, []agent.Message{msg(agent.RoleUser, "a"), msg(agent.RoleUser, "b")}, true},
		{[]agent.Message{msg(agent.RoleUser, "a")}, []agent.Message{msg(agent.RoleUser, "b")}, false},
		{[]agent.Message{msg(agent.RoleUser, "a")}, []agent.Message{msg(agent.RoleAssistant, "a")}, false},
		{[]agent.Message{{Role: agent.RoleTool, ToolCallID: "1", Content: "x"}},
			[]agent.Message{{Role: agent.RoleTool, ToolCallID: "2", Content: "x"}}, false},
		{[]agent.Message{{Role: agent.RoleTool, ToolCallID: "1", Content: "x", IsError: true}},
			[]agent.Message{{Role: agent.RoleTool, ToolCallID: "1", Content: "x"}}, false},
		{[]agent.Message{tool}, []agent.Message{msg(agent.RoleAssistant, "")}, false},
		{[]agent.Message{tool}, []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "2", Name: "t", Arguments: json.RawMessage(`{"a":1}`)}}}}, false},
		{[]agent.Message{tool}, []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "u", Arguments: json.RawMessage(`{"a":1}`)}}}}, false},
		{[]agent.Message{tool}, []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "t", Arguments: json.RawMessage(`{"a":2}`)}}}}, false},
		{[]agent.Message{tool}, []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "t", Arguments: json.RawMessage(`{"a":1}`)}}}}, false},
		{[]agent.Message{tool}, []agent.Message{tool}, true},
	}
	for i, tc := range cases {
		if got := extends(tc.known, tc.messages); got != tc.want {
			t.Errorf("case %d: extends=%v want %v", i, got, tc.want)
		}
	}
	if lastHash(nil) != "" || lastHash([]string{"a", "b"}) != "b" {
		t.Fatal("lastHash")
	}
}

func TestProviderDataRoundTripAndRewrite(t *testing.T) {
	fake := newFake()
	writer, reader := memoryWith(fake), memoryWith(fake)
	// The existing schema/template store message JSON as a string; no migration.
	history := []agent.Message{
		{Role: agent.RoleUser, Content: "old stored message"},
		{Role: agent.RoleAssistant, Content: "answer", ProviderData: []byte(`{"format":"provider.v1","output":[{"type":"reasoning","encrypted_content":"opaque-253"}]}`)},
	}
	if err := writer.Save(context.Background(), "session", history); err != nil {
		t.Fatal(err)
	}
	var old map[string]any
	if err := json.Unmarshal([]byte(fake.sessions["session"][0].Message), &old); err != nil {
		t.Fatal(err)
	}
	if _, exists := old["provider_data"]; exists {
		t.Fatal("empty ProviderData must be omitted for older messages")
	}
	loaded, err := reader.Load(context.Background(), "session")
	if err != nil || len(loaded) != 2 || string(loaded[1].ProviderData) != string(history[1].ProviderData) || loaded[0].ProviderData != nil {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}
	// Only the opaque data changed. It must trigger a replace rather than be
	// mistaken for an unchanged prefix and silently skipped on save.
	loaded[1].ProviderData = []byte(`{"format":"provider.v1","output":[]}`)
	if err := reader.Save(context.Background(), "session", loaded); err != nil {
		t.Fatal(err)
	}
	reloaded, err := writer.Load(context.Background(), "session")
	if err != nil || len(reloaded) != 2 || string(reloaded[1].ProviderData) != string(loaded[1].ProviderData) {
		t.Fatalf("provider-only rewrite = %+v, %v", reloaded, err)
	}
}
