package convex

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// syncClientVersion is the convex npm package version whose sync protocol
// shape this file speaks. The sync protocol is not a documented public API:
// the endpoint is /api/<clientVersion>/sync and message shapes follow the
// JS client of that version. Bump deliberately, with tests.
const syncClientVersion = "1.23.0"

const subscribeScope = "CONVEX_SUBSCRIBE"

// Update is one live query result snapshot. Err is set when the query
// function failed (QueryFailed) or the sync connection reported a fatal
// or auth error; it is a *Error when Convex reported one. Value may be
// shared with other subscriptions to the same query: do not mutate it.
type Update struct {
	Value interface{}
	Err   error
}

// Decode decodes the update value into out, like QueryInto.
func (update Update) Decode(out interface{}) error {
	if update.Err != nil {
		return update.Err
	}
	return decodeInto(update.Value, out)
}

// Subscription is one live query subscription. Updates delivers the latest
// result snapshot whenever it changes: intermediate snapshots may coalesce,
// so this is a live view, not an event stream. The channel is closed by
// Close, by the Subscribe context ending, or by Client.Close.
type Subscription struct {
	engine  *syncEngine
	query   *syncQuery
	updates chan Update
	done    chan struct{}

	mu     sync.Mutex
	closed bool
}

// Updates returns the channel of result snapshots.
func (sub *Subscription) Updates() <-chan Update { return sub.updates }

// Close unsubscribes and closes the Updates channel. It is idempotent.
func (sub *Subscription) Close() error {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return nil
	}
	sub.closed = true
	close(sub.done)
	close(sub.updates)
	sub.mu.Unlock()

	sub.engine.removeSubscription(sub)
	return nil
}

func (sub *Subscription) deliver(update Update) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return
	}
	// Buffered 1, latest wins: drop a stale snapshot rather than block the
	// read loop or deliver out-of-date results.
	select {
	case sub.updates <- update:
	default:
		select {
		case <-sub.updates:
		default:
		}
		select {
		case sub.updates <- update:
		default:
		}
	}
}

// Subscribe starts a live subscription to a query function, for example
// "messages:list" with Args{"channel": "general"} to constrain delivery to
// one channel. Subscribing is opt-in: no socket is dialled until the first
// Subscribe, and HTTP calls are unaffected. Identical path+args
// subscriptions share one server query. ctx ending unsubscribes. ctx can
// be nil.
func (client *Client) Subscribe(ctx context.Context, path string, args Args) (*Subscription, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if client.isClosed() {
		client.log.Error(subscribeScope, ErrClosed)
		return nil, ErrClosed
	}
	if strings.TrimSpace(path) == "" {
		err := errors.New("convex function path must not be empty")
		client.log.Error(subscribeScope, err)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		client.log.Error(subscribeScope, err)
		return nil, err
	}
	if args == nil {
		args = Args{}
	}
	encoded, err := encodeValue(args)
	if err != nil {
		client.log.Error(subscribeScope, err)
		return nil, err
	}
	canonical := canonicalPath(path)
	keyRaw, _ := json.Marshal(map[string]interface{}{"udfPath": canonical, "args": encoded})

	engine := client.syncEngine()
	sub := &Subscription{
		engine:  engine,
		updates: make(chan Update, 1),
		done:    make(chan struct{}),
	}
	if err := engine.addSubscription(sub, canonical, encoded, string(keyRaw)); err != nil {
		client.log.Error(subscribeScope, err)
		return nil, err
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = sub.Close()
		case <-sub.done:
		}
	}()
	return sub, nil
}

// TypedUpdate is one live query result snapshot decoded into T.
type TypedUpdate[T any] struct {
	Value T
	Err   error
}

// TypedSubscription is a Subscription with results decoded into T.
type TypedSubscription[T any] struct {
	sub     *Subscription
	updates chan TypedUpdate[T]
	done    chan struct{}
	once    sync.Once
}

// Updates returns the channel of decoded result snapshots.
func (typed *TypedSubscription[T]) Updates() <-chan TypedUpdate[T] { return typed.updates }

// Close unsubscribes and closes the Updates channel. It is idempotent.
func (typed *TypedSubscription[T]) Close() error {
	typed.once.Do(func() { close(typed.done) })
	return typed.sub.Close()
}

