package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/anthropic"
	"github.com/kelchy/go-lib/agent/fallback"
	"github.com/kelchy/go-lib/agent/gemini"
	"github.com/kelchy/go-lib/common"
	"github.com/openai/openai-go/v3/responses"
)

const reasoningItem = `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"opaque-reasoning-253","vendor_field":{"keep":true}}`
const commentaryItem = `{"id":"msg_1","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"Checking. ","annotations":[]}]}`
const firstCallItem = `{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"id\":\"42\"}","status":"completed"}`
const secondCallItem = `{"id":"fc_2","type":"function_call","call_id":"call_2","name":"ping","arguments":"","status":"completed"}`
const unknownItem = `{"id":"future_1","type":"future_output","data":"keep-me","arguments":{"future":true}}`
const loopOutput = `[` + reasoningItem + `,` + commentaryItem + `,` + firstCallItem + `,` + unknownItem + `,` + secondCallItem + `]`
const answerOutput = `[{"id":"msg_2","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"All ","annotations":[]},{"type":"output_text","text":"done.","annotations":[]}]}]`

func responseBody(status, output, extra string) string {
	return `{"id":"resp_1","object":"response","model":"test-model","status":"` + status + `","output":` + output + `,"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}` + extra + `}`
}

func streamEvent(kind, fields string) string {
	return `event: ` + kind + "\ndata: {\"type\":\"" + kind + `"` + fields + "}\n\n"
}

func writeResult(w http.ResponseWriter, streaming bool, status, output, extra string) {
	body := responseBody(status, output, extra)
	if !streaming {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// Added reasoning is deliberately incomplete and must never be replayed.
	_, _ = io.WriteString(w, streamEvent("response.output_item.added", `,"output_index":0,"item":{"type":"reasoning","encrypted_content":"unfinished"}`))
	_, _ = io.WriteString(w, streamEvent("response.output_text.delta", `,"delta":"delta text"`))
	_, _ = io.WriteString(w, streamEvent("response."+status, `,"response":`+body))
}

func responseClient(t *testing.T, handler http.HandlerFunc, opts ...Option) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	options := []Option{WithResponsesAPI(), WithBaseURL(server.URL + "/gateway/v1"), WithLogger("empty")}
	options = append(options, opts...)
	client, err := New("test-key", "test-model", options...)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func decodeRequest(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Error(err)
	}
	return body
}

func inputItems(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	var items []map[string]any
	raw, err := json.Marshal(body["input"])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatal(err)
	}
	return items
}

func assertJSON(t *testing.T, got any, want string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("JSON = %s, want %s", raw, want)
	}
}

func simpleRequest() agent.Request {
	return agent.Request{Messages: []agent.Message{{Role: agent.RoleUser, Content: "hello"}}}
}

type streamModel struct {
	client *Client
	deltas strings.Builder
}

func (m *streamModel) Complete(ctx context.Context, req agent.Request) (agent.Response, error) {
	return m.client.CompleteStream(ctx, req, func(delta string) error {
		m.deltas.WriteString(delta)
		return nil
	})
}

type jsonMemory struct{ raw []byte }

func (m *jsonMemory) Load(context.Context, string) ([]agent.Message, error) {
	var messages []agent.Message
	if len(m.raw) == 0 {
		return nil, nil
	}
	err := json.Unmarshal(m.raw, &messages)
	return messages, err
}

func (m *jsonMemory) Save(_ context.Context, _ string, messages []agent.Message) error {
	var err error
	m.raw, err = json.Marshal(messages)
	return err
}

