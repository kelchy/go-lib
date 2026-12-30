// Package otel is the standard OpenTelemetry singleton for go-lib
// projects: one client owns the tracer and meter providers and the OTLP
// exporter, and plugs into the observable interfaces core packages expose
// (common.Observer) via their WithObserver options.
//
// Projects choose whether to use it: packages that accept an observer
// default to a no-op, and only projects that construct this singleton
// import OpenTelemetry. Point the endpoint at any OTLP/HTTP collector,
// for example Grafana Cloud's OTLP gateway; set
// OTEL_EXPORTER_OTLP_TOKEN to the base64 credential and the
// singleton sends it as the Authorization header.
//
// Logging follows the other modules: uppercase OTEL_* scopes through
// github.com/kelchy/go-lib/log.
package otel

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
	"github.com/prometheus/client_golang/prometheus"
	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
)

const scopeName = "github.com/kelchy/go-lib/otel"

// Client is the singleton OpenTelemetry client. It implements
// common.Observer, so it plugs directly into WithObserver options.
type Client struct {
	Endpoint    string
	ServiceName string

	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	tracer         trace.Tracer
	meter          metric.Meter
	promHandler    http.Handler
	log            log.Log
	key            string

	mu         sync.Mutex
	histograms map[string]metric.Float64Histogram
	counters   map[string]metric.Int64Counter
	closed     bool
}

var _ common.Observer = (*Client)(nil)
var _ common.CounterObserver = (*Client)(nil)

type config struct {
	exportErrorHandler func(error)
	serviceName        string
	serviceVersion     string
	instanceID         string
	headers            map[string]string
	sampleRatio        float64
	resourceAttrs      map[string]interface{}
	logType            string
	global             bool
	prometheus         bool
}

// Option configures a Client at construction.
type Option func(*config)

// WithServiceName sets the service.name resource attribute. It falls back
// to OTEL_SERVICE_NAME, then "unknown_service".
func WithServiceName(name string) Option {
	return func(c *config) { c.serviceName = name }
}

// WithServiceVersion sets the service.version resource attribute.
func WithServiceVersion(version string) Option {
	return func(c *config) { c.serviceVersion = version }
}

// WithHeaders sets exporter headers. They merge over
// OTEL_EXPORTER_OTLP_HEADERS and OTEL_EXPORTER_OTLP_TOKEN.
func WithHeaders(headers map[string]string) Option {
	return func(c *config) { c.headers = headers }
}

// WithSampleRatio sets the head sampling ratio, 0 to 1 (default 1).
// Parent-based: a sampled parent is always kept.
func WithSampleRatio(ratio float64) Option {
	return func(c *config) { c.sampleRatio = ratio }
}

// WithResourceAttributes adds resource attributes describing the service.
// A "service.instance.id" entry overrides the default instance id (the
// hostname, or a generated UUID when the hostname cannot be read).
func WithResourceAttributes(attrs map[string]interface{}) Option {
	return func(c *config) { c.resourceAttrs = attrs }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// WithGlobal also installs the providers as the OpenTelemetry globals, for
// third-party instrumentation that reads them. The singleton's own
// Observer methods work either way.
func WithGlobal() Option {
	return func(c *config) { c.global = true }
}

var (
	clientsMu sync.Mutex
	clients   = map[string]*Client{}
)

// Exporter factories, replaced in tests to exercise failure paths.
var (
	newTraceExporter = func(ctx context.Context, endpoint string, headers map[string]string) (sdktrace.SpanExporter, error) {
		return otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(signalEndpoint(endpoint, "traces")),
			otlptracehttp.WithHeaders(headers),
		)
	}
	newMetricExporter = func(ctx context.Context, endpoint string, headers map[string]string) (sdkmetric.Exporter, error) {
		return otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(signalEndpoint(endpoint, "metrics")),
			otlpmetrichttp.WithHeaders(headers),
		)
	}
)

// signalEndpoint appends the OTLP signal path to a base endpoint, unless
// the endpoint already ends with it.
func signalEndpoint(endpoint, signal string) string {
	trimmed := strings.TrimSuffix(endpoint, "/")
	if strings.HasSuffix(trimmed, "/v1/"+signal) {
		return trimmed
	}
	return trimmed + "/v1/" + signal
}

// New - constructor to initiate the singleton client for an OTLP/HTTP
// endpoint. An empty endpoint falls back to OTEL_EXPORTER_OTLP_ENDPOINT.
func New(endpoint string) (*Client, error) {
	return NewWithOptions(context.Background(), endpoint)
}

