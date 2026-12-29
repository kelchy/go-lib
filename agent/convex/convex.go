// Package agentconvex is a Convex-backed agent.Memory, so session
// history survives restarts and is shared across agent instances instead
// of living in one process. It is a package inside the agent module,
// following the agent/mcp precedent: importing it is opt-in, but the
// convex module enters the agent module graph for all agent consumers
// (compiled only when this package is imported).
//
// One line plus environment:
//
//	agent.WithMemory(agentconvex.FromEnv())
//
// FromEnv reads CONVEX_URL and CONVEX_DEPLOY_KEY. Construction is lazy:
// the Convex client is built (and the deployment pinged) on first
// Load/Save, and configuration errors surface there, so the one line
// needs no error handling of its own. Use New for explicit, eager
// construction with the error up front.
//
// The Convex side is prepped in this package: template/schema.ts and
// template/agentMemory.ts are embedded in the binary. WriteTemplate
// extracts them into a project's convex/ directory; deploying them
// (npx convex deploy) needs the project's own Convex CLI and auth and
// cannot be done from go-lib. See README.md in this directory.
//
// Concurrency: messages are stored append-only, one document per
// message, keyed by a hash chain. A Save that extends the history this
// Memory last loaded sends only the new tail; if another instance
// appended in the meantime, the tail is appended after theirs, so no
// turn is lost (order is save order). A Save that rewrites history
// (for example after compaction) replaces it only if the stored
// history still matches what was loaded; otherwise Save returns a
// conflict error rather than silently overwriting the other instance's
// turns. Retrying a Save is idempotent, including after a concurrent
// append: a Save with no loaded snapshot first reconciles against the
// stored history and appends only messages not already stored
// (identical repeats are counted, not collapsed).
//
// Logging uses uppercase AGENT_CONVEX_* scopes through
// github.com/kelchy/go-lib/log.
package agentconvex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/convex"
	"github.com/kelchy/go-lib/log"
)

// Default Convex function paths, matching template/agentMemory.ts.
const (
	DefaultLoadFunction = "agentMemory:load"
	DefaultSaveFunction = "agentMemory:save"
)

// Environment variables read by FromEnv.
const (
	EnvURL       = "CONVEX_URL"
	EnvDeployKey = "CONVEX_DEPLOY_KEY"
)

// client is the slice of *convex.Client this package uses, so tests can
// substitute a fake.
type client interface {
	QueryInto(ctx context.Context, path string, args convex.Args, out interface{}) error
	MutationInto(ctx context.Context, path string, args convex.Args, out interface{}, opts ...convex.MutationOptions) error
}

type config struct {
	deployKey  string
	authToken  string
	client     *convex.Client
	loadFn     string
	saveFn     string
	httpClient *http.Client
	timeout    time.Duration
	logType    string
}

// Option configures a Memory at construction.
type Option func(*config)

// WithDeployKey sets the Convex deploy/admin key. The template
// functions are internal, so a deploy key is required unless the
// project exposes its own public functions. FromEnv reads it from
// CONVEX_DEPLOY_KEY.
func WithDeployKey(key string) Option {
	return func(c *config) { c.deployKey = key }
}

// WithAuthToken sets a user JWT instead of a deploy key, for projects
// whose memory functions are public and check the caller identity.
func WithAuthToken(token string) Option {
	return func(c *config) { c.authToken = token }
}

// WithClient reuses an existing convex client (its auth applies) and
// ignores the URL, deploy key and auth token.
func WithClient(client *convex.Client) Option {
	return func(c *config) { c.client = client }
}

// WithFunctions overrides the Convex function paths, for projects that
// renamed the template file or functions.
func WithFunctions(load, save string) Option {
	return func(c *config) {
		c.loadFn = load
		c.saveFn = save
	}
}

// WithHTTPClient sets the HTTP client used for Convex requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithTimeout sets a per-request timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *config) { c.timeout = timeout }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// knownState is the stored history this Memory last saw for a session:
// the hash chain and the messages, so Save can tell an extension from
// a rewrite.
type knownState struct {
	hashes   []string
	messages []agent.Message
}