func loopTools(calls *atomic.Int32) []agent.Tool {
	return []agent.Tool{
		agent.FuncTool{ToolName: "lookup", ToolDescription: "find an item", ToolSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"optional":{"type":"string"}},"required":["id"]}`), Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			calls.Add(1)
			return "found", nil
		}},
		agent.FuncTool{ToolName: "ping", Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			calls.Add(1)
			return "pong", nil
		}},
	}
}

func TestResponsesHarnessLoopAndSavedTurns(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, storage := range []string{"memory", "json"} {
			t.Run(fmt.Sprintf("stream=%t/%s", streaming, storage), func(t *testing.T) {
				bodies := make(chan map[string]any, 3)
				var requests, calls atomic.Int32
				client := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/gateway/v1/responses" || r.Header.Get("Authorization") != "Bearer test-key" {
						t.Errorf("path/auth = %s / %s", r.URL.Path, r.Header.Get("Authorization"))
					}
					bodies <- decodeRequest(t, r)
					output := answerOutput
					if requests.Add(1) == 1 {
						output = loopOutput
					}
					writeResult(w, streaming, "completed", output, "")
				}, WithMaxTokens(123), WithTemperature(0.5), WithReasoningEffort("high"))
				var model agent.Model = client
				sm := &streamModel{client: client}
				if streaming {
					model = sm
				}
				var memory agent.Memory = agent.NewInMemoryMemory()
				if storage == "json" {
					memory = &jsonMemory{}
				}
				harness, err := agent.New(model, agent.WithSystemPrompt("be brief"), agent.WithMemory(memory), agent.WithTools(loopTools(&calls)...), agent.WithLogger("empty"))
				if err != nil {
					t.Fatal(err)
				}
				result, err := harness.RunSession(context.Background(), "session", "look up 42")
				if err != nil || result.Text != "All done." || result.Steps != 2 || calls.Load() != 2 || result.Usage != (agent.Usage{InputTokens: 22, OutputTokens: 14}) {
					t.Fatalf("result = %+v, calls = %d, error = %v", result, calls.Load(), err)
				}
				if streaming && sm.deltas.String() != "delta textdelta text" {
					t.Fatalf("deltas = %q", sm.deltas.String())
				}
				loaded, err := memory.Load(context.Background(), "session")
				if err != nil || len(loaded[1].ProviderData) == 0 || len(loaded[4].ProviderData) == 0 {
					t.Fatalf("saved history = %+v, %v", loaded, err)
				}
				for _, call := range loaded[1].ToolCalls {
					if len(call.Signature) != 0 {
						t.Fatal("reasoning was placed in a tool signature")
					}
				}
				result, err = harness.RunSession(context.Background(), "session", "and now?")
				if err != nil || result.Text != "All done." || calls.Load() != 2 {
					t.Fatalf("continued result = %+v, %v", result, err)
				}
				first, second, third := <-bodies, <-bodies, <-bodies
				for _, body := range []map[string]any{first, second, third} {
					if body["store"] != false || body["model"] != "test-model" || body["max_output_tokens"] != float64(123) || body["temperature"] != 0.5 {
						t.Fatalf("request = %v", body)
					}
					assertJSON(t, body["reasoning"], `{"effort":"high"}`)
					for _, key := range []string{"instructions", "previous_response_id", "include", "max_completion_tokens", "provider_data"} {
						if _, exists := body[key]; exists {
							t.Fatalf("unexpected %s: %v", key, body)
						}
					}
					if (body["stream"] == true) != streaming {
						t.Fatalf("stream = %v", body["stream"])
					}
					items := inputItems(t, body)
					assertJSON(t, items[0], `{"role":"system","content":"be brief"}`)
				}
				tools := first["tools"].([]any)
				assertJSON(t, tools[0], `{"type":"function","name":"lookup","description":"find an item","strict":false,"parameters":{"type":"object","properties":{"id":{"type":"string"},"optional":{"type":"string"}},"required":["id"]}}`)
				assertJSON(t, tools[1], `{"type":"function","name":"ping","description":"","strict":false,"parameters":{"type":"object","properties":{}}}`)
				secondItems := inputItems(t, second)
				assertJSON(t, secondItems[2:7], loopOutput)
				assertJSON(t, secondItems[7:], `[{"type":"function_call_output","call_id":"call_1","output":"found"},{"type":"function_call_output","call_id":"call_2","output":"pong"}]`)
				thirdItems := inputItems(t, third)
				assertJSON(t, thirdItems[2:7], loopOutput)
				assertJSON(t, thirdItems[9:10], answerOutput)
			})
		}
	}
}

func TestResponsesTerminalResults(t *testing.T) {
	text := `[{"type":"message","content":[{"type":"output_text","text":"partial"}]}]`
	withCall := `[` + reasoningItem + `,{"type":"message","content":[{"type":"output_text","text":"partial"}]},` + firstCallItem + `]`
	cases := []struct {
		name, status, output, extra, content, stop, errorText string
	}{
		{"text length", "incomplete", text, `,"incomplete_details":{"reason":"max_output_tokens"}`, "partial", "length", ""},
		{"reasoning only", "incomplete", `[` + reasoningItem + `]`, `,"incomplete_details":{"reason":"max_output_tokens"}`, "", "", "max_output_tokens"},
		{"empty length", "incomplete", `[]`, `,"incomplete_details":{"reason":"max_output_tokens"}`, "", "", "max_output_tokens"},
		{"length with calls", "incomplete", withCall, `,"incomplete_details":{"reason":"max_output_tokens"}`, "partial", "", "max_output_tokens"},
		{"calls only", "incomplete", `[` + firstCallItem + `]`, `,"incomplete_details":{"reason":"max_output_tokens"}`, "", "", "max_output_tokens"},
		{"truncated call", "incomplete", `[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{"},{"type":"message","content":[{"type":"output_text","text":"partial"}]}]`, `,"incomplete_details":{"reason":"max_output_tokens"}`, "partial", "", "max_output_tokens"},
		{"filter", "incomplete", withCall, `,"incomplete_details":{"reason":"content_filter"}`, "partial", "", "content_filter"},
		{"unknown incomplete", "incomplete", text, `,"incomplete_details":{"reason":"vendor_limit"}`, "partial", "", "vendor_limit"},
		{"failed", "failed", withCall, `,"error":{"code":"server_error","message":"try later"}`, "partial", "", "server_error: try later"},
		{"cancelled", "cancelled", text, "", "partial", "", "not completed: cancelled"},
		{"in progress", "in_progress", text, "", "partial", "", "not completed: in_progress"},
		{"refusal", "completed", `[{"type":"message","content":[{"type":"refusal","refusal":"cannot help"}]}]`, "", "cannot help", "refusal", ""},
		{"unknown output", "completed", `[` + unknownItem + `]`, "", "", "stop", ""},
	}
	for _, tc := range cases {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, streaming), func(t *testing.T) {
				client := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
					// A non-terminal status inside a terminal event is still rejected.
					if streaming && (tc.status == "in_progress" || tc.status == "cancelled") {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, streamEvent("response.completed", `,"response":`+responseBody(tc.status, tc.output, tc.extra)))
						return
					}
					writeResult(w, streaming, tc.status, tc.output, tc.extra)
				})
				var resp agent.Response
				var err error
				if streaming {
					resp, err = client.CompleteStream(context.Background(), simpleRequest(), nil)
				} else {
					resp, err = client.Complete(context.Background(), simpleRequest())
				}
				if (err != nil) != (tc.errorText != "") || (err != nil && !strings.Contains(err.Error(), tc.errorText)) {
					t.Fatalf("error = %v, want %q", err, tc.errorText)
				}
				if resp.Message.Content != tc.content || resp.StopReason != tc.stop || len(resp.Message.ToolCalls) != 0 || len(resp.Message.ProviderData) != 0 || resp.Usage != (agent.Usage{InputTokens: 11, OutputTokens: 7}) {
					t.Fatalf("response = %+v", resp)
				}
			})
		}
	}
}