// NewContext constructs the singleton client like New, with a context for
// exporter setup.
func NewContext(ctx context.Context, endpoint string) (*Client, error) {
	return NewWithOptions(ctx, endpoint)
}

// NewWithOptions constructs the singleton client for endpoint with
// options. Repeated calls with the same endpoint and options return the
// same *Client; different headers return different clients so credentials
// are never silently shared. A failed construction is not cached. ctx can
// be nil.
func NewWithOptions(ctx context.Context, endpoint string, opts ...Option) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := config{sampleRatio: 1}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if endpoint == "" {
		endpoint = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	parsed, err := url.Parse(endpoint)
	if endpoint == "" && cfg.prometheus {
		// Scrape-only: metrics are pulled via PrometheusHandler and
		// no OTLP endpoint is needed.
	} else if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		err = fmt.Errorf("otel endpoint %q must be an http(s) URL", endpoint)
		l.Error("OTEL_NEW", err)
		return nil, err
	}
	if cfg.sampleRatio < 0 || cfg.sampleRatio > 1 {
		err = errors.New("otel sample ratio must be between 0 and 1")
		l.Error("OTEL_NEW", err)
		return nil, err
	}
	headers, err := mergeHeaders(cfg.headers)
	if err != nil {
		l.Error("OTEL_NEW", err)
		return nil, err
	}
	cfg.headers = headers
	if cfg.serviceName == "" {
		cfg.serviceName = os.Getenv("OTEL_SERVICE_NAME")
	}
	if cfg.serviceName == "" {
		cfg.serviceName = "unknown_service"
	}
	cfg.instanceID = resolveInstanceID(cfg.resourceAttrs)
	key := cacheKey(endpoint, cfg)

	clientsMu.Lock()
	defer clientsMu.Unlock()
	if existing, ok := clients[key]; ok {
		return existing, nil
	}
	client, err := build(ctx, endpoint, cfg, l, key)
	if err != nil {
		l.Error("OTEL_NEW", err)
		return nil, err
	}
	clients[key] = client
	if endpoint == "" {
		l.Out("OTEL_NEW", fmt.Sprintf("service %s exposing metrics for Prometheus scraping", cfg.serviceName))
	} else {
		l.Out("OTEL_NEW", fmt.Sprintf("service %s exporting to %s", cfg.serviceName, endpoint))
	}
	return client, nil
}

func build(ctx context.Context, endpoint string, cfg config, l log.Log, key string) (*Client, error) {
	var traceExporter sdktrace.SpanExporter
	var readers []sdkmetric.Reader
	var promHandler http.Handler
	if endpoint != "" {
		var err error
		traceExporter, err = newTraceExporter(ctx, endpoint, cfg.headers)
		if err != nil {
			return nil, err
		}
		metricExporter, err := newMetricExporter(ctx, endpoint, cfg.headers)
		if err != nil {
			return nil, err
		}
		if cfg.exportErrorHandler != nil {
			traceExporter = traceErrorExporter{traceExporter, cfg.exportErrorHandler}
			metricExporter = metricErrorExporter{metricExporter, cfg.exportErrorHandler}
		}
		readers = append(readers, sdkmetric.NewPeriodicReader(metricExporter))
	}
	if cfg.prometheus {
		reader, handler, err := newPrometheusReader(prometheus.NewRegistry())
		if err != nil {
			return nil, err
		}
		readers = append(readers, reader)
		promHandler = handler
	}
	attrs := resourceAttributes(cfg)
	res := resource.NewWithAttributes(semconv.SchemaURL, attrs...)
	traceOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.sampleRatio))),
	}
	if traceExporter != nil {
		traceOpts = append(traceOpts, sdktrace.WithBatcher(traceExporter))
	}
	tracerProvider := sdktrace.NewTracerProvider(traceOpts...)
	meterOpts := []sdkmetric.Option{sdkmetric.WithResource(res)}
	for _, reader := range readers {
		meterOpts = append(meterOpts, sdkmetric.WithReader(reader))
	}
	meterProvider := sdkmetric.NewMeterProvider(meterOpts...)
	otelapi.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	if cfg.global {
		otelapi.SetTracerProvider(tracerProvider)
		otelapi.SetMeterProvider(meterProvider)
	}
	return &Client{
		Endpoint:       endpoint,
		ServiceName:    cfg.serviceName,
		tracerProvider: tracerProvider,
		meterProvider:  meterProvider,
		tracer:         tracerProvider.Tracer(scopeName),
		meter:          meterProvider.Meter(scopeName),
		promHandler:    promHandler,
		log:            l,
		key:            key,
		histograms:     map[string]metric.Float64Histogram{},
		counters:       map[string]metric.Int64Counter{},
	}, nil
}

