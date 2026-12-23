// Package convex provides a singleton HTTP client for a Convex deployment.
//
// Convex has no first-party Go client and no generic collection CRUD API:
// data is read and written by calling deployed query, mutation and action
// functions. This package wraps that HTTP API with the same shape as the
// mongo module: construct one client from a URI, reuse it, and let errors be
// logged with an uppercase scope (CONVEX_QUERY, CONVEX_MUTATION, ...) through
// github.com/kelchy/go-lib/log. Function application errors are expected
// outcomes, like mongo.ErrNoDocuments, so they are returned but not
// error-logged; transport and protocol failures are logged.
//
// Subscribe optionally adds live query subscriptions over Convex's sync
// WebSocket protocol. It is opt-in: no socket is dialled until the first
// Subscribe, and HTTP behaviour is unchanged without it.
package convex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

// Args is the arguments object passed to a Convex function.
type Args map[string]interface{}

// Document is a Convex document as returned by a query.
type Document map[string]interface{}

// ErrClosed is returned by calls on a closed client.
var ErrClosed = errors.New("convex client is closed")

// Client - instance initiated by constructor. Clients are singletons: New
// with the same URI and options returns the same *Client.
type Client struct {
	URI string

	httpClient  *http.Client
	log         log.Log
	key         string
	mutationSem chan struct{}

	mu       sync.RWMutex
	observer common.Observer
	auth     string
	admin    string
	adminKey string
	actingAs map[string]interface{}
	closed   bool
	engine   *syncEngine
}

type config struct {
	observer   common.Observer
	auth       string
	adminKey   string
	actingAs   map[string]interface{}
	httpClient *http.Client
	timeout    time.Duration
}

// Option configures a Client at construction.
type Option func(*config)

// WithAuth sets a user JWT sent as a Bearer token.
func WithAuth(token string) Option {
	return func(c *config) { c.auth = token }
}

// WithAdminAuth sets an admin/deploy key sent as "Convex <key>", which can
// call internal functions. actingAs may be nil; when set, the identity is
// encoded into the header so functions see it as the caller identity.
func WithAdminAuth(key string, actingAs map[string]interface{}) Option {
	return func(c *config) {
		c.adminKey = key
		c.actingAs = actingAs
	}
}

// WithHTTPClient sets the HTTP client used for requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithTimeout sets a per-request timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *config) { c.timeout = timeout }
}

var (
	clientsMu sync.Mutex
	clients   = map[string]*Client{}
)

// New - constructor to initiate client instance. It returns the singleton
// client for uri, creating and pinging it on first use.
func New(uri string) (*Client, error) {
	return NewWithOptions(context.Background(), uri)
}

// NewContext constructs the singleton client for uri and pings the
// deployment, like mongo.NewContext.
func NewContext(ctx context.Context, uri string) (*Client, error) {
	return NewWithOptions(ctx, uri)
}