func TestResponsesLengthContinuesSavedSession(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			var requests atomic.Int32
			bodies := make(chan map[string]any, 2)
			client := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				bodies <- decodeRequest(t, r)
				if requests.Add(1) == 1 {
					writeResult(w, streaming, "incomplete", `[`+reasoningItem+`,{"type":"message","content":[{"type":"output_text","text":"partial"}]}]`, `,"incomplete_details":{"reason":"max_output_tokens"}`)
				} else {
					writeResult(w, streaming, "completed", answerOutput, "")
				}
			})
			var model agent.Model = client
			if streaming {
				model = &streamModel{client: client}
			}
			memory := &jsonMemory{}
			h, err := agent.New(model, agent.WithMemory(memory), agent.WithLogger("empty"))
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.RunSession(context.Background(), "session", "start")
			if err != nil || result.Text != "partial" || len(result.Messages[1].ProviderData) != 0 {
				t.Fatalf("length result = %+v, %v", result, err)
			}
			result, err = h.RunSession(context.Background(), "session", "continue")
			if err != nil || result.Text != "All done." {
				t.Fatalf("continued result = %+v, %v", result, err)
			}
			<-bodies
			assertJSON(t, inputItems(t, <-bodies), `[{"role":"user","content":"start"},{"role":"assistant","content":"partial"},{"role":"user","content":"continue"}]`)
		})
	}
}

