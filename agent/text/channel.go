package text

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kelchy/go-lib/common"
)

// stdinChannel adapts a reader/writer pair (stdin/stdout) to Channel.
type stdinChannel struct {
	scanner *bufio.Scanner
	out     io.Writer
	prompt  string
	mu      sync.Mutex
}

// StdinOption configures NewStdinChannel.
type StdinOption func(*stdinChannel)

// WithPrompt sets the prompt printed before each read. Empty prints
// nothing.
func WithPrompt(prompt string) StdinOption {
	return func(c *stdinChannel) { c.prompt = prompt }
}

// NewStdinChannel returns a Channel over in/out, one message per
// line. EOF on in ends the channel.
func NewStdinChannel(in io.Reader, out io.Writer, opts ...StdinOption) Channel {
	c := &stdinChannel{scanner: bufio.NewScanner(in), out: out, prompt: "\nyou> "}
	c.scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *stdinChannel) ReadMessage(_ context.Context) (Message, error) {
	if c.prompt != "" {
		_, _ = fmt.Fprint(c.out, c.prompt)
	}
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return Message{}, err
		}
		return Message{}, io.EOF
	}
	return Message{Text: strings.TrimSpace(c.scanner.Text())}, nil
}

func (c *stdinChannel) WriteMessage(_ context.Context, msg Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := fmt.Fprintf(c.out, "\nagent> %s\n", msg.Text)
	return err
}

// Environment variables read by NewRESTChannel when arguments are
// empty, following the library env-default pattern.
const (
	EnvGatewayURL    = "TEXT_GATEWAY_URL"
	EnvGatewayAPIKey = "TEXT_GATEWAY_API_KEY"
)

// restChannel is a generic messaging-gateway REST client: outbound
// messages POST as JSON to the gateway, inbound messages arrive on
// WebhookHandler and queue in an inbox ReadMessage drains. The
// gateway owns the provider (SMS, RCS, iMessage); this channel only
// speaks the gateway's REST shape:
//
//	POST {baseURL}{sendPath}   {"to":"...","text":"...","metadata":{...}}
//	POST (webhook, inbound)    {"id":"...","from":"...","text":"...","metadata":{...}}
type restChannel struct {
	baseURL     string
	apiKey      string
	sendPath    string
	authHdr     string
	to          string
	client      *http.Client
	observer    common.Observer
	inbox       chan Message
	burstConfig BurstConfig
}

// RESTOption configures NewRESTChannel.
type RESTOption func(*restChannel)

// WithSendPath sets the outbound path appended to the base URL.
// Default "/messages".
func WithSendPath(path string) RESTOption {
	return func(c *restChannel) { c.sendPath = path }
}

// WithAuthHeader sets the header carrying the API key.
// Default "Authorization" with a "Bearer <key>" value; any other
// header carries the raw key.
func WithAuthHeader(header string) RESTOption {
	return func(c *restChannel) { c.authHdr = header }
}

// WithRecipient sets the default "to" for outbound messages when
// Message.Metadata has no "to"/"sender" entry.
func WithRecipient(to string) RESTOption {
	return func(c *restChannel) { c.to = to }
}

// WithHTTPClient uses a custom HTTP client (timeouts, transport
// policy).
func WithHTTPClient(client *http.Client) RESTOption {
	return func(c *restChannel) { c.client = client }
}

// WithQuietPeriod groups inbound texts per sender after d of silence. Zero
// preserves immediate delivery, including commands. Negative values are invalid.
// The first ReadMessage context owns the reader and timers; cancel it when done.
func WithQuietPeriod(d time.Duration) RESTOption {
	return func(c *restChannel) { c.burstConfig.QuietPeriod = d }
}

// NewRESTChannel builds a REST gateway channel. Empty baseURL/apiKey
// fall back to TEXT_GATEWAY_URL / TEXT_GATEWAY_API_KEY. Mount
// WebhookHandler on the project's HTTP server for inbound messages.
func NewRESTChannel(baseURL, apiKey string, opts ...RESTOption) (*RESTChannel, error) {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv(EnvGatewayURL)
	}
	if apiKey == "" {
		apiKey = os.Getenv(EnvGatewayAPIKey)
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("text rest channel requires gateway URL (argument or " + EnvGatewayURL + ")")
	}
	c := &restChannel{
		baseURL:  strings.TrimRight(baseURL, "/"),
		apiKey:   apiKey,
		sendPath: "/messages",
		authHdr:  "Authorization",
		client:   &http.Client{Timeout: 30 * time.Second},
		inbox:    make(chan Message, 64),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.burstConfig.QuietPeriod < 0 {
		return nil, errors.New("text quiet period must not be negative")
	}
	return &RESTChannel{restChannel: c}, nil
}