// NewWithOptions constructs the singleton client for uri with options.
// Repeated calls with the same normalised URI and options return the same
// *Client; different auth options return different clients so credentials
// are never silently shared. A failed construction is not cached.
func NewWithOptions(ctx context.Context, uri string, opts ...Option) (*Client, error) {
	l, _ := log.New("")
	if ctx == nil {
		ctx = context.Background()
	}
	normalised, err := normaliseURI(uri)
	if err != nil {
		l.Error("CONVEX_NEW", err)
		return nil, err
	}
	cfg := config{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.timeout < 0 {
		err = errors.New("convex timeout must not be negative")
		l.Error("CONVEX_NEW", err)
		return nil, err
	}
	admin, err := encodeAdminAuth(cfg.adminKey, cfg.actingAs)
	if err != nil {
		l.Error("CONVEX_NEW", err)
		return nil, err
	}
	key := strings.Join([]string{
		normalised, cfg.auth, admin, cfg.timeout.String(),
		fmt.Sprintf("%p", cfg.httpClient), observerKey(cfg.observer),
	}, "\x00")

	clientsMu.Lock()
	defer clientsMu.Unlock()
	if existing, ok := clients[key]; ok && !existing.isClosed() {
		return existing, nil
	}

	httpClient := cfg.httpClient
	if httpClient == nil {
		httpClient = &http.Client{}
	} else if cfg.timeout > 0 {
		clone := *httpClient
		httpClient = &clone
	}
	if cfg.timeout > 0 {
		httpClient.Timeout = cfg.timeout
	}

	client := &Client{
		URI:         normalised,
		httpClient:  httpClient,
		log:         l,
		key:         key,
		mutationSem: make(chan struct{}, 1),
		observer:    cfg.observer,
		auth:        cfg.auth,
		admin:       admin,
		adminKey:    cfg.adminKey,
		actingAs:    cfg.actingAs,
	}
	if err := client.Ready(ctx); err != nil {
		l.Error("CONVEX_NEW", err)
		return nil, err
	}
	clients[key] = client
	return client, nil
}

func normaliseURI(uri string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(uri))
	if err != nil {
		return "", fmt.Errorf("invalid convex URI: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("convex URI must use http or https")
	}
	if parsed.Host == "" {
		return "", errors.New("convex URI must name a host")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("convex URI must not contain credentials, query or fragment")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), nil
}

func encodeAdminAuth(key string, actingAs map[string]interface{}) (string, error) {
	if key == "" {
		return "", nil
	}
	if actingAs == nil {
		return key, nil
	}
	identity, err := json.Marshal(actingAs)
	if err != nil {
		return "", fmt.Errorf("encode acting-as identity: %w", err)
	}
	return key + ":" + base64.StdEncoding.EncodeToString(identity), nil
}

func (client *Client) isClosed() bool {
	client.mu.RLock()
	defer client.mu.RUnlock()
	return client.closed
}

// Close marks the client closed, removes it from the singleton cache so a
// later New creates a fresh client, and closes idle connections. Closing a
// shared singleton affects every holder of it.
func (client *Client) Close(ctx context.Context) error {
	client.mu.Lock()
	client.closed = true
	engine := client.engine
	client.mu.Unlock()

	if engine != nil {
		engine.close()
	}

	clientsMu.Lock()
	if clients[client.key] == client {
		delete(clients, client.key)
	}
	clientsMu.Unlock()

	client.httpClient.CloseIdleConnections()
	return nil
}

// Ready checks that the deployment is reachable.
func (client *Client) Ready(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if client.isClosed() {
		client.log.Error("CONVEX_READY", ErrClosed)
		return ErrClosed
	}
	body, status, err := client.do(ctx, "CONVEX_READY", "/api/query_ts", nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		readyErr := &Error{Message: strings.TrimSpace(string(body)), StatusCode: status}
		if readyErr.Message == "" {
			readyErr.Message = http.StatusText(status)
		}
		client.log.Error("CONVEX_READY", readyErr)
		return readyErr
	}
	var resp struct {
		TS string `json:"ts"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.TS == "" {
		if err == nil {
			err = errors.New("convex query_ts response has no ts")
		}
		client.log.Error("CONVEX_READY", err)
		return err
	}
	return nil
}

// SetAuth sets the user JWT for subsequent calls, clearing admin auth. It
// affects every holder of this shared singleton.
func (client *Client) SetAuth(token string) {
	client.mu.Lock()
	client.auth = token
	client.admin = ""
	client.adminKey = ""
	client.actingAs = nil
	engine := client.engine
	client.mu.Unlock()
	if engine != nil {
		engine.reauth()
	}
}

// SetAdminAuth sets the admin/deploy key for subsequent calls, clearing user
// auth. actingAs may be nil.
func (client *Client) SetAdminAuth(key string, actingAs map[string]interface{}) error {
	admin, err := encodeAdminAuth(key, actingAs)
	if err != nil {
		client.log.Error("CONVEX_SET_ADMIN_AUTH", err)
		return err
	}
	client.mu.Lock()
	client.admin = admin
	client.adminKey = key
	client.actingAs = actingAs
	client.auth = ""
	engine := client.engine
	client.mu.Unlock()
	if engine != nil {
		engine.reauth()
	}
	return nil
}

// ClearAuth removes any user or admin auth.
func (client *Client) ClearAuth() {
	client.mu.Lock()
	client.auth = ""
	client.admin = ""
	client.adminKey = ""
	client.actingAs = nil
	engine := client.engine
	client.mu.Unlock()
	if engine != nil {
		engine.reauth()
	}
}

func (client *Client) authorization() string {
	client.mu.RLock()
	defer client.mu.RUnlock()
	if client.admin != "" {
		return "Convex " + client.admin
	}
	if client.auth != "" {
		return "Bearer " + client.auth
	}
	return ""
}

// do performs one POST and returns the raw body and status. Transport
// failures are logged under scope and returned.
func (client *Client) do(ctx context.Context, scope, endpoint string, payload []byte) ([]byte, int, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.URI+endpoint, reader)
	if err != nil {
		client.log.Error(scope, err)
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Convex-Client", "go-lib-convex/0.1.0")
	if auth := client.authorization(); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	client.inject(ctx, req.Header)
	resp, err := client.httpClient.Do(req)
	if err != nil {
		client.log.Error(scope, err)
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		client.log.Error(scope, err)
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

type functionResponse struct {
	Status       string          `json:"status"`
	Value        json.RawMessage `json:"value"`
	ErrorMessage string          `json:"errorMessage"`
	ErrorData    json.RawMessage `json:"errorData"`
	LogLines     []string        `json:"logLines"`
}

// call runs one function under a client span (see WithObserver).
// argsInArray distinguishes /api/query|mutation|action (args is a
// one-element array) from /api/function (args is the object).
func (client *Client) call(ctx context.Context, scope, endpoint, componentPath, path string, args Args, argsInArray bool) (interface{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	kind := callKind(scope)
	ctx, span := client.startCallSpan(ctx, kind, componentPath, path)
	return client.callSpan(ctx, span, kind, time.Now(), scope, endpoint, componentPath, path, args, argsInArray)
}

// callSpan runs one function call under a span the caller already
// started (Mutation starts its span before the queue wait) and records
// the outcome on it.
func (client *Client) callSpan(ctx context.Context, span common.Span, kind string, started time.Time, scope, endpoint, componentPath, path string, args Args, argsInArray bool) (interface{}, error) {
	value, outcome, err := client.doCall(ctx, scope, endpoint, componentPath, path, args, argsInArray)
	client.finishCallSpan(ctx, span, kind, outcome, started, err)
	return value, err
}

// doCall performs one function call and classifies its outcome for the
// span: ok, or closed, invalid, transport, http, protocol or function.
func (client *Client) doCall(ctx context.Context, scope, endpoint, componentPath, path string, args Args, argsInArray bool) (interface{}, string, error) {
	if client.isClosed() {
		client.log.Error(scope, ErrClosed)
		return nil, "closed", ErrClosed
	}
	if strings.TrimSpace(path) == "" {
		err := errors.New("convex function path must not be empty")
		client.log.Error(scope, err)
		return nil, "invalid", err
	}
	if args == nil {
		args = Args{}
	}
	encoded, err := encodeValue(args)
	if err != nil {
		client.log.Error(scope, err)
		return nil, "invalid", err
	}
	request := map[string]interface{}{
		"path":   path,
		"format": "convex_encoded_json",
	}
	if argsInArray {
		request["args"] = []interface{}{encoded}
	} else {
		request["args"] = encoded
		if componentPath != "" {
			request["componentPath"] = componentPath
		}
	}
	payload, _ := json.Marshal(request)

	body, status, err := client.do(ctx, scope, endpoint, payload)
	if err != nil {
		return nil, "transport", err
	}

	var resp functionResponse
	parseErr := json.Unmarshal(body, &resp)
	for _, line := range resp.LogLines {
		client.log.Out(scope, line)
	}
	// 560 is Convex's function-failed status; its body is the JSON above.
	if status != http.StatusOK && status != 560 {
		err := &Error{Message: strings.TrimSpace(string(body)), StatusCode: status}
		if err.Message == "" {
			err.Message = http.StatusText(status)
		}
		client.log.Error(scope, err)
		return nil, "http", err
	}
	if parseErr != nil {
		client.log.Error(scope, parseErr)
		return nil, "protocol", parseErr
	}
	switch resp.Status {
	case "success":
		value, err := decodeRaw(resp.Value)
		if err != nil {
			client.log.Error(scope, err)
			return nil, "protocol", err
		}
		return value, "ok", nil
	case "error":
		fnErr := &Error{Message: resp.ErrorMessage, StatusCode: status}
		if len(resp.ErrorData) > 0 {
			data, err := decodeRaw(resp.ErrorData)
			if err != nil {
				client.log.Error(scope, err)
				return nil, "protocol", err
			}
			fnErr.Data = data
		}
		// An application error from the function is an expected outcome,
		// returned but not error-logged, like mongo.ErrNoDocuments.
		return nil, "function", fnErr
	default:
		err := fmt.Errorf("invalid convex response: %s", strings.TrimSpace(string(body)))
		client.log.Error(scope, err)
		return nil, "protocol", err
	}
}

func decodeInto(value interface{}, out interface{}) error {
	if out == nil {
		return errors.New("convex out must be a non-nil pointer")
	}
	if target, ok := out.(*interface{}); ok {
		*target = value
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