func TestResponsesReplayIgnoresIncompatibleOrEditedData(t *testing.T) {
	bodies := make(chan map[string]any, 1)
	client := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		bodies <- decodeRequest(t, r)
		writeResult(w, false, "completed", answerOutput, "")
	})
	var original responses.Response
	if err := json.Unmarshal([]byte(responseBody("completed", loopOutput, "")), &original); err != nil {
		t.Fatal(err)
	}
	response, err := client.responsesResult(&original)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"model", "host", "format", "corrupt", "bad item", "scalar item", "missing type", "bad reasoning", "bad call", "content", "call id", "call name", "arguments", "signature", "removed call"} {
		t.Run(tc, func(t *testing.T) {
			message := response.Message
			message.ToolCalls = append([]agent.ToolCall(nil), message.ToolCalls...)
			var envelope responsesEnvelope
			if err := json.Unmarshal(message.ProviderData, &envelope); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "model":
				envelope.Model = "another-model"
			case "host":
				envelope.Host = "another.example"
			case "format":
				envelope.Format = "foreign.v1"
			case "bad item":
				envelope.Output = []json.RawMessage{json.RawMessage(`{"type":"message","content":42}`)}
			case "scalar item":
				envelope.Output = []json.RawMessage{json.RawMessage(`42`)}
			case "missing type":
				envelope.Output = []json.RawMessage{json.RawMessage(`{}`)}
			case "bad reasoning":
				envelope.Output = []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":42}`)}
			case "bad call":
				envelope.Output = []json.RawMessage{json.RawMessage(`{"type":"function_call","arguments":{}}`)}
			case "content":
				message.Content = "redacted"
			case "call id":
				message.ToolCalls[0].ID = "edited"
			case "call name":
				message.ToolCalls[0].Name = "edited"
			case "arguments":
				message.ToolCalls[0].Arguments = json.RawMessage(`{"id":"redacted"}`)
			case "signature":
				message.ToolCalls[0].Signature = []byte("foreign signature")
			case "removed call":
				message.ToolCalls = nil
			}
			message.ProviderData, _ = json.Marshal(envelope)
			if tc == "corrupt" {
				message.ProviderData = []byte("invalid data")
			}
			req := simpleRequest()
			req.Messages = append(req.Messages, message)
			if _, err := client.Complete(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			body := <-bodies
			raw, _ := json.Marshal(body)
			for _, secret := range []string{"opaque-reasoning-253", "phase", "vendor_field", "foreign signature", "unfinished"} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("stale/foreign data %q replayed: %s", secret, raw)
				}
			}
			items := inputItems(t, body)
			if items[1]["content"] != message.Content {
				t.Fatalf("edited content lost: %v", items)
			}
			if len(message.ToolCalls) > 0 && items[2]["call_id"] != message.ToolCalls[0].ID {
				t.Fatalf("edited tool call lost: %v", items)
			}
		})
	}
}

