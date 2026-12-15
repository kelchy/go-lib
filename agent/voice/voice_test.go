package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

func pcm(samples ...int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(s))
	}
	return out
}

func TestFormats(t *testing.T) {
	if PCM16Format(16000).BytesPerSample() != 2 || MuLawFormat().BytesPerSample() != 1 ||
		ALawFormat().SampleRate != 8000 {
		t.Fatal("format helpers")
	}
	if MuLawFormat().FrameBytes(20) != 160 || PCM16Format(24000).FrameBytes(20) != 960 {
		t.Fatal("frame bytes")
	}
	for _, f := range []Format{
		{Encoding: PCM16}, {Encoding: MuLaw, SampleRate: 16000},
		{Encoding: ALaw, SampleRate: 1}, {Encoding: "opus", SampleRate: 8000},
	} {
		if err := f.validate(); err == nil {
			t.Fatalf("validate %+v", f)
		}
	}
	if err := (Format{}).validateOptional(); err != nil {
		t.Fatal(err)
	}
}

func TestConvert(t *testing.T) {
	// Same format copies.
	in := pcm(1, -2, 3)
	out, err := Convert(in, PCM16Format(16000), PCM16Format(16000))
	if err != nil || string(out) != string(in) {
		t.Fatalf("copy %v %v", out, err)
	}
	out[0] = 99
	if in[0] == 99 {
		t.Fatal("copy aliases input")
	}
	// Upsample 8k -> 16k doubles, downsample 24k -> 8k thirds.
	up, err := Convert(pcm(0, 1000, 2000, 3000), PCM16Format(8000), PCM16Format(16000))
	if err != nil || len(up) != 16 {
		t.Fatalf("up %d %v", len(up), err)
	}
	down, err := Convert(pcm(0, 1, 2, 3, 4, 5), PCM16Format(24000), PCM16Format(8000))
	if err != nil || len(down) != 4 {
		t.Fatalf("down %d %v", len(down), err)
	}
	// Empty audio resamples to empty.
	empty, err := Convert(nil, PCM16Format(8000), PCM16Format(24000))
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty %v %v", empty, err)
	}
	// G.711 round trips stay close for speech-level samples.
	for _, format := range []Format{MuLawFormat(), ALawFormat()} {
		encoded, err := Convert(pcm(0, 1000, -1000, 16000, -16000, 32000, -32000),
			PCM16Format(8000), format)
		if err != nil || len(encoded) != 7 {
			t.Fatalf("%s encode %v %v", format.Encoding, encoded, err)
		}
		decoded, err := Convert(encoded, format, PCM16Format(8000))
		if err != nil || len(decoded) != 14 {
			t.Fatalf("%s decode %v", format.Encoding, err)
		}
		// Silence and sign survive; magnitude is companded, not exact.
		samples := make([]int16, 7)
		for i := range samples {
			samples[i] = int16(binary.LittleEndian.Uint16(decoded[2*i:]))
		}
		if samples[1] <= 0 || samples[2] >= 0 || samples[5] < 20000 || samples[6] > -20000 {
			t.Fatalf("%s round trip %v", format.Encoding, samples)
		}
	}
	// Telephony to provider: mu-law 8k -> PCM16 24k triples samples.
	converted, err := Convert(make([]byte, 160), MuLawFormat(), PCM16Format(24000))
	if err != nil || len(converted) != 960 {
		t.Fatalf("mulaw->24k %d %v", len(converted), err)
	}
	// Errors.
	if _, err := Convert(in, Format{}, PCM16Format(8000)); err == nil {
		t.Fatal("bad from")
	}
	if _, err := Convert(in, PCM16Format(8000), Format{}); err == nil {
		t.Fatal("bad to")
	}
	if _, err := Convert([]byte{1}, PCM16Format(8000), PCM16Format(16000)); err == nil {
		t.Fatal("odd pcm")
	}
	if _, err := Convert([]byte{1}, PCM16Format(8000), PCM16Format(8000)); err == nil {
		t.Fatal("odd pcm same format")
	}
}

