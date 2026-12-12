package gotel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// testTelemetry captures what the middleware emits.
type testTelemetry struct {
	logs    *bytes.Buffer
	spans   *tracetest.SpanRecorder
	metrics *sdkmetric.ManualReader
}

// newRegressionMiddleware builds the middleware with a real SDK tracer (so spans
// have valid trace IDs) and a JSON logger writing into the returned buffer.
func newRegressionMiddleware(
	t *testing.T,
	level slog.Level,
	handler http.Handler,
	options ...TracingMiddlewareOption,
) (http.Handler, *bytes.Buffer) {
	t.Helper()

	mw, telemetry := newInstrumentedMiddleware(t, level, handler, options...)

	return mw, telemetry.logs
}

// newInstrumentedMiddleware is like newRegressionMiddleware but also records spans and metrics.
func newInstrumentedMiddleware(
	t *testing.T,
	level slog.Level,
	handler http.Handler,
	options ...TracingMiddlewareOption,
) (http.Handler, *testTelemetry) {
	t.Helper()

	telemetry := &testTelemetry{
		logs:    &bytes.Buffer{},
		spans:   tracetest.NewSpanRecorder(),
		metrics: sdkmetric.NewManualReader(),
	}

	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(telemetry.spans))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(telemetry.metrics))

	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})

	exporters := &OTelExporters{
		Tracer: &Tracer{tp.Tracer("regression")},
		Meter:  mp.Meter("regression"),
		Logger: slog.New(slog.NewJSONHandler(telemetry.logs, &slog.HandlerOptions{Level: level})),
		Shutdown: func(context.Context) error {
			return nil
		},
	}

	return NewTracingMiddleware(exporters, options...)(handler), telemetry
}

// onlySpan returns the single ended span.
func (tt *testTelemetry) onlySpan(t *testing.T) sdktrace.ReadOnlySpan {
	t.Helper()

	spans := tt.spans.Ended()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}

	return spans[0]
}

// durationMethods returns the http.request.method values recorded on the duration metric.
func (tt *testTelemetry) durationMethods(t *testing.T) []string {
	t.Helper()

	var data metricdata.ResourceMetrics
	if err := tt.metrics.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}

	var methods []string

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			if m.Name != "http.server.request.duration" || !ok {
				continue
			}

			for _, point := range histogram.DataPoints {
				value, _ := point.Attributes.Value(semconv.HTTPRequestMethodKey)
				methods = append(methods, value.AsString())
			}
		}
	}

	return methods
}

func spanAttr(span sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, attr := range span.Attributes() {
		if attr.Key == key {
			return attr.Value, true
		}
	}

	return attribute.Value{}, false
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

func TestMiddlewareRedactsQueryParams(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	testCases := []struct {
		Name     string
		Options  []TracingMiddlewareOption
		Query    string
		Expected string
	}{
		{
			Name:     "default params",
			Expected: "/x?access_token=[REDACTED]&tenant=acme",
		},
		{
			Name:     "custom params",
			Options:  []TracingMiddlewareOption{WithSensitiveQueryParams([]string{"Tenant"})},
			Expected: "/x?access_token=abc&tenant=[REDACTED]",
		},
		{
			Name:     "disabled",
			Options:  []TracingMiddlewareOption{WithSensitiveQueryParams([]string{})},
			Expected: "/x?access_token=abc&tenant=acme",
		},
		{
			Name:     "blank names are ignored",
			Options:  []TracingMiddlewareOption{WithSensitiveQueryParams([]string{"", "  ", "tenant"})},
			Query:    "?=empty-key&tenant=acme",
			Expected: "/x?=empty-key&tenant=[REDACTED]",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			query := tc.Query
			if query == "" {
				query = "?access_token=abc&tenant=acme"
			}

			mw, buf := newRegressionMiddleware(t, slog.LevelInfo, handler, tc.Options...)
			mw.ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequest(http.MethodGet, "/x"+query, nil))

			request, _ := lastHTTPLog(t, buf)["request"].(map[string]any)
			if request["url"] != tc.Expected {
				t.Errorf("expected url %q, got %v", tc.Expected, request["url"])
			}
		})
	}
}

// countingReader yields size bytes of 'a' and counts how many bytes were read.
type countingReader struct {
	size int
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.read >= c.size {
		return 0, io.EOF
	}

	n := min(len(p), c.size-c.read)
	for i := range n {
		p[i] = 'a'
	}

	c.read += n

	return n, nil
}

