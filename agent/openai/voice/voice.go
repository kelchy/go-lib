// Package voice is the OpenAI Realtime connector for the voice
// layer: it implements voice.Session over the Realtime WebSocket API,
// so a project plugs an OpenAI speech-to-speech model into the same
// session interface as the other voice providers:
//
//	client, err := openaivoice.New("", "gpt-realtime")
//	session, err := client.Connect(ctx, voice.Config{
//	        Instructions: "You are a support agent.",
//	        Voice:        "marin",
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
// Logging follows the other modules: uppercase AGENT_VOICE_OPENAI_*
// scopes through github.com/kelchy/go-lib/log.
package voice

import (
	"net/http"

	"github.com/kelchy/go-lib/agent/internal/realtime"
)

// DefaultModel is the model New uses when model is empty, so a
// project only names a model in code when it wants a different one.
const DefaultModel = "gpt-realtime"

// Client is an OpenAI Realtime voice connector. It is safe for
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

// New constructs the OpenAI Realtime connector for model. An empty
// model uses DefaultModel; an empty apiKey falls back to OPENAI_API_KEY.
func New(apiKey, model string, opts ...Option) (*Client, error) {
	return realtime.New(realtime.Provider{
		Name:         "openai",
		DefaultModel: DefaultModel,
		Endpoint:     "wss://api.openai.com/v1/realtime",
		EnvKeys:      []string{"OPENAI_API_KEY"},
		Flavor:       realtime.OpenAI,
		LogScope:     "AGENT_VOICE_OPENAI",
	}, apiKey, model, opts...)
}