func TestG711Edges(t *testing.T) {
	// Full-range encode/decode never panics and keeps sign.
	for _, s := range []int16{-32768, -100, 0, 100, 32767} {
		if muLawDecode(muLawEncode(s)) == 0 && s != 0 {
			t.Fatalf("mulaw %d", s)
		}
		if aLawDecode(aLawEncode(s)) == 0 && s != 0 {
			t.Fatalf("alaw %d", s)
		}
	}
	// Known silence codes: mu-law 0xFF, A-law 0xD5.
	if muLawEncode(0) != 0xFF || aLawEncode(0) != 0xD5 {
		t.Fatalf("silence codes %x %x", muLawEncode(0), aLawEncode(0))
	}
}

func echoTool() agent.Tool {
	return agent.FuncTool{
		ToolName: "echo", ToolDescription: "echo",
		ToolSchema: json.RawMessage(`{"type":"object"}`),
		Fn: func(_ context.Context, args json.RawMessage) (string, error) {
			return string(args), nil
		},
	}
}

func TestToolSpecsAndExecute(t *testing.T) {
	l, _ := log.New("")
	specs, err := ToolSpecs([]agent.Tool{echoTool(),
		agent.FuncTool{ToolName: "bare", Fn: echoTool().Call}})
	if err != nil || len(specs) != 2 || len(specs[1].Schema) == 0 {
		t.Fatalf("specs %+v %v", specs, err)
	}
	if _, err := ToolSpecs([]agent.Tool{nil}); err == nil {
		t.Fatal("nil tool")
	}
	if _, err := ToolSpecs([]agent.Tool{echoTool(), echoTool()}); err == nil {
		t.Fatal("duplicate tool")
	}

	cfg := Config{Tools: []agent.Tool{echoTool()}, CaptureContent: true}
	out, isErr := ExecuteTool(nil, cfg, agent.ToolCall{ID: "1", Name: "echo", //nolint:staticcheck // nil ctx is part of the API contract
		Arguments: json.RawMessage(`{"a":1}`)}, l)
	if isErr || out != `{"a":1}` {
		t.Fatalf("echo %q %v", out, isErr)
	}
	if _, isErr := ExecuteTool(context.Background(), cfg,
		agent.ToolCall{Name: "missing"}, l); !isErr {
		t.Fatal("unknown tool")
	}
	deny := cfg
	deny.Approval = func(context.Context, agent.ToolCall) (bool, error) { return false, nil }
	if out, isErr := ExecuteTool(context.Background(), deny,
		agent.ToolCall{Name: "echo"}, l); !isErr || !strings.Contains(out, "denied") {
		t.Fatalf("deny %q", out)
	}
	failApproval := cfg
	failApproval.Approval = func(context.Context, agent.ToolCall) (bool, error) {
		return false, errors.New("nope")
	}
	if out, isErr := ExecuteTool(context.Background(), failApproval,
		agent.ToolCall{Name: "echo"}, l); !isErr || !strings.Contains(out, "nope") {
		t.Fatalf("approval error %q", out)
	}
	broken := Config{Tools: []agent.Tool{agent.FuncTool{ToolName: "boom",
		Fn: func(context.Context, json.RawMessage) (string, error) {
			return "", errors.New("bang")
		}}}}
	if out, isErr := ExecuteTool(context.Background(), broken,
		agent.ToolCall{Name: "boom"}, l); !isErr || out != "bang" {
		t.Fatalf("tool error %q", out)
	}
}

func TestConfigValidateAndSpan(t *testing.T) {
	if err := (Config{}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Config{InputFormat: Format{Encoding: "x"}}).Validate(); err == nil {
		t.Fatal("bad input format")
	}
	if err := (Config{OutputFormat: Format{Encoding: "x"}}).Validate(); err == nil {
		t.Fatal("bad output format")
	}
	if err := (Config{Tools: []agent.Tool{nil}}).Validate(); err == nil {
		t.Fatal("bad tools")
	}
	ctx, end := SessionSpan(nil, Config{AgentName: "support", SessionID: "s1"}, "test", "model") //nolint:staticcheck // nil ctx is part of the API contract
	if ctx == nil {
		t.Fatal("span ctx")
	}
	end(errors.New("done"))
	_, end = SessionSpan(context.Background(), Config{}, "test", "model")
	end(nil)
	if truncate(strings.Repeat("a", 5000)) == strings.Repeat("a", 5000) {
		t.Fatal("truncate")
	}
	if truncate("short") != "short" {
		t.Fatal("truncate short")
	}
}