// Memory is a Convex-backed agent.Memory. It is safe for concurrent
// use; share one across harnesses and instances.
type Memory struct {
	loadFn string
	saveFn string
	log    log.Log

	mu     sync.Mutex
	client client
	// build constructs the client on first use (FromEnv); nil when the
	// client was supplied or built eagerly. A failed build is retried
	// on the next call, so fixing the environment does not need a
	// restart of the Memory value itself.
	build func(ctx context.Context) (client, error)
	known map[string]knownState
}

var _ agent.Memory = (*Memory)(nil)

func newMemory(cfg config) (*Memory, error) {
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.loadFn) == "" || strings.TrimSpace(cfg.saveFn) == "" {
		err = errors.New("agent convex memory function paths must not be empty")
		l.Error("AGENT_CONVEX_NEW", err)
		return nil, err
	}
	if cfg.timeout < 0 {
		err = errors.New("agent convex memory timeout must not be negative")
		l.Error("AGENT_CONVEX_NEW", err)
		return nil, err
	}
	return &Memory{
		loadFn: cfg.loadFn,
		saveFn: cfg.saveFn,
		log:    l,
		known:  map[string]knownState{},
	}, nil
}

func defaultConfig(opts []Option) config {
	cfg := config{loadFn: DefaultLoadFunction, saveFn: DefaultSaveFunction}
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// FromEnv returns a Memory configured from CONVEX_URL and
// CONVEX_DEPLOY_KEY, for the one-line setup:
//
//	agent.WithMemory(agentconvex.FromEnv())
//
// Construction is lazy: nothing is read or dialled until the first
// Load/Save, where a missing CONVEX_URL, a missing deploy key or an
// unreachable deployment surfaces as that call's error. Options
// override the environment.
func FromEnv(opts ...Option) *Memory {
	cfg := defaultConfig(opts)
	m, err := newMemory(cfg)
	if err != nil {
		// Only option validation can fail here (function paths,
		// timeout, logger); keep the one line and surface it on first
		// use like every other configuration error.
		m = &Memory{
			loadFn: cfg.loadFn,
			saveFn: cfg.saveFn,
			known:  map[string]knownState{},
		}
		m.build = func(context.Context) (client, error) { return nil, err }
		return m
	}
	if cfg.client != nil {
		m.client = cfg.client
		return m
	}
	m.build = func(ctx context.Context) (client, error) {
		url := os.Getenv(EnvURL)
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("agent convex memory: %s is not set", EnvURL)
		}
		key := cfg.deployKey
		if key == "" {
			key = os.Getenv(EnvDeployKey)
		}
		return buildClient(ctx, url, key, cfg)
	}
	return m
}