// Hostname and randomness sources, replaced in tests to exercise the
// fallback path.
var (
	hostname   = os.Hostname
	randomRead = rand.Read
)

// fallbackInstanceID is generated once per process, so repeated New
// calls keep returning the same singleton even without a hostname.
var fallbackInstanceID = sync.OnceValue(randomUUID)

// resolveInstanceID picks the service.instance.id resource attribute:
// a caller-supplied value wins, then OTEL_SERVICE_INSTANCE_ID, then a
// service.instance.id entry in OTEL_RESOURCE_ATTRIBUTES, then the
// hostname (the pod name on Kubernetes), then a generated UUID. Without
// a per-instance id, replicas of a service export identical metric
// series and backends merge them into one.
func resolveInstanceID(resourceAttrs map[string]interface{}) string {
	if v, ok := resourceAttrs[string(semconv.ServiceInstanceIDKey)]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	if s := strings.TrimSpace(os.Getenv("OTEL_SERVICE_INSTANCE_ID")); s != "" {
		return s
	}
	for _, pair := range strings.Split(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && strings.TrimSpace(k) == string(semconv.ServiceInstanceIDKey) && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if h, err := hostname(); err == nil && h != "" {
		return h
	}
	return fallbackInstanceID()
}

// randomUUID returns a random RFC 4122 version 4 UUID. If the random
// source fails the bytes stay zero apart from the version/variant bits,
// so the result is still a non-empty, well-formed id.
func randomUUID() string {
	var b [16]byte
	_, _ = randomRead(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func resourceAttributes(cfg config) []attribute.KeyValue {
	attrs := []attribute.KeyValue{semconv.ServiceName(cfg.serviceName)}
	if cfg.serviceVersion != "" {
		attrs = append(attrs, semconv.ServiceVersion(cfg.serviceVersion))
	}
	attrs = append(attrs, semconv.ServiceInstanceID(cfg.instanceID))
	for _, attr := range sortedAttrs(cfg.resourceAttrs) {
		if attr.Key == string(semconv.ServiceInstanceIDKey) {
			// Already added above from the resolved value, so a
			// caller override appears exactly once.
			continue
		}
		if kv, ok := toKeyValue(attr); ok {
			attrs = append(attrs, kv)
		}
	}
	return attrs
}

func mergeHeaders(optionHeaders map[string]string) (map[string]string, error) {
	headers := map[string]string{}
	if raw := os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok || strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("otel header %q must be key=value", pair)
			}
			headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if token := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TOKEN")); token != "" {
		// The token is the base64 credential only; the library adds
		// the scheme, so projects never format an Authorization
		// header by hand.
		headers["Authorization"] = "Basic " + token
	}
	for k, v := range optionHeaders {
		headers[k] = v
	}
	return headers, nil
}

func cacheKey(endpoint string, cfg config) string {
	var b strings.Builder
	if cfg.exportErrorHandler != nil {
		b.WriteString("export-error-handler|")
	}
	fmt.Fprintf(&b, "%s|%s|%s|%s|%g|%t|%t", endpoint, cfg.serviceName, cfg.serviceVersion, cfg.instanceID, cfg.sampleRatio, cfg.global, cfg.prometheus)
	for _, k := range sortedKeys(cfg.headers) {
		fmt.Fprintf(&b, "|h:%s=%s", k, cfg.headers[k])
	}
	for _, attr := range sortedAttrs(cfg.resourceAttrs) {
		fmt.Fprintf(&b, "|r:%s=%v", attr.Key, attr.Value)
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedAttrs(m map[string]interface{}) []common.Attr {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	attrs := make([]common.Attr, 0, len(m))
	for _, k := range keys {
		attrs = append(attrs, common.Attr{Key: k, Value: m[k]})
	}
	return attrs
}

// Tracer returns a tracer from the singleton's provider, for code that
// wants the OpenTelemetry API directly. An empty name uses this package's
// instrumentation scope.
func (c *Client) Tracer(name string) trace.Tracer {
	if name == "" {
		return c.tracer
	}
	return c.tracerProvider.Tracer(name)
}

// Meter returns a meter from the singleton's provider. An empty name uses
// this package's instrumentation scope.
func (c *Client) Meter(name string) metric.Meter {
	if name == "" {
		return c.meter
	}
	return c.meterProvider.Meter(name)
}

// Start begins a span. The reserved common.SpanKindAttr attribute selects
// the span kind and is not recorded. ctx can be nil.
func (c *Client) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	return c.startSpan(ctx, name, attrs)
}

// StartRoot begins a new trace even if ctx carries a local or remote span.
// The client's sample ratio applies independently of the parent. Cancellation,
// deadlines and context values (including baggage) still propagate as in Start.
func (c *Client) StartRoot(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	return c.startSpan(ctx, name, attrs, trace.WithNewRoot())
}

func (c *Client) startSpan(ctx context.Context, name string, attrs []common.Attr, opts ...trace.SpanStartOption) (context.Context, common.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	kvs, kind := toKeyValues(attrs)
	opts = append(opts, trace.WithSpanKind(kind), trace.WithAttributes(kvs...))
	ctx, span := c.tracer.Start(ctx, name, opts...)
	return ctx, &spanWrapper{span: span}
}

// IsRecording reports whether the current span accepts new data. A remote
// parent or an ended span can still have a sampled flag in TraceContext.
// A nil context or one without a span returns false.
func IsRecording(ctx context.Context) bool {
	return trace.SpanFromContext(ctx).IsRecording()
}

// TraceContext returns the lowercase hex trace and span IDs and sampled flag
// of the span in ctx. Nil contexts and invalid span contexts return empty IDs
// and false. After Extract, before Start, these are the remote caller's IDs.
func TraceContext(ctx context.Context) (traceID, spanID string, sampled bool) {
	if ctx == nil {
		return "", "", false
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", "", false
	}
	return sc.TraceID().String(), sc.SpanID().String(), sc.IsSampled()
}

// Histogram buckets follow the OpenTelemetry semantic conventions for
// the instruments go-lib packages record: durations are in seconds, so
// the SDK's millisecond-scale default buckets would put nearly every
// value in the first bucket and make percentiles meaningless.
var (
	// http.server.request.duration / http.client.request.duration and
	// any other *.duration histogram.
	durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}
	// gen_ai.client.operation.duration extends further, as model calls
	// routinely take tens of seconds.
	genAIDurationBuckets = []float64{0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92}
	// gen_ai.client.token.usage.
	tokenBuckets = []float64{1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864}
)

// histogramOptions picks unit and buckets by instrument name. Unknown
// names keep the SDK defaults.
func histogramOptions(name string) []metric.Float64HistogramOption {
	switch {
	case name == "gen_ai.client.token.usage":
		return []metric.Float64HistogramOption{
			metric.WithUnit("{token}"),
			metric.WithExplicitBucketBoundaries(tokenBuckets...),
		}
	case name == "gen_ai.client.operation.duration":
		return []metric.Float64HistogramOption{
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(genAIDurationBuckets...),
		}
	case strings.HasSuffix(name, ".duration"):
		return []metric.Float64HistogramOption{
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(durationBuckets...),
		}
	default:
		return nil
	}
}

// Histogram records one value for a named histogram metric. Duration
// histograms (*.duration) get unit "s" and second-scale buckets, and
// gen_ai.client.token.usage gets unit "{token}" and token buckets, per
// the OpenTelemetry semantic conventions. ctx can be nil.
func (c *Client) Histogram(ctx context.Context, name string, value float64, attrs ...common.Attr) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	instrument, ok := c.histograms[name]
	if !ok {
		created, err := c.meter.Float64Histogram(name, histogramOptions(name)...)
		if err != nil {
			c.mu.Unlock()
			c.log.Error("OTEL_HISTOGRAM", err)
			return
		}
		instrument = created
		c.histograms[name] = instrument
	}
	c.mu.Unlock()
	kvs, _ := toKeyValues(attrs)
	instrument.Record(ctx, value, metric.WithAttributes(kvs...))
}

