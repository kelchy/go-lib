// Package voice is the Grok realtime voice connector: it implements
// voice.Session over the xAI realtime WebSocket API, which speaks
// the same event protocol as OpenAI Realtime, so a project plugs a
// Grok speech-to-speech model into the same session interface as the
// other voice providers:
//
//	client, err := grokvoice.New("", "grok-voice-latest")
//	session, err := client.Connect(ctx, voice.Config{
//	        Instructions: "You are a support agent.",
//	        Voice:        "eve",
//	        Tools:        tools,
//	})
//
// Audio is PCM16 24 kHz both ways on the wire; Config formats convert
// at the edges, so a telephony transport can stay in G.711. Server
// voice-activity detection handles turn-taking and barge-in; tool
// calls execute through the config's agent.Tool values.
//
// This is a library, not a server: it owns no listener or call state.
//
// Logging follows the other modules: uppercase AGENT_VOICE_GROK_*
// scopes through github.com/kelchy/go-lib/log.
package voice

import (
	"net/http"

	"github.com/kelchy/go-lib/agent/internal/realtime"
)

// DefaultModel is the model New uses when model is empty, so a
// project only names a model in code when it wants a different one.
const DefaultModel = "grok-voice-latest"

// Client is a Grok realtime voice connector. It is safe for
// concurrent use; per-conversation state lives in the session.
type Client = realtime.Client

// Option configures a Client at construction.
type Option = realtime.Option

// WithBaseURL overrides the WebSocket endpoint (proxies, tests).
func WithBaseURL(url string) Option { return realtime.WithBaseURL(url) }

// WithHTTPClient uses a custom HTTP client for the handshake.
func WithHTTPClient(client *http.Client) Option { return realtime.WithHTTPClient(client) }

// WithLogger changes the logger mode.
func WithLogger(logType string) Option { return realtime.WithLogger(logType) }

// New constructs the Grok realtime connector for model. An empty
// model uses DefaultModel; an empty apiKey falls back to XAI_API_KEY.
func New(apiKey, model string, opts ...Option) (*Client, error) {
	return realtime.New(realtime.Provider{
		Name:         "grok",
		DefaultModel: DefaultModel,
		Endpoint:     "wss://api.x.ai/v1/realtime",
		EnvKeys:      []string{"XAI_API_KEY"},
		Flavor:       realtime.Grok,
		LogScope:     "AGENT_VOICE_GROK",
	}, apiKey, model, opts...)
}
