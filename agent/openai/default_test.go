package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kelchy/go-lib/agent"
)

func TestDefaultResponsesHarness(t *testing.T) {
	for _, modelName := range []string{"", " \t\n", DefaultModel, "gpt-6.2-sol", " gpt-6.2-sol "} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("model=%q/stream=%t", modelName, streaming), func(t *testing.T) {
				var requests, calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body := decodeRequest(t, r)
					if r.URL.Path != "/v1/responses" || body["model"] != "gpt-6.2-sol" || body["store"] != false || body["max_output_tokens"] != float64(4096) {
						t.Errorf("path = %s, body = %v", r.URL.Path, body)
					}
					if (body["stream"] == true) != streaming {
						t.Errorf("stream = %v", body["stream"])
					}
					output := answerOutput
					if requests.Add(1) == 1 {
						output = loopOutput
					} else {
						items := inputItems(t, body)
						assertJSON(t, items[1], reasoningItem)
					}
					writeResult(w, streaming, "completed", output, "")
				}))
				defer server.Close()
				client, err := New("test-key", modelName, WithBaseURL(server.URL+"/v1"), WithLogger("empty"))
				if err != nil {
					t.Fatal(err)
				}
				var model agent.Model = client
				sm := &streamModel{client: client}
				if streaming {
					model = sm
				}
				harness, err := agent.New(model, agent.WithTools(loopTools(&calls)...), agent.WithLogger("empty"))
				if err != nil {
					t.Fatal(err)
				}
				result, err := harness.Run(context.Background(), "look up 42")
				if err != nil || result.Text != "All done." || result.Steps != 2 || calls.Load() != 2 || requests.Load() != 2 {
					t.Fatalf("result = %+v, calls = %d, requests = %d, error = %v", result, calls.Load(), requests.Load(), err)
				}
				if streaming && sm.deltas.String() != "delta textdelta text" {
					t.Fatalf("deltas = %q", sm.deltas.String())
				}
			})
		}
	}
}

func TestDefaultResponsesConfiguredOptions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeRequest(t, r)
		if r.URL.Path != "/responses" || body["model"] != "gpt-6.2-sol" || body["temperature"] != 0.5 || body["max_output_tokens"] != float64(123) {
			t.Errorf("path = %s, body = %v", r.URL.Path, body)
		}
		assertJSON(t, body["reasoning"], `{"effort":"none"}`)
		writeResult(w, false, "completed", answerOutput, "")
	}))
	defer server.Close()
	client, err := New("test-key", "", WithBaseURL(server.URL), WithLogger("empty"), WithTemperature(0.5), WithReasoningEffort("none"), WithMaxTokens(123))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Complete(context.Background(), simpleRequest()); err != nil {
		t.Fatal(err)
	}
}

func TestNamedModelAPISelection(t *testing.T) {
	for _, name := range []string{"some-model", "gpt-5.4-mini"} {
		for _, responsesAPI := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/responses=%t", name, responsesAPI), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if responsesAPI {
						if r.URL.Path != "/responses" {
							t.Errorf("path = %s", r.URL.Path)
						}
						body := decodeRequest(t, r)
						if body["model"] != name || body["store"] != false {
							t.Errorf("body = %v", body)
						}
						writeResult(w, false, "completed", answerOutput, "")
						return
					}
					raw, err := io.ReadAll(r.Body)
					want := `{"messages":[{"content":"hello","role":"user"}],"model":"` + name + `","max_completion_tokens":4096}`
					if err != nil || r.URL.Path != "/chat/completions" || string(raw) != want {
						t.Errorf("path = %s, body = %s, error = %v", r.URL.Path, raw, err)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, completionJSON)
				}))
				defer server.Close()
				opts := []Option{WithBaseURL(server.URL), WithLogger("empty")}
				if responsesAPI {
					opts = append(opts, WithResponsesAPI())
				}
				client, err := New("test-key", name, opts...)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := client.Complete(context.Background(), simpleRequest()); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