// fake media + session for Bridge.
type fakeMedia struct {
	frames  [][]byte
	written [][]byte
	flushed int
}

func (m *fakeMedia) ReadFrame(ctx context.Context) ([]byte, error) {
	if len(m.frames) == 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	frame := m.frames[0]
	m.frames = m.frames[1:]
	return frame, nil
}
func (m *fakeMedia) WriteFrame(_ context.Context, frame []byte) error {
	m.written = append(m.written, append([]byte(nil), frame...))
	return nil
}
func (m *fakeMedia) Flush(context.Context) error { m.flushed++; return nil }

type fakeSession struct {
	events   chan Event
	received [][]byte
	input    Format
	output   Format
}

func (s *fakeSession) SendAudio(_ context.Context, audio []byte) error {
	s.received = append(s.received, audio)
	return nil
}
func (s *fakeSession) SendText(context.Context, string) error { return nil }
func (s *fakeSession) Interrupt(context.Context) error        { return nil }
func (s *fakeSession) Events() <-chan Event                   { return s.events }
func (s *fakeSession) InputFormat() Format                    { return s.input }
func (s *fakeSession) OutputFormat() Format                   { return s.output }
func (s *fakeSession) Close() error                           { return nil }

func TestBridge(t *testing.T) {
	media := &fakeMedia{frames: [][]byte{make([]byte, 160)}} // 20ms mu-law
	session := &fakeSession{
		events: make(chan Event, 8),
		input:  PCM16Format(16000), output: PCM16Format(24000),
	}
	session.events <- Event{Type: EventAudio, Audio: make([]byte, 960)} // 20ms @24k
	session.events <- Event{Type: EventAudio, Audio: make([]byte, 480)}
	session.events <- Event{Type: EventInterrupted}
	session.events <- Event{Type: EventUserTranscript, Text: "hi", Final: true}
	session.events <- Event{Type: EventClosed}
	close(session.events)

	var seen []EventType
	err := Bridge(context.Background(), media, session, MuLawFormat(),
		OnEvent(func(e Event) { seen = append(seen, e.Type) }))
	if err != nil {
		t.Fatal(err)
	}
	if len(session.received) != 1 || len(session.received[0]) != 640 {
		t.Fatalf("received %v", session.received)
	}
	if len(media.written) != 2 || len(media.written[0]) != 160 || media.flushed != 1 {
		t.Fatalf("written %d flushed %d", len(media.written), media.flushed)
	}
	if len(seen) != 5 {
		t.Fatalf("seen %v", seen)
	}

	if err := Bridge(nil, nil, session, MuLawFormat()); err == nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal("nil media")
	}
	if err := Bridge(context.Background(), media, nil, MuLawFormat()); err == nil {
		t.Fatal("nil session")
	}
	if err := Bridge(context.Background(), media, session, Format{}); err == nil {
		t.Fatal("bad format")
	}
	// Session error event surfaces.
	session2 := &fakeSession{events: make(chan Event, 2),
		input: PCM16Format(16000), output: PCM16Format(24000)}
	session2.events <- Event{Type: EventError, Err: errors.New("provider down")}
	close(session2.events)
	if err := Bridge(context.Background(), &fakeMedia{}, session2, MuLawFormat()); err == nil ||
		!strings.Contains(err.Error(), "provider down") {
		t.Fatalf("error event %v", err)
	}
	// Nil-error error event is ignored, channel close ends bridge.
	session3 := &fakeSession{events: make(chan Event, 2),
		input: PCM16Format(16000), output: PCM16Format(24000)}
	session3.events <- Event{Type: EventError}
	close(session3.events)
	if err := Bridge(context.Background(), &fakeMedia{}, session3, MuLawFormat()); err != nil {
		t.Fatal(err)
	}
}

type errMedia struct{ fakeMedia }

func (m *errMedia) WriteFrame(context.Context, []byte) error { return errors.New("write fail") }
func (m *errMedia) Flush(context.Context) error              { return errors.New("flush fail") }

type errSendSession struct{ fakeSession }

func (s *errSendSession) SendAudio(context.Context, []byte) error {
	return errors.New("send fail")
}

