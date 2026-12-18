package otel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
)

func instanceIDAttr(cfg config) (string, int) {
	id, count := "", 0
	for _, kv := range resourceAttributes(cfg) {
		if kv.Key == semconv.ServiceInstanceIDKey {
			id = kv.Value.AsString()
			count++
		}
	}
	return id, count
}

func TestInstanceIDDefaultsToHostname(t *testing.T) {
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Skipf("no hostname available: %q, %v", host, err)
	}
	if got := resolveInstanceID(nil); got != host {
		t.Fatalf("instance id = %q, want hostname %q", got, host)
	}
	id, count := instanceIDAttr(config{serviceName: "svc", instanceID: resolveInstanceID(nil)})
	if id != host || count != 1 {
		t.Fatalf("resource instance id = %q (x%d), want %q once", id, count, host)
	}
}

func TestInstanceIDCallerWins(t *testing.T) {
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", "env-id")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=attrs-id")
	attrs := map[string]interface{}{"service.instance.id": "caller-id", "env": "test"}
	if got := resolveInstanceID(attrs); got != "caller-id" {
		t.Fatalf("instance id = %q, want caller-id", got)
	}
	id, count := instanceIDAttr(config{
		serviceName:   "svc",
		instanceID:    resolveInstanceID(attrs),
		resourceAttrs: attrs,
	})
	if id != "caller-id" || count != 1 {
		t.Fatalf("resource instance id = %q (x%d), want caller-id once", id, count)
	}
	// Blank or non-string caller values fall through to the default.
	if got := resolveInstanceID(map[string]interface{}{"service.instance.id": "  "}); got != "env-id" {
		t.Fatalf("blank caller instance id = %q, want env-id", got)
	}
	if got := resolveInstanceID(map[string]interface{}{"service.instance.id": 42}); got != "env-id" {
		t.Fatalf("non-string caller instance id = %q, want env-id", got)
	}
}

func TestInstanceIDEnvOverrides(t *testing.T) {
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", " env-id ")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=attrs-id")
	if got := resolveInstanceID(nil); got != "env-id" {
		t.Fatalf("instance id = %q, want env-id", got)
	}
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "env=prod, service.instance.id = attrs-id ,other=x")
	if got := resolveInstanceID(nil); got != "attrs-id" {
		t.Fatalf("instance id = %q, want attrs-id", got)
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=,broken-pair")
	host, err := os.Hostname()
	if err == nil && host != "" {
		if got := resolveInstanceID(nil); got != host {
			t.Fatalf("instance id = %q, want hostname %q", got, host)
		}
	}
}

func TestInstanceIDHostnameFailureFallsBackToUUID(t *testing.T) {
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	orig := hostname
	hostname = func() (string, error) { return "", errors.New("no hostname") }
	defer func() { hostname = orig }()

	got := resolveInstanceID(nil)
	if len(got) != 36 || strings.Count(got, "-") != 4 {
		t.Fatalf("fallback instance id = %q, want a UUID", got)
	}
	if again := resolveInstanceID(nil); again != got {
		t.Fatalf("fallback instance id changed between calls: %q then %q", got, again)
	}
	hostname = func() (string, error) { return "", nil }
	if got := resolveInstanceID(nil); len(got) != 36 {
		t.Fatalf("empty-hostname instance id = %q, want a UUID", got)
	}
}

func TestRandomUUID(t *testing.T) {
	if got := randomUUID(); len(got) != 36 || got[14] != '4' {
		t.Fatalf("randomUUID = %q, want a version 4 UUID", got)
	}
	orig := randomRead
	randomRead = func(b []byte) (int, error) { return 0, errors.New("no randomness") }
	defer func() { randomRead = orig }()
	if got := randomUUID(); got != "00000000-0000-4000-8000-000000000000" {
		t.Fatalf("randomUUID without randomness = %q", got)
	}
}

func TestInstanceIDInClientResource(t *testing.T) {
	t.Setenv("OTEL_SERVICE_INSTANCE_ID", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("instance-svc"), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	again, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("instance-svc"), WithLogger("erroronly"))
	if err != nil || again != client {
		t.Fatal("same options must return the same singleton")
	}
	other, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("instance-svc"),
		WithResourceAttributes(map[string]interface{}{"service.instance.id": "replica-2"}),
		WithLogger("erroronly"))
	if err != nil || other == client {
		t.Fatal("a different instance id must not share a singleton")
	}
	_ = other.Shutdown(context.Background())
}