// New constructs a Memory for a Convex deployment URL eagerly: the
// deployment is pinged and any error is returned now. The deploy key
// comes from WithDeployKey (or a JWT from WithAuthToken, or an existing
// client from WithClient, in which case url may be empty).
func New(ctx context.Context, url string, opts ...Option) (*Memory, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := defaultConfig(opts)
	m, err := newMemory(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.client != nil {
		m.client = cfg.client
		return m, nil
	}
	if strings.TrimSpace(url) == "" {
		err = errors.New("agent convex memory URL must not be empty")
		m.log.Error("AGENT_CONVEX_NEW", err)
		return nil, err
	}
	c, err := buildClient(ctx, url, cfg.deployKey, cfg)
	if err != nil {
		m.log.Error("AGENT_CONVEX_NEW", err)
		return nil, err
	}
	m.client = c
	return m, nil
}

func buildClient(ctx context.Context, url, deployKey string, cfg config) (client, error) {
	var opts []convex.Option
	if deployKey != "" {
		opts = append(opts, convex.WithAdminAuth(deployKey, nil))
	} else if cfg.authToken != "" {
		opts = append(opts, convex.WithAuth(cfg.authToken))
	}
	if cfg.httpClient != nil {
		opts = append(opts, convex.WithHTTPClient(cfg.httpClient))
	}
	if cfg.timeout > 0 {
		opts = append(opts, convex.WithTimeout(cfg.timeout))
	}
	return convex.NewWithOptions(ctx, url, opts...)
}

func (m *Memory) getClient(ctx context.Context) (client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil {
		return m.client, nil
	}
	c, err := m.build(ctx)
	if err != nil {
		return nil, err
	}
	m.client = c
	return c, nil
}

// storedMessage is one row as the template functions exchange it: the
// hash-chain identity and the message as a JSON string.
type storedMessage struct {
	Hash    string `json:"hash"`
	Message string `json:"message"`
}

// Load returns the stored history for sessionID, oldest first. An
// unknown session loads as empty. ctx can be nil.
func (m *Memory) Load(ctx context.Context, sessionID string) ([]agent.Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(sessionID) == "" {
		err := errors.New("agent convex memory session ID must not be empty")
		m.log.Error("AGENT_CONVEX_LOAD", err)
		return nil, err
	}
	c, err := m.getClient(ctx)
	if err != nil {
		m.log.Error("AGENT_CONVEX_LOAD", err)
		return nil, err
	}
	messages, hashes, err := m.loadStored(ctx, c, sessionID)
	if err != nil {
		m.log.Error("AGENT_CONVEX_LOAD", err)
		return nil, err
	}
	m.mu.Lock()
	m.known[sessionID] = knownState{hashes: hashes, messages: append([]agent.Message(nil), messages...)}
	m.mu.Unlock()
	return messages, nil
}

// loadStored queries and decodes the stored history for sessionID,
// oldest first, with its hash chain.
func (m *Memory) loadStored(ctx context.Context, c client, sessionID string) ([]agent.Message, []string, error) {
	var rows []storedMessage
	if err := c.QueryInto(ctx, m.loadFn, convex.Args{"sessionId": sessionID}, &rows); err != nil {
		return nil, nil, err
	}
	messages := make([]agent.Message, 0, len(rows))
	hashes := make([]string, 0, len(rows))
	for _, row := range rows {
		var message agent.Message
		if err := json.Unmarshal([]byte(row.Message), &message); err != nil {
			return nil, nil, fmt.Errorf("agent convex memory: stored message %s does not decode: %w", row.Hash, err)
		}
		messages = append(messages, message)
		hashes = append(hashes, row.Hash)
	}
	return messages, hashes, nil
}

// saveResult is the template save mutation's reply.
type saveResult struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// Save stores the full history for sessionID. See the package comment
// for the append/replace and conflict semantics. ctx can be nil.
func (m *Memory) Save(ctx context.Context, sessionID string, messages []agent.Message) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(sessionID) == "" {
		err := errors.New("agent convex memory session ID must not be empty")
		m.log.Error("AGENT_CONVEX_SAVE", err)
		return err
	}
	c, err := m.getClient(ctx)
	if err != nil {
		m.log.Error("AGENT_CONVEX_SAVE", err)
		return err
	}

	m.mu.Lock()
	known, seen := m.known[sessionID]
	m.mu.Unlock()

	args := convex.Args{"sessionId": sessionID}
	switch {
	case seen && extends(known.messages, messages):
		// Extension of what we loaded: send only the new tail, chained
		// from the last stored hash. If another instance appended
		// meanwhile, the mutation appends this tail after theirs.
		tail, err := encodeTail(lastHash(known.hashes), messages[len(known.messages):])
		if err != nil {
			m.log.Error("AGENT_CONVEX_SAVE", err)
			return err
		}
		if len(tail) == 0 {
			return nil
		}
		args["mode"] = "append"
		args["messages"] = tail
	case seen:
		// Rewrite (compaction, edit, clear): replace only if the
		// stored history is still exactly what we loaded.
		full, err := encodeTail("", messages)
		if err != nil {
			m.log.Error("AGENT_CONVEX_SAVE", err)
			return err
		}
		args["mode"] = "replace"
		args["expectedCount"] = len(known.hashes)
		args["expectedLastHash"] = lastHash(known.hashes)
		args["messages"] = full
	default:
		// No snapshot on this Memory: either Save without a prior
		// Load (direct use; the harness always loads first) or a
		// retry after a successful Save, which forgets the snapshot.
		// Reconcile against the stored history first and append only
		// messages not already stored. Hash-only dedupe is not
		// enough here: after a concurrent append, the other
		// instance's tail is chained from the old base, so
		// re-encoding the full stored history from scratch would
		// give that tail new hashes and insert it again as
		// duplicates. Counting identical messages (instead of
		// collapsing them) keeps legitimate repeats distinct.
		stored, hashes, err := m.loadStored(ctx, c, sessionID)
		if err != nil {
			m.log.Error("AGENT_CONVEX_SAVE", err)
			return err
		}
		tail, err := encodeFresh(stored, lastHash(hashes), messages)
		if err != nil {
			m.log.Error("AGENT_CONVEX_SAVE", err)
			return err
		}
		if len(tail) == 0 {
			return nil
		}
		args["mode"] = "append"
		args["messages"] = tail
	}

	var result saveResult
	if err := c.MutationInto(ctx, m.saveFn, args, &result); err != nil {
		m.log.Error("AGENT_CONVEX_SAVE", err)
		return err
	}
	// Stored history may now include another instance's turns; forget
	// our snapshot so the next Save re-derives from a fresh Load (the
	// harness loads at the start of every RunSession).
	m.mu.Lock()
	delete(m.known, sessionID)
	m.mu.Unlock()
	if result.Status == "conflict" {
		err := fmt.Errorf("agent convex memory: session %q changed in another instance; reload before saving a rewritten history", sessionID)
		m.log.Error("AGENT_CONVEX_SAVE", err)
		return err
	}
	if result.Status != "ok" {
		err := fmt.Errorf("agent convex memory: unexpected save status %q", result.Status)
		m.log.Error("AGENT_CONVEX_SAVE", err)
		return err
	}
	return nil
}