func TestBridgeErrors(t *testing.T) {
	// Convert error inbound: odd PCM16 frame.
	media := &fakeMedia{frames: [][]byte{{1}}}
	session := &fakeSession{events: make(chan Event), input: PCM16Format(24000), output: PCM16Format(24000)}
	if err := Bridge(context.Background(), media, session, PCM16Format(16000)); err == nil {
		t.Fatal("inbound convert")
	}
	// SendAudio error.
	media2 := &fakeMedia{frames: [][]byte{make([]byte, 160)}}
	session2 := &errSendSession{fakeSession{events: make(chan Event),
		input: PCM16Format(16000), output: PCM16Format(24000)}}
	if err := Bridge(context.Background(), media2, session2, MuLawFormat()); err == nil {
		t.Fatal("send error")
	}
	// Convert error outbound: odd PCM16 audio.
	session3 := &fakeSession{events: make(chan Event, 1), input: PCM16Format(16000), output: PCM16Format(24000)}
	session3.events <- Event{Type: EventAudio, Audio: []byte{1}}
	close(session3.events)
	if err := Bridge(context.Background(), &fakeMedia{}, session3, MuLawFormat()); err == nil {
		t.Fatal("outbound convert")
	}
	// WriteFrame error.
	session4 := &fakeSession{events: make(chan Event, 1), input: PCM16Format(16000), output: PCM16Format(24000)}
	session4.events <- Event{Type: EventAudio, Audio: make([]byte, 960)}
	close(session4.events)
	if err := Bridge(context.Background(), &errMedia{}, session4, MuLawFormat()); err == nil {
		t.Fatal("write error")
	}
	// Flush error.
	session5 := &fakeSession{events: make(chan Event, 1), input: PCM16Format(16000), output: PCM16Format(24000)}
	session5.events <- Event{Type: EventInterrupted}
	close(session5.events)
	if err := Bridge(context.Background(), &errMedia{}, session5, MuLawFormat()); err == nil {
		t.Fatal("flush error")
	}
	// Observer set.
	l, _ := log.New("")
	cfg := Config{Tools: []agent.Tool{echoTool()}}
	cfg.Observer = noopObserver{}
	if _, isErr := ExecuteTool(context.Background(), cfg, agent.ToolCall{Name: "echo"}, l); isErr {
		t.Fatal("observer execute")
	}
}

type noopObserver struct{}

func (noopObserver) Start(ctx context.Context, _ string, _ ...common.Attr) (context.Context, common.Span) {
	return ctx, noopSpan{}
}
func (noopObserver) Histogram(context.Context, string, float64, ...common.Attr) {}

type noopSpan struct{}

func (noopSpan) SetAttributes(...common.Attr) {}
func (noopSpan) RecordError(error)            {}
func (noopSpan) End()                         {}

func TestBridgeContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	session := &fakeSession{events: make(chan Event), input: PCM16Format(16000), output: PCM16Format(24000)}
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, &fakeMedia{}, session, MuLawFormat()) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type privacyObserver struct {
	noopObserver
	noopSpan
	names    []string
	attrs    []common.Attr
	failures []error
}

func (o *privacyObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	o.names = append(o.names, name)
	o.attrs = append(o.attrs, attrs...)
	return ctx, o
}

func (o *privacyObserver) RecordError(err error) {
	o.failures = append(o.failures, err)
}

func TestRedactedVoiceSpans(t *testing.T) {
	obs := &privacyObserver{}
	cfg := Config{SessionID: "private session", Observer: agent.RedactObserver(obs)}
	ctx, end := SessionSpan(context.Background(), cfg, "test", "model")
	l, _ := log.New("")
	out, failed := ExecuteTool(ctx, cfg, agent.ToolCall{Name: "private tool", ID: "private id"}, l)
	end(errors.New("private session failure"))
	if !failed || out != `unknown tool "private tool"` {
		t.Fatalf("tool result = %q, failed = %v", out, failed)
	}
	if strings.Join(obs.names, ",") != "invoke_agent,execute_tool" || len(obs.failures) != 2 {
		t.Fatalf("names = %v, failures = %v", obs.names, obs.failures)
	}
	for _, err := range obs.failures {
		if strings.Contains(err.Error(), "private") {
			t.Errorf("raw error = %v", err)
		}
	}
	for _, attr := range obs.attrs {
		if value, ok := attr.Value.(string); ok && strings.Contains(value, "private") {
			t.Errorf("private attribute %s", attr.Key)
		}
	}
}