// RESTChannel is the exported handle for the REST gateway channel:
// a Channel plus its inbound WebhookHandler.
type RESTChannel struct {
	*restChannel
	once   sync.Once
	reader Channel
}

// ReadMessage returns inbound messages, grouped when WithQuietPeriod is set.
// Construction alone starts no background work. Cancel the first read context
// to release grouping resources; subsequent contexts only cancel their wait.
func (c *RESTChannel) ReadMessage(ctx context.Context) (Message, error) {
	if c.burstConfig.QuietPeriod == 0 {
		return c.restChannel.ReadMessage(ctx)
	}
	c.once.Do(func() { c.reader = newBurstChannel(ctx, c.restChannel, c.burstConfig) })
	return c.reader.ReadMessage(ctx)
}

type restOutbound struct {
	To       string            `json:"to,omitempty"`
	Text     string            `json:"text"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

type restInbound struct {
	ID       string            `json:"id,omitempty"`
	From     string            `json:"from,omitempty"`
	Text     string            `json:"text"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ReadMessage returns the next inbound webhook message.
func (c *restChannel) ReadMessage(ctx context.Context) (Message, error) {
	select {
	case <-ctx.Done():
		return Message{}, ctx.Err()
	case msg := <-c.inbox:
		return msg, nil
	}
}

var randRead = rand.Read

// idempotencyKey resolves the Idempotency-Key for one send:
// Metadata["idempotency_key"] if the app sets it, else Message.ID,
// else a new random key, so a gateway that honours the header
// never delivers one send twice and apps need not set a key.
func idempotencyKey(msg Message) (string, error) {
	if key := msg.Metadata["idempotency_key"]; key != "" {
		return key, nil
	}
	if msg.ID != "" {
		return msg.ID, nil
	}
	var b [16]byte
	if _, err := randRead(b[:]); err != nil {
		return "", fmt.Errorf("text gateway send: idempotency key: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// WriteMessage POSTs one outbound message to the gateway. The
// recipient comes from Metadata["to"], else Metadata["sender"]
// (reply), else the WithRecipient default. Every send carries an
// Idempotency-Key header (see idempotencyKey). With WithObserver the
// send is observed (client span, duration histogram, trace context
// injected); ctx parents the span, so Bridge passing the turn's
// session context joins the send to the turn's trace. ctx can be
// nil.
func (c *restChannel) WriteMessage(ctx context.Context, msg Message) error {
	to := msg.Metadata["to"]
	if to == "" {
		to = msg.Metadata["sender"]
	}
	if to == "" {
		to = c.to
	}
	body, _ := json.Marshal(restOutbound{To: to, Text: msg.Text, Metadata: msg.Metadata}) // strings only, cannot fail
	target := c.baseURL + c.sendPath
	started := time.Now()
	ctx, span := c.startSpan(ctx, target)
	status := 0
	var reqErr error
	defer func() { c.finishSpan(ctx, span, status, started, reqErr) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		reqErr = err
		return err
	}
	key, err := idempotencyKey(msg)
	if err != nil {
		reqErr = err
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	if c.apiKey != "" {
		value := c.apiKey
		if strings.EqualFold(c.authHdr, "Authorization") {
			value = "Bearer " + value
		}
		req.Header.Set(c.authHdr, value)
	}
	c.inject(ctx, req.Header)
	resp, err := c.client.Do(req)
	if err != nil {
		reqErr = err
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	status = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("text gateway send: %s: %s", resp.Status, strings.TrimSpace(string(snippet)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// WebhookHandler receives inbound gateway messages as JSON and
// queues them for ReadMessage. Mount it on the project's server,
// for example mux.Handle("/webhook", channel.WebhookHandler()).
func (c *restChannel) WebhookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in restInbound
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		metadata := in.Metadata
		if metadata == nil {
			metadata = map[string]string{}
		}
		if in.From != "" {
			metadata["sender"] = in.From
		}
		select {
		case c.inbox <- Message{ID: in.ID, Text: in.Text, Metadata: metadata}:
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "inbox full", http.StatusServiceUnavailable)
		}
	})
}