// encodeFresh encodes the messages in messages that are not already
// in stored, in order, hash-chained from base (the last stored
// hash). Multiplicity counts: if stored holds one "yes" and messages
// holds two, one "yes" is encoded. Identity is the canonical JSON
// encoding, the same encoding encodeTail hashes.
func encodeFresh(stored []agent.Message, base string, messages []agent.Message) ([]map[string]interface{}, error) {
	counts := make(map[string]int, len(stored))
	for _, message := range stored {
		// Stored messages decoded from JSON, so re-encoding cannot
		// fail.
		raw, _ := json.Marshal(message)
		counts[string(raw)]++
	}
	out := make([]map[string]interface{}, 0, len(messages))
	prev := base
	for _, message := range messages {
		raw, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		if counts[string(raw)] > 0 {
			counts[string(raw)]--
			continue
		}
		sum := sha256.Sum256([]byte(prev + "\x00" + string(raw)))
		hash := hex.EncodeToString(sum[:])
		out = append(out, map[string]interface{}{"hash": hash, "message": string(raw)})
		prev = hash
	}
	return out, nil
}

// extends reports whether messages starts with exactly the known
// history, so the remainder is a pure append.
func extends(known, messages []agent.Message) bool {
	if len(messages) < len(known) {
		return false
	}
	for i := range known {
		if !sameMessage(known[i], messages[i]) {
			return false
		}
	}
	return true
}

func sameMessage(a, b agent.Message) bool {
	if a.Role != b.Role || a.Content != b.Content || a.ToolCallID != b.ToolCallID || a.IsError != b.IsError ||
		!bytes.Equal(a.ProviderData, b.ProviderData) {
		return false
	}
	if len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i].ID != b.ToolCalls[i].ID ||
			a.ToolCalls[i].Name != b.ToolCalls[i].Name ||
			string(a.ToolCalls[i].Arguments) != string(b.ToolCalls[i].Arguments) ||
			!bytes.Equal(a.ToolCalls[i].Signature, b.ToolCalls[i].Signature) {
			return false
		}
	}
	return true
}

func lastHash(hashes []string) string {
	if len(hashes) == 0 {
		return ""
	}
	return hashes[len(hashes)-1]
}

// encodeTail marshals messages and chains their hashes from base, so
// identical messages at different positions get different identities
// and a retried Save reproduces the same hashes.
func encodeTail(base string, messages []agent.Message) ([]map[string]interface{}, error) {
	out := make([]map[string]interface{}, 0, len(messages))
	prev := base
	for _, message := range messages {
		raw, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(prev + "\x00" + string(raw)))
		hash := hex.EncodeToString(sum[:])
		out = append(out, map[string]interface{}{"hash": hash, "message": string(raw)})
		prev = hash
	}
	return out, nil
}
