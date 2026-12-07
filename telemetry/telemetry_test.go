package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/sdk/resource"
)

func TestInitIDsOnlyWhenNoEndpoint(t *testing.T) {
	// Unset env vars for this test.
	for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(key, "")
	}

	ctx := context.Background()
	shutdown, err := Init(ctx, "test-service", "")
	if err != nil {
		t.Fatalf("Init() returned error: %v", err)
	}
	defer func() { _ = shutdown(ctx) }()

	// When no endpoint is set, spans are not recorded but still carry ids,
	// and a child span shares its parent's trace id.
	tracer := Tracer()
	parentCtx, span := tracer.Start(ctx, "test-span")
	defer span.End()
	if span.IsRecording() {
		t.Error("expected non-recording span when no endpoint is configured")
	}
	if !span.SpanContext().IsValid() {
		t.Error("expected valid trace and span ids when no endpoint is configured")
	}
	_, child := tracer.Start(parentCtx, "child-span")
	defer child.End()
	if child.SpanContext().TraceID() != span.SpanContext().TraceID() {
		t.Error("expected child span to share the parent's trace id")
	}
	if child.SpanContext().SpanID() == span.SpanContext().SpanID() {
		t.Error("expected child span to get its own span id")
	}
}

func TestTracerReturnsNonNil(t *testing.T) {
	tracer := Tracer()
	if tracer == nil {
		t.Fatal("Tracer() returned nil")
	}
}

func TestHasOTLPEnvFalseByDefault(t *testing.T) {
	for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(key, "")
	}
	if hasOTLPEnv() {
		t.Error("hasOTLPEnv() should return false when env vars are unset")
	}
}

func TestHasOTLPEnvTrue(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4318")
	if !hasOTLPEnv() {
		t.Error("hasOTLPEnv() should return true when OTEL_EXPORTER_OTLP_ENDPOINT is set")
	}
}

func TestStripScheme(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"https://tempo.example.com", "tempo.example.com"},
		{"http://localhost:4318", "localhost:4318"},
		{"tempo.example.com:4318", "tempo.example.com:4318"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := stripScheme(tt.input); got != tt.want {
			t.Errorf("stripScheme(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestInitWithEndpoint(t *testing.T) {
	var (
		mu      sync.Mutex
		payload []byte
	)
	// Start a test HTTP server to act as an OTLP collector.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("failed to read OTLP request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		payload = append(payload, body...)
		mu.Unlock()
		// Accept any OTLP request and return success.
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Clear env vars so the endpoint and wire format come solely from defaults and the argument.
	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_COMPRESSION",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION",
	} {
		t.Setenv(key, "")
	}

	ctx := context.Background()
	shutdown, err := Init(ctx, "test-svc", server.URL)
	if err != nil {
		t.Fatalf("Init() with endpoint returned error: %v", err)
	}

	// The tracer should produce recording spans.
	tracer := Tracer()
	_, span := tracer.Start(ctx, "test-span")
	if !span.IsRecording() {
		t.Error("expected recording span when endpoint is configured")
	}
	span.End()

	// Shutdown should flush without error.
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown() returned error: %v", err)
	}

	mu.Lock()
	got := append([]byte(nil), payload...)
	mu.Unlock()
	if !bytes.Contains(got, []byte("test-svc")) {
		t.Errorf("exported OTLP payload missing service.name %q", "test-svc")
	}
	if wantSchema := resource.Default().SchemaURL(); wantSchema != "" && !bytes.Contains(got, []byte(wantSchema)) {
		t.Errorf("exported OTLP payload missing default resource schema URL %q", wantSchema)
	}
}

func TestInitWithHTTPSEndpoint(t *testing.T) {
	// Test that an https endpoint does not use insecure transport.
	// We use a TLS test server.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
	} {
		t.Setenv(key, "")
	}

	ctx := context.Background()
	// Init should succeed even though we can't actually export (cert mismatch).
	// The exporter is created lazily so Init itself should not fail.
	shutdown, err := Init(ctx, "test-svc-tls", server.URL)
	if err != nil {
		t.Fatalf("Init() with TLS endpoint returned error: %v", err)
	}
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown() returned error: %v", err)
	}
}

func TestInitWithEnvEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Set endpoint via env var, pass empty string to Init.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "")

	ctx := context.Background()
	shutdown, err := Init(ctx, "test-svc-env", "")
	if err != nil {
		t.Fatalf("Init() with env endpoint returned error: %v", err)
	}

	tracer := Tracer()
	_, span := tracer.Start(ctx, "env-span")
	if !span.IsRecording() {
		t.Error("expected recording span when env endpoint is configured")
	}
	span.End()

	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown() returned error: %v", err)
	}
}

func TestInitWithTracesEnvEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "")

	ctx := context.Background()
	shutdown, err := Init(ctx, "test-svc-traces", "")
	if err != nil {
		t.Fatalf("Init() with traces env endpoint returned error: %v", err)
	}

	tracer := Tracer()
	_, span := tracer.Start(ctx, "traces-span")
	if !span.IsRecording() {
		t.Error("expected recording span when traces env endpoint is configured")
	}
	span.End()

	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown() returned error: %v", err)
	}
}

func TestShouldUseInsecure(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		envVars  map[string]string
		want     bool
	}{
		{
			name:     "localhost is insecure",
			endpoint: "localhost:4318",
			want:     true,
		},
		{
			name:     "127.0.0.1 is insecure",
			endpoint: "127.0.0.1:4318",
			want:     true,
		},
		{
			name:     "http scheme is insecure",
			endpoint: "http://tempo.example.com:4318",
			want:     true,
		},
		{
			name:     "https scheme is secure",
			endpoint: "https://tempo.example.com",
			want:     false,
		},
		{
			name:     "bare hostname defaults to secure",
			endpoint: "tempo.example.com:4318",
			want:     false,
		},
		{
			name:     "empty endpoint defaults to insecure (localhost dev)",
			endpoint: "",
			want:     true,
		},
		{
			name:     "env var override insecure=true",
			endpoint: "https://tempo.example.com",
			envVars:  map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "true"},
			want:     true,
		},
		{
			name:     "env var override insecure=false",
			endpoint: "localhost:4318",
			envVars:  map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "false"},
			want:     false,
		},
		{
			name:     "env endpoint with https",
			endpoint: "",
			envVars:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://tempo.example.com"},
			want:     false,
		},
		{
			name:     "env endpoint with http",
			endpoint: "",
			envVars:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://tempo.local:4318"},
			want:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear all relevant env vars.
			for _, key := range []string{
				"OTEL_EXPORTER_OTLP_INSECURE",
				"OTEL_EXPORTER_OTLP_ENDPOINT",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
			} {
				t.Setenv(key, "")
			}
			for k, v := range tt.envVars {
				t.Setenv(k, v)
			}

			if got := shouldUseInsecure(tt.endpoint); got != tt.want {
				t.Errorf("shouldUseInsecure(%q) = %v, want %v", tt.endpoint, got, tt.want)
			}
		})
	}
}