func TestResponsesValidationAndPlainHistory(t *testing.T) {
	bodies := make(chan map[string]any, 1)
	client := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		bodies <- decodeRequest(t, r)
		writeResult(w, false, "completed", `[]`, "")
	})
	for _, req := range []agent.Request{
		{}, {System: "system only"}, {Messages: []agent.Message{{Role: agent.RoleSystem, Content: "system"}}},
		{Messages: []agent.Message{{Role: "unsupported"}}},
		{Messages: []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{Name: "lookup", Arguments: json.RawMessage(`{`)}}}}},
		{Messages: simpleRequest().Messages, Tools: []agent.ToolSpec{{Name: "lookup", Schema: json.RawMessage(`{`)}}},
	} {
		_, want := client.params(req)
		for _, streaming := range []bool{false, true} {
			var err error
			if streaming {
				_, err = client.CompleteStream(context.Background(), req, nil)
			} else {
				_, err = client.Complete(context.Background(), req)
			}
			if want == nil || err == nil || err.Error() != want.Error() {
				t.Fatalf("validation = %v, want %v", err, want)
			}
		}
	}
	req := agent.Request{System: "first", Messages: []agent.Message{
		{Role: agent.RoleSystem, Content: "second"},
		{Role: agent.RoleUser, Content: "start", ProviderData: []byte("foreign user data")},
		{Role: agent.RoleAssistant, Content: "from another provider", ProviderData: []byte(`{"format":"other"}`), ToolCalls: []agent.ToolCall{{ID: "a", Name: "ping", Signature: []byte("foreign signature")}}},
		{Role: agent.RoleTool, ToolCallID: "a", Content: "failure", IsError: true},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "b", Name: "lookup", Arguments: json.RawMessage(`{}`)}}},
		{Role: agent.RoleTool, ToolCallID: "b", Content: "ok"},
		{Role: agent.RoleAssistant},
	}}
	if _, err := client.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	body := <-bodies
	for _, key := range []string{"reasoning", "temperature"} {
		if _, exists := body[key]; exists {
			t.Fatalf("default %s sent: %v", key, body)
		}
	}
	assertJSON(t, inputItems(t, body), `[{"role":"system","content":"first"},{"role":"system","content":"second"},{"role":"user","content":"start"},{"role":"assistant","content":"from another provider"},{"type":"function_call","call_id":"a","name":"ping","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"failure"},{"type":"function_call","call_id":"b","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"b","output":"ok"},{"role":"assistant","content":""}]`)
}

func TestResponsesStreamEdges(t *testing.T) {
	for _, tc := range []struct{ name, events, errorText string }{
		{"error event", streamEvent("error", `,"code":"stream_error","message":"try later"`), "stream_error: try later"},
		{"truncated", streamEvent("response.output_text.delta", `,"delta":"partial"`), "without a terminal event"},
		{"malformed", "data: {invalid}\n\n", "invalid"},
		{"empty", "", "without a terminal event"},
		{"done marker", "data: [DONE]\n\n", "without a terminal event"},
		{"refusal delta", streamEvent("response.refusal.delta", `,"delta":"no"`) + streamEvent("response.completed", `,"response":`+responseBody("completed", `[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]`, "")), ""},
		{"empty delta", streamEvent("response.output_text.delta", `,"delta":""`) + streamEvent("response.completed", `,"response":`+responseBody("completed", `[]`, "")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.events)
			})
			var deltas strings.Builder
			resp, err := client.CompleteStream(context.Background(), simpleRequest(), func(s string) error { deltas.WriteString(s); return nil })
			if (err != nil) != (tc.errorText != "") || (err != nil && !strings.Contains(err.Error(), tc.errorText)) {
				t.Fatalf("error = %v, want %q", err, tc.errorText)
			}
			if tc.name == "refusal delta" && (deltas.String() != "no" || resp.StopReason != "refusal" || resp.Message.Content != "no") {
				t.Fatalf("refusal = %+v, deltas = %s", resp, deltas.String())
			}
		})
	}
}

func TestResponsesStreamDoneFallbackAndCallbackClose(t *testing.T) {
	for _, authoritative := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal output=%t", authoritative), func(t *testing.T) {
			client := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, streamEvent("response.output_item.added", `,"item":{"type":"reasoning","encrypted_content":"unfinished"}`))
				_, _ = io.WriteString(w, streamEvent("response.output_item.done", `,"output_index":1,"item":`+firstCallItem))
				_, _ = io.WriteString(w, streamEvent("response.output_item.done", `,"output_index":0,"item":`+reasoningItem))
				output := "[]"
				if authoritative {
					output = answerOutput
				}
				_, _ = io.WriteString(w, streamEvent("response.completed", `,"response":`+responseBody("completed", output, "")))
			})
			resp, err := client.CompleteStream(context.Background(), simpleRequest(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if authoritative {
				if resp.Message.Content != "All done." || len(resp.Message.ToolCalls) != 0 {
					t.Fatalf("terminal data ignored: %+v", resp)
				}
			} else if len(resp.Message.ToolCalls) != 1 || !bytes.Contains(resp.Message.ProviderData, []byte("opaque-reasoning-253")) || bytes.Contains(resp.Message.ProviderData, []byte("unfinished")) {
				t.Fatalf("done fallback = %+v", resp)
			}
		})
	}
	closed := make(chan struct{})
	client := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, streamEvent("response.output_text.delta", `,"delta":"hello"`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(closed)
	})
	stop := errors.New("consumer stopped")
	_, err := client.CompleteStream(context.Background(), simpleRequest(), func(string) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("callback error = %v", err)
	}
	<-closed
}