// SubscribeInto is Subscribe with each snapshot decoded into T, matching
// the QueryInto style. A snapshot that fails to decode arrives with Err set.
func SubscribeInto[T any](ctx context.Context, client *Client, path string, args Args) (*TypedSubscription[T], error) {
	sub, err := client.Subscribe(ctx, path, args)
	if err != nil {
		return nil, err
	}
	typed := &TypedSubscription[T]{
		sub:     sub,
		updates: make(chan TypedUpdate[T], 1),
		done:    make(chan struct{}),
	}
	go typed.run()
	return typed, nil
}

func (typed *TypedSubscription[T]) run() {
	defer close(typed.updates)
	for update := range typed.sub.Updates() {
		if !typed.forward(update) {
			return
		}
	}
}

// forward decodes one snapshot and delivers it latest-wins. It reports
// false when the subscription is closing.
func (typed *TypedSubscription[T]) forward(update Update) bool {
	out := TypedUpdate[T]{Err: update.Err}
	if update.Err == nil {
		if err := decodeInto(update.Value, &out.Value); err != nil {
			out.Err = err
		}
	}
	select {
	case typed.updates <- out:
		return true
	case <-typed.done:
		return false
	default:
	}
	select {
	case <-typed.updates:
	default:
	}
	select {
	case typed.updates <- out:
	default:
	}
	return true
}

func canonicalPath(path string) string {
	module, fn, found := strings.Cut(path, ":")
	if !found {
		module, fn = path, "default"
	} else if idx := strings.LastIndex(path, ":"); idx >= 0 {
		module, fn = path[:idx], path[idx+1:]
	}
	module = strings.TrimSuffix(module, ".js")
	return module + ":" + fn
}

type syncQuery struct {
	id   int
	path string
	args interface{} // convex-encoded args object
	key  string
	subs map[*Subscription]struct{}
	// addedConn is the connection this query was last Added on, so a
	// subscribe racing a reconnect snapshot does not send a duplicate Add
	// and a remove only goes to a connection that has the query.
	addedConn *websocket.Conn
}

// syncEngine owns the one lazily dialled sync socket shared by a client's
// subscriptions. It reconnects with backoff and resubscribes every live
// query; query-set and identity versions reset per connection, matching
// the JS client's restart behaviour.
type syncEngine struct {
	client *Client

	mu              sync.Mutex
	conn            *websocket.Conn
	queries         map[string]*syncQuery
	byID            map[int]*syncQuery
	nextQueryID     int
	querySetVersion int
	identityVersion int
	sessionID       string
	connectionCount int
	lastCloseReason string
	started         bool
	closed          bool
	done            chan struct{}
	// writeMu serialises versioned messages: it is always taken before mu
	// when both are needed, so a message's version is built and written
	// atomically with respect to other versioned messages.
	writeMu          sync.Mutex
	reconnectBackoff time.Duration
	pingInterval     time.Duration
}

func (client *Client) syncEngine() *syncEngine {
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.engine == nil {
		client.engine = &syncEngine{
			client:           client,
			queries:          map[string]*syncQuery{},
			byID:             map[int]*syncQuery{},
			sessionID:        newSessionID(),
			done:             make(chan struct{}),
			reconnectBackoff: 250 * time.Millisecond,
			pingInterval:     30 * time.Second,
		}
	}
	return client.engine
}

var randRead = rand.Read