// Counter adds a nonnegative value to a named integer counter. Negative
// values are ignored; zero is allowed. ctx can be nil.
func (c *Client) Counter(ctx context.Context, name string, value int64, attrs ...common.Attr) {
	if value < 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	instrument, ok := c.counters[name]
	if !ok {
		created, err := c.meter.Int64Counter(name)
		if err != nil {
			c.mu.Unlock()
			c.log.Error("OTEL_COUNTER", err)
			return
		}
		instrument = created
		c.counters[name] = instrument
	}
	c.mu.Unlock()
	kvs, _ := toKeyValues(attrs)
	instrument.Add(ctx, value, metric.WithAttributes(kvs...))
}

// Shutdown flushes and stops the providers and removes the singleton from
// the cache, so a later New constructs a fresh client. It is idempotent.
// ctx can be nil.
func (c *Client) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	clientsMu.Lock()
	if clients[c.key] == c {
		delete(clients, c.key)
	}
	clientsMu.Unlock()

	err := errors.Join(c.tracerProvider.Shutdown(ctx), c.meterProvider.Shutdown(ctx))
	if err != nil {
		c.log.Error("OTEL_SHUTDOWN", err)
	}
	return err
}

type spanWrapper struct {
	span trace.Span
	once sync.Once
}

func (s *spanWrapper) SetAttributes(attrs ...common.Attr) {
	kvs, _ := toKeyValues(attrs)
	s.span.SetAttributes(kvs...)
}