func TestResponsesHTTPContextAndNilContext(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			client := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"bad request","type":"invalid_request_error"}}`)
			})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var err error
			if streaming {
				_, err = client.CompleteStream(ctx, simpleRequest(), nil)
			} else {
				_, err = client.Complete(ctx, simpleRequest())
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled = %v", err)
			}
			if streaming {
				_, err = client.CompleteStream(context.Background(), simpleRequest(), nil)
			} else {
				_, err = client.Complete(context.Background(), simpleRequest())
			}
			if err == nil || !strings.Contains(err.Error(), "400") {
				t.Fatalf("HTTP error = %v", err)
			}
			good := responseClient(t, func(w http.ResponseWriter, _ *http.Request) { writeResult(w, streaming, "completed", answerOutput, "") })
			// Exercise the public nil-context contract without a lint suppression.
			var nilContext context.Context
			if streaming {
				_, err = good.CompleteStream(nilContext, simpleRequest(), nil)
			} else {
				_, err = good.Complete(nilContext, simpleRequest())
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestResponsesHost(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	if got := responseHost(""); got != "api.openai.com" {
		t.Fatalf("default host = %q", got)
	}
	t.Setenv("OPENAI_BASE_URL", "https://proxy.example/custom/v1")
	if got := responseHost(""); got != "proxy.example" {
		t.Fatalf("env host = %q", got)
	}
	if got := responseHost("https://user:password@gateway.example:8443/path?key=secret"); got != "gateway.example:8443" {
		t.Fatalf("host leaked URL data = %q", got)
	}
	if got := responseHost("://invalid"); got != "" {
		t.Fatalf("invalid host = %q", got)
	}
}

func TestResponsesFallbackKeepsMixedHistory(t *testing.T) {
	for _, backupProvider := range []string{"gemini", "anthropic", "chat"} {
		t.Run(backupProvider, func(t *testing.T) {
			var requests, calls atomic.Int32
			primary := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) == 1 {
					writeResult(w, false, "completed", loopOutput, "")
				} else {
					writeResult(w, false, "failed", `[]`, `,"error":{"code":"server_error","message":"unavailable"}`)
				}
			})
			bodies := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodies <- decodeRequest(t, r)
				w.Header().Set("Content-Type", "application/json")
				switch backupProvider {
				case "gemini":
					_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"backup answer"}]},"finishReason":"STOP"}]}`)
				case "anthropic":
					_, _ = io.WriteString(w, `{"id":"msg_backup","type":"message","role":"assistant","model":"backup","content":[{"type":"text","text":"backup answer"}],"stop_reason":"end_turn"}`)
				default:
					_, _ = io.WriteString(w, `{"id":"chat_backup","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"backup answer"}}]}`)
				}
			}))
			defer server.Close()
			var backup agent.Model
			var err error
			switch backupProvider {
			case "gemini":
				backup, err = gemini.New("test-key", "backup", gemini.WithBaseURL(server.URL), gemini.WithLogger("empty"))
			case "anthropic":
				backup, err = anthropic.New("test-key", "backup", anthropic.WithBaseURL(server.URL), anthropic.WithLogger("empty"))
			default:
				backup, err = New("test-key", "backup", WithBaseURL(server.URL), WithLogger("empty"))
			}
			if err != nil {
				t.Fatal(err)
			}
			model, err := fallback.New(primary, backup)
			if err != nil {
				t.Fatal(err)
			}
			h, err := agent.New(model, agent.WithTools(loopTools(&calls)...), agent.WithLogger("empty"))
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.Run(context.Background(), "look up 42")
			if err != nil || result.Text != "backup answer" || calls.Load() != 2 {
				t.Fatalf("fallback = %+v, calls = %d, %v", result, calls.Load(), err)
			}
			body := <-bodies
			raw, _ := json.Marshal(body)
			for _, forbidden := range []string{"provider_data", "opaque-reasoning-253", "encrypted_content", "vendor_field", "phase", "future_output"} {
				if bytes.Contains(raw, []byte(forbidden)) {
					t.Fatalf("provider data %q escaped into backup: %s", forbidden, raw)
				}
			}
			for _, expected := range []string{"lookup", "ping", "found", "pong", "call_1", "call_2"} {
				if !bytes.Contains(raw, []byte(expected)) {
					t.Fatalf("history %q missing from backup: %s", expected, raw)
				}
			}
		})
	}
}