func TestDebugRequestBodyLargeBody(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	size := 10 * maxLogBodySize

	t.Run("known content length is not read", func(t *testing.T) {
		body := &countingReader{size: size}
		req := httptest.NewRequest(http.MethodPost, "/x", body)
		req.ContentLength = int64(size)

		got, captured, err := debugRequestBody(httptest.NewRecorder(), req, logger)
		if err != nil || captured || got != "" {
			t.Fatalf("expected body to be skipped, got captured=%v err=%v", captured, err)
		}

		if body.read != 0 {
			t.Errorf("expected no bytes read, got %d", body.read)
		}
	})

	t.Run("unknown content length reads at most the limit and replays the body", func(t *testing.T) {
		body := &countingReader{size: size}
		req := httptest.NewRequest(http.MethodPost, "/x", body)
		req.ContentLength = -1

		got, captured, err := debugRequestBody(httptest.NewRecorder(), req, logger)
		if err != nil || captured || got != "" {
			t.Fatalf("expected body to be skipped, got captured=%v err=%v", captured, err)
		}

		if body.read > maxLogBodySize+1 {
			t.Errorf("expected at most %d bytes buffered, got %d", maxLogBodySize+1, body.read)
		}

		n, err := io.Copy(io.Discard, req.Body)
		if err != nil {
			t.Fatal(err)
		}

		if n != int64(size) {
			t.Errorf("expected the handler to receive %d bytes, got %d", size, n)
		}
	})
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("connection reset")
}

func TestDebugRequestBodyReadError(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x", failingReader{})
	rec := httptest.NewRecorder()

	_, _, err := debugRequestBody(rec, req, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("expected the read error to be returned")
	}

	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("expected 422, got %d", rec.Code)
	}
}

func TestMiddlewareLargeBodiesOmittedFromDebugLog(t *testing.T) {
	large := strings.Repeat("a", 2*maxLogBodySize)

	var received int64

	mw, buf := newRegressionMiddleware(t, slog.LevelDebug,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(large))
		}))

	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(large))
	req.Header.Set(contentTypeHeader, "text/plain")
	req.ContentLength = -1 // force the streaming path

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if received != int64(len(large)) {
		t.Errorf("expected handler to receive %d bytes, got %d", len(large), received)
	}

	if rec.Body.Len() != len(large) {
		t.Errorf("expected client to receive %d bytes, got %d", len(large), rec.Body.Len())
	}

	record := lastHTTPLog(t, buf)
	request, _ := record["request"].(map[string]any)
	response, _ := record["response"].(map[string]any)

	if _, ok := request["body"]; ok {
		t.Error("expected large request body to be omitted from the log")
	}

	if _, ok := response["body"]; ok {
		t.Error("expected large response body to be omitted from the log")
	}
}

func TestMiddlewareSmallBodiesInDebugLog(t *testing.T) {
	mw, buf := newRegressionMiddleware(t, slog.LevelDebug,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte("pong"))
		}))

	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("ping"))
	req.Header.Set(contentTypeHeader, "text/plain")
	mw.ServeHTTP(httptest.NewRecorder(), req)

	record := lastHTTPLog(t, buf)
	request, _ := record["request"].(map[string]any)
	response, _ := record["response"].(map[string]any)

	if request["body"] != "ping" || response["body"] != "pong" {
		t.Errorf("expected bodies ping/pong, got %v/%v", request["body"], response["body"])
	}
}

func TestCappedBuffer(t *testing.T) {
	c := newCappedBuffer(5)

	for _, chunk := range []string{"abc", "defg", "hij"} {
		n, err := c.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("expected full write of %d bytes, got n=%d err=%v", len(chunk), n, err)
		}
	}

	if c.String() != "abcde" || !c.Truncated() {
		t.Errorf("expected %q truncated, got %q truncated=%v", "abcde", c.String(), c.Truncated())
	}
}

