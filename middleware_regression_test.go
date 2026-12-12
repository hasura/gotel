package gotel

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// newRegressionMiddleware builds the middleware with a real SDK tracer (so spans
// have valid trace IDs) and a JSON logger writing into the returned buffer.
func newRegressionMiddleware(
	t *testing.T,
	level slog.Level,
	handler http.Handler,
	options ...TracingMiddlewareOption,
) (http.Handler, *bytes.Buffer) {
	t.Helper()

	buf := &bytes.Buffer{}
	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	exporters := &OTelExporters{
		Tracer: &Tracer{tp.Tracer("regression")},
		Meter:  otel.Meter("regression"),
		Logger: slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})),
		Shutdown: func(context.Context) error {
			return nil
		},
	}

	return NewTracingMiddleware(exporters, options...)(handler), buf
}

// lastHTTPLog decodes the last http-log record from the buffer.
func lastHTTPLog(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()

	var last map[string]any

	for line := range strings.Lines(buf.String()) {
		record := map[string]any{}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}

		if record["type"] == "http-log" {
			last = record
		}
	}

	if last == nil {
		t.Fatalf("no http-log record found in: %s", buf.String())
	}

	return last
}

func TestMiddlewareImplicitStatusOK(t *testing.T) {
	mw, buf := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/empty", nil))

	record := lastHTTPLog(t, buf)
	response, _ := record["response"].(map[string]any)

	if status := response["status"]; status != float64(http.StatusOK) {
		t.Errorf("expected logged status 200, got %v", status)
	}

	if record["msg"] != http.StatusText(http.StatusOK) {
		t.Errorf("expected log message %q, got %q", http.StatusText(http.StatusOK), record["msg"])
	}
}

func TestMiddlewareRequestIDUsesServerSpanTraceID(t *testing.T) {
	var handlerTraceID trace.TraceID

	mw, buf := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			handlerTraceID = trace.SpanContextFromContext(r.Context()).TraceID()
		}))

	mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))

	if !handlerTraceID.IsValid() {
		t.Fatal("expected a valid trace ID in the handler context")
	}

	if got := lastHTTPLog(t, buf)["request_id"]; got != handlerTraceID.String() {
		t.Errorf("expected request_id %s, got %v", handlerTraceID, got)
	}
}

func TestMiddlewareRepanicsErrAbortHandler(t *testing.T) {
	mw, _ := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))

	rec := httptest.NewRecorder()

	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler { //nolint:errorlint,err113
			t.Errorf("expected http.ErrAbortHandler to be re-panicked, got %v", recovered)
		}

		if rec.Body.Len() != 0 {
			t.Errorf("expected no response body, got %q", rec.Body.String())
		}
	}()

	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/abort", nil))
}

func TestMiddlewarePanicAfterHeadersWritten(t *testing.T) {
	mw, _ := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))

			panic("late failure")
		}))

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/late-panic", nil))

	if rec.Body.String() != "partial" {
		t.Errorf("expected the partial body to be left untouched, got %q", rec.Body.String())
	}
}

func TestMiddlewarePanicBeforeHeadersWritten(t *testing.T) {
	mw, _ := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("early failure")
		}))

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/early-panic", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", rec.Code)
	}

	if !strings.Contains(rec.Body.String(), "Internal Server Error") {
		t.Errorf("expected error JSON body, got %q", rec.Body.String())
	}
}

func TestMiddlewareDebugPathsCaseInsensitive(t *testing.T) {
	mw, buf := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
		WithDebugPaths([]string{"/Ready"}),
	)

	mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/Ready", nil))

	if buf.Len() != 0 {
		t.Errorf("expected /Ready to be logged at debug level only, got: %s", buf.String())
	}
}

func hasDefaultGoMetrics(t *testing.T) bool {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}

	for _, family := range families {
		if family.GetName() == "go_goroutines" {
			return true
		}
	}

	return false
}

func TestDisableGoMetrics(t *testing.T) {
	// The default Prometheus registry is global; restore the default collectors afterwards.
	t.Cleanup(func() {
		_ = prometheus.Register(collectors.NewGoCollector())
		_ = prometheus.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	})

	falseVal, trueVal := false, true

	_, err := setupOTelMetricsProvider(context.Background(),
		&OTLPConfig{DisableGoMetrics: &falseVal}, newResource("test", "v0"), true)
	if err != nil {
		t.Fatal(err)
	}

	if !hasDefaultGoMetrics(t) {
		t.Error("expected Go metrics to stay registered when DisableGoMetrics=false")
	}

	_, err = setupOTelMetricsProvider(context.Background(),
		&OTLPConfig{DisableGoMetrics: &trueVal}, newResource("test", "v0"), true)
	if err != nil {
		t.Fatal(err)
	}

	if hasDefaultGoMetrics(t) {
		t.Error("expected Go metrics to be unregistered when DisableGoMetrics=true")
	}
}