func TestChatRequestRemainsByteIdentical(t *testing.T) {
	bodies := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies <- string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completionJSON)
	}))
	defer server.Close()
	client, err := New("test-key", "test-model", WithBaseURL(server.URL), WithLogger("empty"))
	if err != nil {
		t.Fatal(err)
	}
	req := simpleRequest()
	if _, err := client.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	req.Messages[0].ProviderData = []byte("opaque-reasoning-253")
	if _, err := client.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	first, second := <-bodies, <-bodies
	if first != second || first != `{"messages":[{"content":"hello","role":"user"}],"model":"test-model","max_completion_tokens":4096}` {
		t.Fatalf("Chat request changed: %s / %s", first, second)
	}
}

type privacyObserver struct{ recorded strings.Builder }

func (o *privacyObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	o.recorded.WriteString(name)
	o.SetAttributes(attrs...)
	return ctx, o
}

func (o *privacyObserver) Histogram(_ context.Context, name string, value float64, attrs ...common.Attr) {
	fmt.Fprintf(&o.recorded, "%s %f %v", name, value, attrs)
}

func (o *privacyObserver) SetAttributes(attrs ...common.Attr) {
	fmt.Fprint(&o.recorded, attrs)
}
func (o *privacyObserver) RecordError(err error) { fmt.Fprint(&o.recorded, err) }
func (o *privacyObserver) End()                  {}

func TestResponsesProviderDataExcludedFromLogsAndTraces(t *testing.T) {
	for _, scenario := range []struct{ fail, streaming bool }{{}, {true, false}, {false, true}, {true, true}} {
		fail, streaming := scenario.fail, scenario.streaming
		t.Run(fmt.Sprintf("fail=%t/stream=%t", fail, streaming), func(t *testing.T) {
			var requests, calls atomic.Int32
			client := responseClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) == 1 {
					writeResult(w, streaming, "completed", loopOutput, "")
				} else if fail {
					writeResult(w, streaming, "failed", loopOutput, `,"error":{"code":"server_error","message":"provider unavailable"}`)
				} else {
					writeResult(w, streaming, "completed", answerOutput, "")
				}
			}, WithLogger("standard"))
			observer := &privacyObserver{}
			var model agent.Model = client
			if streaming {
				model = &streamModel{client: client}
			}
			h, err := agent.New(model, agent.WithMemory(agent.NewInMemoryMemory()), agent.WithTools(loopTools(&calls)...), agent.WithCaptureContent(true), agent.WithObserver(observer))
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := os.Stdout, os.Stderr
			read, write, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout, os.Stderr = write, write
			captured := make(chan string, 1)
			go func() {
				raw, _ := io.ReadAll(read)
				captured <- string(raw)
			}()
			result, runErr := h.RunSession(context.Background(), "session", "hello")
			os.Stdout, os.Stderr = stdout, stderr
			_ = write.Close()
			logs := <-captured
			_ = read.Close()
			if (runErr != nil) != fail {
				t.Fatalf("result=%+v, error=%v", result, runErr)
			}
			if !fail && len(result.Messages[1].ProviderData) == 0 {
				t.Fatal("success path did not carry opaque data")
			}
			encoded, _ := json.Marshal([]byte("opaque-reasoning-253"))
			for _, secret := range []string{"opaque-reasoning-253", "provider_data", "encrypted_content", string(encoded)} {
				if strings.Contains(logs, secret) || strings.Contains(observer.recorded.String(), secret) || (runErr != nil && strings.Contains(runErr.Error(), secret)) {
					t.Fatalf("provider data leaked: logs=%s traces=%s error=%v", logs, observer.recorded.String(), runErr)
				}
			}
			scope := "AGENT_OPENAI_COMPLETE"
			if streaming {
				scope = "AGENT_OPENAI_STREAM"
			}
			if fail && (!strings.Contains(logs, scope) || !strings.Contains(observer.recorded.String(), "provider unavailable")) {
				t.Fatalf("failure was not observed: %s %s", logs, observer.recorded.String())
			}
			if !fail && !strings.Contains(observer.recorded.String(), "gen_ai.output.messages") {
				t.Fatal("content capture was not exercised")
			}
		})
	}
}