func (s *spanWrapper) RecordError(err error) {
	if err == nil {
		return
	}
	s.span.RecordError(err)
	s.span.SetStatus(codes.Error, err.Error())
}

// SetStatus marks the span outcome without recording an exception.
// Unset and unknown values leave the status alone.
func (s *spanWrapper) SetStatus(status common.SpanStatus) {
	switch status {
	case common.SpanStatusSuccess:
		s.span.SetStatus(codes.Ok, "")
	case common.SpanStatusFailure:
		s.span.SetStatus(codes.Error, "")
	}
}

func (s *spanWrapper) End() {
	s.once.Do(func() { s.span.End() })
}

func toKeyValues(attrs []common.Attr) ([]attribute.KeyValue, trace.SpanKind) {
	kind := trace.SpanKindInternal
	kvs := make([]attribute.KeyValue, 0, len(attrs))
	for _, attr := range attrs {
		if attr.Key == common.SpanKindAttr {
			kind = spanKind(attr.Value)
			continue
		}
		if kv, ok := toKeyValue(attr); ok {
			kvs = append(kvs, kv)
		}
	}
	return kvs, kind
}

func spanKind(value interface{}) trace.SpanKind {
	switch value {
	case "client":
		return trace.SpanKindClient
	case "server":
		return trace.SpanKindServer
	case "producer":
		return trace.SpanKindProducer
	case "consumer":
		return trace.SpanKindConsumer
	default:
		return trace.SpanKindInternal
	}
}

func toKeyValue(attr common.Attr) (attribute.KeyValue, bool) {
	switch v := attr.Value.(type) {
	case nil:
		return attribute.KeyValue{}, false
	case string:
		return attribute.String(attr.Key, v), true
	case bool:
		return attribute.Bool(attr.Key, v), true
	case int:
		return attribute.Int(attr.Key, v), true
	case int32:
		return attribute.Int64(attr.Key, int64(v)), true
	case int64:
		return attribute.Int64(attr.Key, v), true
	case uint:
		return attribute.Int64(attr.Key, int64(v)), true
	case uint64:
		return attribute.Int64(attr.Key, int64(v)), true
	case float32:
		return attribute.Float64(attr.Key, float64(v)), true
	case float64:
		return attribute.Float64(attr.Key, v), true
	case []string:
		return attribute.StringSlice(attr.Key, v), true
	case []bool:
		return attribute.BoolSlice(attr.Key, v), true
	case []int:
		return attribute.IntSlice(attr.Key, v), true
	case []int64:
		return attribute.Int64Slice(attr.Key, v), true
	case []float64:
		return attribute.Float64Slice(attr.Key, v), true
	case fmt.Stringer:
		return attribute.String(attr.Key, v.String()), true
	default:
		return attribute.String(attr.Key, fmt.Sprintf("%v", v)), true
	}
}

// Extract continues an incoming trace from HTTP headers (W3C trace
// context and baggage), so server spans parent to the caller's span.
// Core packages match it structurally; they do not import this module.
func (c *Client) Extract(ctx context.Context, header http.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	).Extract(ctx, propagation.HeaderCarrier(header))
}

// Inject propagates the trace in ctx into outgoing HTTP headers (W3C
// trace context and baggage), so downstream server spans parent to the
// caller's span. Core packages match it structurally; they do not
// import this module. ctx can be nil and header must be non-nil.
func (c *Client) Inject(ctx context.Context, header http.Header) {
	if ctx == nil {
		ctx = context.Background()
	}
	propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	).Inject(ctx, propagation.HeaderCarrier(header))
}