func newSessionID() string {
	var raw [16]byte
	if _, err := randRead(raw[:]); err != nil {
		return fmt.Sprintf("go-lib-%d", time.Now().UnixNano())
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func (engine *syncEngine) addSubscription(sub *Subscription, path string, encoded interface{}, key string) error {
	engine.mu.Lock()
	if engine.closed || engine.client.isClosed() {
		engine.mu.Unlock()
		return ErrClosed
	}
	query, ok := engine.queries[key]
	isNew := !ok
	if isNew {
		query = &syncQuery{
			id:   engine.nextQueryID,
			path: path,
			args: encoded,
			key:  key,
			subs: map[*Subscription]struct{}{},
		}
		engine.nextQueryID++
		engine.queries[key] = query
		engine.byID[query.id] = query
	}
	query.subs[sub] = struct{}{}
	sub.query = query
	if !engine.started {
		engine.started = true
		go engine.run()
	}
	engine.mu.Unlock()

	if isNew {
		engine.sendAdd(query)
	}
	return nil
}

// sendAdd sends the Add for a new query if the current connection does not
// already have it from its reconnect snapshot.
func (engine *syncEngine) sendAdd(query *syncQuery) {
	engine.writeMu.Lock()
	defer engine.writeMu.Unlock()
	engine.mu.Lock()
	conn := engine.conn
	if _, live := engine.queries[query.key]; !live {
		engine.mu.Unlock()
		return
	}
	if conn == nil || engine.closed || query.addedConn == conn {
		engine.mu.Unlock()
		return
	}
	query.addedConn = conn
	modification := engine.modifyQuerySetLocked([]map[string]interface{}{addModification(query)})
	engine.mu.Unlock()
	engine.writeLocked(conn, modification)
}

func (engine *syncEngine) removeSubscription(sub *Subscription) {
	engine.mu.Lock()
	query := sub.query
	if query == nil {
		engine.mu.Unlock()
		return
	}
	delete(query.subs, sub)
	last := len(query.subs) == 0
	if last {
		delete(engine.queries, query.key)
		delete(engine.byID, query.id)
	}
	engine.mu.Unlock()
	if !last {
		return
	}
	// Only a connection that received the Add needs the Remove; a
	// reconnect snapshot taken after the delete already excludes it.
	engine.writeMu.Lock()
	defer engine.writeMu.Unlock()
	engine.mu.Lock()
	conn := engine.conn
	if conn == nil || engine.closed || query.addedConn != conn {
		engine.mu.Unlock()
		return
	}
	modification := engine.modifyQuerySetLocked([]map[string]interface{}{
		{"type": "Remove", "queryId": query.id},
	})
	engine.mu.Unlock()
	engine.writeLocked(conn, modification)
}

// modifyQuerySetLocked builds a ModifyQuerySet message and advances the
// query-set version. Caller holds engine.mu.
func (engine *syncEngine) modifyQuerySetLocked(modifications []map[string]interface{}) map[string]interface{} {
	base := engine.querySetVersion
	engine.querySetVersion++
	return map[string]interface{}{
		"type":          "ModifyQuerySet",
		"baseVersion":   base,
		"newVersion":    engine.querySetVersion,
		"modifications": modifications,
	}
}

func addModification(query *syncQuery) map[string]interface{} {
	return map[string]interface{}{
		"type":    "Add",
		"queryId": query.id,
		"udfPath": query.path,
		"args":    []interface{}{query.args},
	}
}

// close shuts the engine down: socket closed, every subscription closed.
func (engine *syncEngine) close() {
	engine.mu.Lock()
	if engine.closed {
		engine.mu.Unlock()
		return
	}
	engine.closed = true
	close(engine.done)
	conn := engine.conn
	engine.conn = nil
	var subs []*Subscription
	for _, query := range engine.queries {
		for sub := range query.subs {
			subs = append(subs, sub)
		}
	}
	engine.queries = map[string]*syncQuery{}
	engine.byID = map[int]*syncQuery{}
	engine.mu.Unlock()

	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
	for _, sub := range subs {
		_ = sub.Close()
	}
}

// reauth re-sends Authenticate after SetAuth/SetAdminAuth/ClearAuth.
func (engine *syncEngine) reauth() {
	engine.writeMu.Lock()
	defer engine.writeMu.Unlock()
	engine.mu.Lock()
	conn := engine.conn
	if conn == nil || engine.closed {
		engine.mu.Unlock()
		return
	}
	message := engine.authenticateLocked()
	engine.mu.Unlock()
	engine.writeLocked(conn, message)
}

// authenticateLocked builds the Authenticate message for the client's
// current auth state and advances the identity version. Caller holds
// engine.mu; client auth is read under client.mu.
func (engine *syncEngine) authenticateLocked() map[string]interface{} {
	engine.client.mu.RLock()
	auth, adminKey, actingAs := engine.client.auth, engine.client.adminKey, engine.client.actingAs
	engine.client.mu.RUnlock()

	base := engine.identityVersion
	engine.identityVersion++
	message := map[string]interface{}{
		"type":        "Authenticate",
		"baseVersion": base,
	}
	switch {
	case adminKey != "":
		message["tokenType"] = "Admin"
		message["value"] = adminKey
		if actingAs != nil {
			message["impersonating"] = actingAs
		}
	case auth != "":
		message["tokenType"] = "User"
		message["value"] = auth
	default:
		message["tokenType"] = "None"
	}
	return message
}

func (engine *syncEngine) hasAuth() bool {
	engine.client.mu.RLock()
	defer engine.client.mu.RUnlock()
	return engine.client.auth != "" || engine.client.adminKey != ""
}

func (engine *syncEngine) syncURL() (string, error) {
	parsed, err := url.Parse(engine.client.URI)
	if err != nil {
		return "", err
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("convex URI scheme %q cannot be used for sync", parsed.Scheme)
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/api/" + syncClientVersion + "/sync"
	return parsed.String(), nil
}

func (engine *syncEngine) run() {
	backoff := engine.reconnectBackoff
	for {
		// Backoff resets only once a connection actually delivers a
		// message, so a server that accepts then immediately rejects
		// (for example bad auth) is not retried in a hot loop.
		err := engine.connectAndRead(func() { backoff = engine.reconnectBackoff })
		engine.mu.Lock()
		closed := engine.closed
		engine.conn = nil
		engine.mu.Unlock()
		if closed {
			return
		}
		if err != nil {
			engine.client.log.Error(subscribeScope, err)
			engine.mu.Lock()
			engine.lastCloseReason = err.Error()
			engine.mu.Unlock()
		}
		select {
		case <-engine.done:
			return
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

func (engine *syncEngine) connectAndRead(onConnect func()) error {
	syncURL, err := engine.syncURL()
	if err != nil {
		return err
	}
	// A per-request HTTP timeout would kill the long-lived socket, so
	// dial with a clone that has none; the dial context bounds setup.
	httpClient := *engine.client.httpClient
	httpClient.Timeout = 0
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, _, err := websocket.Dial(ctx, syncURL, &websocket.DialOptions{
		HTTPClient: &httpClient,
		HTTPHeader: http.Header{"Convex-Client": []string{"go-lib-convex/0.1.0"}},
	})
	cancel()
	if err != nil {
		return fmt.Errorf("convex sync dial: %w", err)
	}
	conn.SetReadLimit(64 << 20)

	// Hold writeMu across publishing the connection and writing the
	// handshake, so a concurrent subscribe/remove/reauth cannot write a
	// versioned message ahead of the snapshot it builds on.
	engine.writeMu.Lock()
	engine.mu.Lock()
	if engine.closed {
		engine.mu.Unlock()
		engine.writeMu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil
	}
	engine.conn = conn
	engine.querySetVersion = 0
	engine.identityVersion = 0
	connectionCount := engine.connectionCount
	engine.connectionCount++
	lastCloseReason := engine.lastCloseReason
	// Snapshot live queries; subscribes after this point send their own Add.
	var modifications []map[string]interface{}
	for _, query := range engine.queries {
		query.addedConn = conn
		modifications = append(modifications, addModification(query))
	}
	var authMessage map[string]interface{}
	if engine.hasAuth() {
		authMessage = engine.authenticateLocked()
	}
	querySetMessage := engine.modifyQuerySetLocked(modifications)
	engine.mu.Unlock()

	engine.writeLocked(conn, map[string]interface{}{
		"type":            "Connect",
		"sessionId":       engine.sessionID,
		"connectionCount": connectionCount,
		"lastCloseReason": lastCloseReason,
		"clientTs":        time.Now().UnixMilli(),
	})
	if authMessage != nil {
		engine.writeLocked(conn, authMessage)
	}
	engine.writeLocked(conn, querySetMessage)
	engine.writeMu.Unlock()

	// Heartbeat: a failed ping closes the socket so the read loop exits
	// and the reconnect path resubscribes.
	pingDone := make(chan struct{})
	defer close(pingDone)
	go engine.heartbeat(conn, pingDone)

	progressed := false
	for {
		_, raw, err := conn.Read(context.Background())
		if err != nil {
			_ = conn.Close(websocket.StatusAbnormalClosure, "")
			return err
		}
		if !progressed {
			progressed = true
			onConnect()
		}
		engine.handleMessage(raw)
	}
}

// heartbeat pings the socket; a failed ping closes it so the read loop
// exits and the reconnect path resubscribes.
func (engine *syncEngine) heartbeat(conn *websocket.Conn, pingDone chan struct{}) {
	ticker := time.NewTicker(engine.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-pingDone:
			return
		case <-engine.done:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := conn.Ping(ctx)
			cancel()
			if err != nil {
				_ = conn.Close(websocket.StatusAbnormalClosure, "")
				return
			}
		}
	}
}

func (engine *syncEngine) write(conn *websocket.Conn, message map[string]interface{}) {
	engine.writeMu.Lock()
	defer engine.writeMu.Unlock()
	engine.writeLocked(conn, message)
}

// writeLocked writes one message; caller holds writeMu.
func (engine *syncEngine) writeLocked(conn *websocket.Conn, message map[string]interface{}) {
	raw, err := json.Marshal(message)
	if err != nil {
		engine.client.log.Error(subscribeScope, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		engine.client.log.Error(subscribeScope, err)
		_ = conn.Close(websocket.StatusAbnormalClosure, "")
	}
}

type serverMessage struct {
	Type          string `json:"type"`
	ErrorMessage  string `json:"errorMessage"`
	Modifications []struct {
		Type         string          `json:"type"`
		QueryID      int             `json:"queryId"`
		Value        json.RawMessage `json:"value"`
		ErrorMessage string          `json:"errorMessage"`
		ErrorData    json.RawMessage `json:"errorData"`
		LogLines     []string        `json:"logLines"`
	} `json:"modifications"`
}

func (engine *syncEngine) handleMessage(raw []byte) {
	var message serverMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		engine.client.log.Error(subscribeScope, fmt.Errorf("convex sync message: %w", err))
		return
	}
	switch message.Type {
	case "Transition":
		for _, modification := range message.Modifications {
			engine.handleModification(modification.Type, modification.QueryID,
				modification.Value, modification.ErrorMessage, modification.ErrorData, modification.LogLines)
		}
	case "Ping":
		// Application-level server heartbeat; the protocol has no Pong
		// reply, receiving it is the keepalive.
	case "FatalError", "AuthError":
		err := &Error{Message: message.ErrorMessage}
		if err.Message == "" {
			err.Message = message.Type
		}
		engine.client.log.Error(subscribeScope, err)
		// Deliver to subscribers so a bad key is visible in-band, then
		// drop the socket: the reconnect path resubscribes, which also
		// picks up corrected auth from SetAuth/SetAdminAuth.
		engine.mu.Lock()
		conn := engine.conn
		var subs []*Subscription
		for _, query := range engine.queries {
			for sub := range query.subs {
				subs = append(subs, sub)
			}
		}
		engine.mu.Unlock()
		for _, sub := range subs {
			sub.deliver(Update{Err: err})
		}
		if conn != nil {
			_ = conn.Close(websocket.StatusAbnormalClosure, "")
		}
	default:
		// MutationResponse/ActionResponse and future message types are not
		// used by subscriptions; ignore rather than fail the socket.
	}
}

func (engine *syncEngine) handleModification(kind string, queryID int, value json.RawMessage, errorMessage string, errorData json.RawMessage, logLines []string) {
	engine.mu.Lock()
	query := engine.byID[queryID]
	var subs []*Subscription
	if query != nil {
		for sub := range query.subs {
			subs = append(subs, sub)
		}
	}
	engine.mu.Unlock()
	if query == nil {
		return
	}
	for _, line := range logLines {
		engine.client.log.Out(subscribeScope, line)
	}

	var update Update
	switch kind {
	case "QueryUpdated":
		decoded, err := decodeRaw(value)
		if err != nil {
			engine.client.log.Error(subscribeScope, err)
			update = Update{Err: err}
		} else {
			update = Update{Value: decoded}
		}
	case "QueryFailed":
		fnErr := &Error{Message: errorMessage}
		if len(errorData) > 0 {
			if data, err := decodeRaw(errorData); err == nil {
				fnErr.Data = data
			}
		}
		// A function error is an expected outcome, delivered not logged.
		update = Update{Err: fnErr}
	case "QueryRemoved":
		return
	default:
		return
	}
	for _, sub := range subs {
		sub.deliver(update)
	}
}