func TestMiddlewareNormalizesHTTPMethod(t *testing.T) {
	testCases := []struct {
		Method           string
		ExpectedMethod   string
		ExpectedSpanName string
		ExpectedOriginal string
	}{
		{Method: http.MethodGet, ExpectedMethod: "GET", ExpectedSpanName: "GET"},
		{Method: "QUERY", ExpectedMethod: "QUERY", ExpectedSpanName: "QUERY"},
		{Method: "FOOBAR", ExpectedMethod: "_OTHER", ExpectedSpanName: "HTTP", ExpectedOriginal: "FOOBAR"},
		// Matching is case-sensitive per the semantic conventions.
		{Method: "get", ExpectedMethod: "_OTHER", ExpectedSpanName: "HTTP", ExpectedOriginal: "get"},
	}

	for _, tc := range testCases {
		t.Run(tc.Method, func(t *testing.T) {
			mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo,
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}))

			mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.Method, "/x", nil))

			span := telemetry.onlySpan(t)
			if span.Name() != tc.ExpectedSpanName {
				t.Errorf("expected span name %q, got %q", tc.ExpectedSpanName, span.Name())
			}

			if method, _ := spanAttr(span, semconv.HTTPRequestMethodKey); method.AsString() != tc.ExpectedMethod {
				t.Errorf("expected span method %q, got %q", tc.ExpectedMethod, method.AsString())
			}

			original, hasOriginal := spanAttr(span, semconv.HTTPRequestMethodOriginalKey)
			if tc.ExpectedOriginal == "" && hasOriginal {
				t.Errorf("expected no http.request.method_original, got %q", original.AsString())
			}

			if tc.ExpectedOriginal != "" && original.AsString() != tc.ExpectedOriginal {
				t.Errorf("expected http.request.method_original %q, got %q", tc.ExpectedOriginal, original.AsString())
			}

			methods := telemetry.durationMethods(t)
			if len(methods) != 1 || methods[0] != tc.ExpectedMethod {
				t.Errorf("expected metric method [%s], got %v", tc.ExpectedMethod, methods)
			}
		})
	}
}

func TestMiddlewareUnknownMethodsShareOneMetricSeries(t *testing.T) {
	mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

	for _, method := range []string{"AAA", "BBB", "CCC", "DDD"} {
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/x", nil))
	}

	if methods := telemetry.durationMethods(t); len(methods) != 1 || methods[0] != "_OTHER" {
		t.Errorf("expected a single _OTHER series, got %v", methods)
	}
}

func decodePanicResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}

	if contentType := rec.Header().Get(contentTypeHeader); contentType != contentTypeProblemJSON {
		t.Errorf("expected Content-Type %q, got %q", contentTypeProblemJSON, contentType)
	}

	body := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON body %q: %v", rec.Body.String(), err)
	}

	return body
}

func TestMiddlewarePanicResponseHidesDetailsByDefault(t *testing.T) {
	mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("db password=hunter2")
		}))

	req := httptest.NewRequest(http.MethodGet, "/panic?token=abc", nil)
	req.Header.Set("X-Request-ID", "req-123")

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatalf("panic details leaked to the client: %s", rec.Body.String())
	}

	body := decodePanicResponse(t, rec)
	extensions, _ := body["extensions"].(map[string]any)

	if extensions["request_id"] != "req-123" {
		t.Errorf("expected request_id req-123, got %v", extensions["request_id"])
	}

	if _, ok := extensions["cause"]; ok {
		t.Error("expected no cause in the response")
	}

	if body["instance"] != "/panic" || body["title"] != "Internal Server Error" ||
		body["status"] != float64(http.StatusInternalServerError) || body["type"] != "about:blank" {
		t.Errorf("unexpected problem details: %v", body)
	}

	// The details must still be available to operators.
	if !strings.Contains(telemetry.logs.String(), "hunter2") {
		t.Error("expected the panic value in the log")
	}

	span := telemetry.onlySpan(t)

	var exceptionMessage string

	for _, event := range span.Events() {
		if event.Name != semconv.ExceptionEventName {
			continue
		}

		for _, attr := range event.Attributes {
			if attr.Key == semconv.ExceptionMessageKey {
				exceptionMessage = attr.Value.AsString()
			}
		}
	}

	if exceptionMessage != "db password=hunter2" {
		t.Errorf("expected an exception event with the panic message, got %q", exceptionMessage)
	}

	if value, _ := spanAttr(span, "exception.error"); value.AsString() != "db password=hunter2" {
		t.Errorf("expected exception.error attribute, got %q", value.AsString())
	}
}

func TestMiddlewarePanicResponseExposeDetails(t *testing.T) {
	mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(errors.New("boom"))
		}),
		WithExposePanicDetails(true),
	)

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic", nil))

	extensions, _ := decodePanicResponse(t, rec)["extensions"].(map[string]any)
	if extensions["cause"] != "boom" {
		t.Errorf("expected cause %q, got %v", "boom", extensions["cause"])
	}

	// Error values used to be JSON-marshalled to "{}".
	if value, _ := spanAttr(telemetry.onlySpan(t), "exception.error"); value.AsString() != "boom" {
		t.Errorf("expected exception.error %q, got %q", "boom", value.AsString())
	}
}