func TestResponsesFallbackFromOtherProviders(t *testing.T) {
	for _, primaryProvider := range []string{"gemini", "anthropic", "chat"} {
		t.Run(primaryProvider, func(t *testing.T) {
			var requests, calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if requests.Add(1) != 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"message":"unavailable","status":"INVALID_ARGUMENT","type":"invalid_request_error"}}`)
					return
				}
				switch primaryProvider {
				case "gemini":
					_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"lookup","args":{"id":"42"}},"thoughtSignature":"Zm9yZWlnbi1zaWduYXR1cmU="},{"functionCall":{"id":"call_2","name":"ping","args":{}}}]},"finishReason":"STOP"}]}`)
				case "anthropic":
					_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"primary","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{"id":"42"}},{"type":"tool_use","id":"call_2","name":"ping","input":{}}],"stop_reason":"tool_use"}`)
				default:
					_, _ = io.WriteString(w, completionJSON)
				}
			}))
			defer server.Close()
			var primary agent.Model
			var err error
			switch primaryProvider {
			case "gemini":
				primary, err = gemini.New("test-key", "primary", gemini.WithBaseURL(server.URL), gemini.WithLogger("empty"))
			case "anthropic":
				primary, err = anthropic.New("test-key", "primary", anthropic.WithBaseURL(server.URL), anthropic.WithLogger("empty"))
			default:
				primary, err = New("test-key", "primary", WithBaseURL(server.URL), WithLogger("empty"))
			}
			if err != nil {
				t.Fatal(err)
			}
			bodies := make(chan map[string]any, 1)
			backup := responseClient(t, func(w http.ResponseWriter, r *http.Request) {
				bodies <- decodeRequest(t, r)
				writeResult(w, false, "completed", answerOutput, "")
			})
			model, err := fallback.New(primary, backup)
			if err != nil {
				t.Fatal(err)
			}
			h, err := agent.New(model, agent.WithTools(loopTools(&calls)...), agent.WithLogger("empty"))
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.Run(context.Background(), "look up 42")
			if err != nil || result.Text != "All done." || calls.Load() != 2 {
				t.Fatalf("reverse fallback = %+v, calls=%d, %v", result, calls.Load(), err)
			}
			body := <-bodies
			raw, _ := json.Marshal(body)
			for _, secret := range []string{"provider_data", "signature", "Zm9yZWlnbi1zaWduYXR1cmU="} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("foreign data %q sent to Responses: %s", secret, raw)
				}
			}
			var callIDs, resultIDs []string
			for _, item := range inputItems(t, body) {
				switch item["type"] {
				case "function_call":
					callIDs = append(callIDs, item["call_id"].(string))
				case "function_call_output":
					resultIDs = append(resultIDs, item["call_id"].(string))
				}
			}
			if !reflect.DeepEqual(callIDs, []string{"call_1", "call_2"}) || !reflect.DeepEqual(resultIDs, callIDs) {
				t.Fatalf("call/result IDs = %v / %v", callIDs, resultIDs)
			}
		})
	}
}
