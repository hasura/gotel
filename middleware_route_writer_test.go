package gotel

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// durationAttrSets returns the attribute sets recorded on the request duration metric.
func (tt *testTelemetry) durationAttrSets(t *testing.T) []attribute.Set {
	t.Helper()

	var data metricdata.ResourceMetrics
	if err := tt.metrics.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}

	var sets []attribute.Set

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			if m.Name != "http.server.request.duration" || !ok {
				continue
			}

			for _, point := range histogram.DataPoints {
				sets = append(sets, point.Attributes)
			}
		}
	}

	return sets
}

// onlyDurationAttrs returns the attributes of the single duration metric series.
func (tt *testTelemetry) onlyDurationAttrs(t *testing.T) attribute.Set {
	t.Helper()

	sets := tt.durationAttrSets(t)
	if len(sets) != 1 {
		t.Fatalf("expected 1 metric series, got %d", len(sets))
	}

	return sets[0]
}

func okHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func TestMiddlewareServerAddress(t *testing.T) {
	t.Run("span only by default", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler))

		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Host = "attacker-123.example:8443"
		mw.ServeHTTP(httptest.NewRecorder(), req)

		span := telemetry.onlySpan(t)
		if value, _ := spanAttr(span, semconv.ServerAddressKey); value.AsString() != "attacker-123.example" {
			t.Errorf("expected span server.address without the port, got %q", value.AsString())
		}

		if value, _ := spanAttr(span, semconv.ServerPortKey); value.AsInt64() != 8443 {
			t.Errorf("expected span server.port 8443, got %d", value.AsInt64())
		}

		attrs := telemetry.onlyDurationAttrs(t)
		if attrs.HasValue(semconv.ServerAddressKey) || attrs.HasValue(semconv.ServerPortKey) {
			t.Errorf("expected no server.address/server.port on metrics, got %v", attrs.Encoded(attribute.DefaultEncoder()))
		}
	})

	t.Run("many Host headers share one metric series", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler))

		for _, host := range []string{"a.example", "b.example", "c.example:1234"} {
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.Host = host
			mw.ServeHTTP(httptest.NewRecorder(), req)
		}

		if sets := telemetry.durationAttrSets(t); len(sets) != 1 {
			t.Errorf("expected 1 metric series, got %d", len(sets))
		}
	})

	t.Run("opt in to metrics", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler),
			WithServerAddressMetrics(true))

		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Host = "api.example"
		mw.ServeHTTP(httptest.NewRecorder(), req)

		attrs := telemetry.onlyDurationAttrs(t)
		if value, _ := attrs.Value(semconv.ServerAddressKey); value.AsString() != "api.example" {
			t.Errorf("expected metric server.address api.example, got %q", value.AsString())
		}

		if value, _ := attrs.Value(semconv.ServerPortKey); value.AsInt64() != 80 {
			t.Errorf("expected default metric server.port 80, got %d", value.AsInt64())
		}
	})

	t.Run("https scheme from TLS", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler))

		// httptest.NewRequest sets req.TLS for https targets.
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://api.example/x", nil))

		span := telemetry.onlySpan(t)
		if value, _ := spanAttr(span, semconv.URLSchemeKey); value.AsString() != "https" {
			t.Errorf("expected url.scheme https, got %q", value.AsString())
		}

		if value, _ := spanAttr(span, semconv.ServerPortKey); value.AsInt64() != 443 {
			t.Errorf("expected server.port 443, got %d", value.AsInt64())
		}
	})
}

func TestServeMuxRoute(t *testing.T) {
	testCases := map[string]string{
		"":                            "",
		"/":                           "/",
		"/{$}":                        "/",
		"/users/{id}":                 "/users/{id}",
		"GET /users/{id}":             "/users/{id}",
		"GET example.com/users/{id}":  "/users/{id}",
		"example.com/files/{path...}": "/files/{path...}",
		"POST /items/{$}":             "/items/",
	}

	for pattern, expected := range testCases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Pattern = pattern

		if got := ServeMuxRoute(req); got != expected {
			t.Errorf("ServeMuxRoute(%q): expected %q, got %q", pattern, expected, got)
		}
	}
}

func assertRoute(t *testing.T, telemetry *testTelemetry, expectedRoute, expectedSpanName string) {
	t.Helper()

	span := telemetry.onlySpan(t)
	if span.Name() != expectedSpanName {
		t.Errorf("expected span name %q, got %q", expectedSpanName, span.Name())
	}

	spanRoute, hasSpanRoute := spanAttr(span, semconv.HTTPRouteKey)
	metricAttrs := telemetry.onlyDurationAttrs(t)
	metricRoute, hasMetricRoute := metricAttrs.Value(semconv.HTTPRouteKey)

	if expectedRoute == "" {
		if hasSpanRoute || hasMetricRoute {
			t.Errorf("expected no http.route, got span %q metric %q", spanRoute.AsString(), metricRoute.AsString())
		}

		return
	}

	if spanRoute.AsString() != expectedRoute || metricRoute.AsString() != expectedRoute {
		t.Errorf("expected http.route %q, got span %q metric %q",
			expectedRoute, spanRoute.AsString(), metricRoute.AsString())
	}
}

func TestMiddlewareHTTPRoute(t *testing.T) {
	newMux := func() *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /users/{id}", okHandler)

		return mux
	}

	t.Run("middleware wraps the mux", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, newMux())
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/42", nil))

		assertRoute(t, telemetry, "/users/{id}", "GET /users/{id}")
	})

	t.Run("mux wraps the middleware", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler))

		mux := http.NewServeMux()
		mux.Handle("/items/{id}", mw)
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/7", nil))

		assertRoute(t, telemetry, "/items/{id}", "GET /items/{id}")
	})

	t.Run("unmatched request has no route", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, newMux())
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/nope/1", nil))

		assertRoute(t, telemetry, "", "GET")
	})

	t.Run("many paths share one metric series", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, newMux())

		for _, id := range []string{"1", "2", "3", "4"} {
			mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/"+id, nil))
		}

		if sets := telemetry.durationAttrSets(t); len(sets) != 1 {
			t.Errorf("expected 1 metric series, got %d", len(sets))
		}
	})

	t.Run("high cardinality spans keep the path in the name", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, newMux(), WithHighCardinalitySpans(true))
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/42", nil))

		assertRoute(t, telemetry, "/users/{id}", "GET /users/42")
	})

	t.Run("custom route func", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, http.HandlerFunc(okHandler),
			WithRouteFunc(func(*http.Request) string { return "/custom/{x}" }))
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/custom/1", nil))

		assertRoute(t, telemetry, "/custom/{x}", "GET /custom/{x}")
	})

	t.Run("nil route func disables", func(t *testing.T) {
		mw, telemetry := newInstrumentedMiddleware(t, slog.LevelInfo, newMux(), WithRouteFunc(nil))
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/42", nil))

		assertRoute(t, telemetry, "", "GET")
	})
}

// plainWriter implements only http.ResponseWriter.
type plainWriter struct {
	header http.Header
	body   strings.Builder
	code   int
}

func (p *plainWriter) Header() http.Header         { return p.header }
func (p *plainWriter) Write(b []byte) (int, error) { return p.body.Write(b) }
func (p *plainWriter) WriteHeader(code int)        { p.code = code }

func TestNewWrapResponseWriterCapabilities(t *testing.T) {
	check := func(t *testing.T, w http.ResponseWriter, flusher, hijacker, readerFrom bool) {
		t.Helper()

		ww := NewWrapResponseWriter(w, 1)
		_, isFlusher := ww.(http.Flusher)
		_, isHijacker := ww.(http.Hijacker)
		_, isReaderFrom := ww.(io.ReaderFrom)

		if isFlusher != flusher || isHijacker != hijacker || isReaderFrom != readerFrom {
			t.Errorf("expected flusher=%v hijacker=%v readerFrom=%v, got %v %v %v",
				flusher, hijacker, readerFrom, isFlusher, isHijacker, isReaderFrom)
		}
	}

	t.Run("plain writer gets no extra capabilities", func(t *testing.T) {
		check(t, &plainWriter{header: http.Header{}}, false, false, false)
	})

	t.Run("recorder is a flusher only", func(t *testing.T) {
		check(t, httptest.NewRecorder(), true, false, false)
	})

	t.Run("net/http HTTP/1 response has all capabilities", func(t *testing.T) {
		mw, _ := newRegressionMiddleware(t, slog.LevelInfo,
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, isFlusher := w.(http.Flusher)
				_, isHijacker := w.(http.Hijacker)
				_, isReaderFrom := w.(io.ReaderFrom)

				if !isFlusher || !isHijacker || !isReaderFrom {
					t.Errorf("expected all capabilities through the middleware, got flusher=%v hijacker=%v readerFrom=%v",
						isFlusher, isHijacker, isReaderFrom)
				}
			}))

		server := httptest.NewServer(mw)
		defer server.Close()

		resp, err := http.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
	})
}

func TestMiddlewareFlush(t *testing.T) {
	mw, buf := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("chunk"))
			w.(http.Flusher).Flush() //nolint:forcetypeassert
		}))

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))

	if !rec.Flushed {
		t.Error("expected the underlying writer to be flushed")
	}

	response, _ := lastHTTPLog(t, buf)["response"].(map[string]any)
	if response["status"] != float64(http.StatusOK) || response["size"] != float64(len("chunk")) {
		t.Errorf("unexpected logged response: %v", response)
	}
}

func TestResponseControllerThroughWrapper(t *testing.T) {
	rec := httptest.NewRecorder()

	// basicWriter does not implement http.Flusher itself; ResponseController reaches the
	// recorder through Unwrap.
	if err := http.NewResponseController(&basicWriter{ResponseWriter: rec}).Flush(); err != nil {
		t.Fatal(err)
	}

	if !rec.Flushed {
		t.Error("expected the recorder to be flushed")
	}
}

func TestMiddlewareHijack(t *testing.T) {
	mw, buf := newRegressionMiddleware(t, slog.LevelInfo,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack() //nolint:forcetypeassert
			if err != nil {
				t.Error(err)

				return
			}
			defer conn.Close()

			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\nhijacked")
			_ = rw.Flush()
		}))

	// httptest.Server.Close does not wait for hijacked connections, so signal when the
	// middleware has returned (and logged) before reading the log.
	done := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)

		mw.ServeHTTP(w, r)
	}))
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if string(body) != "hijacked" {
		t.Errorf("expected the hijacked response, got %q", body)
	}

	<-done

	response, _ := lastHTTPLog(t, buf)["response"].(map[string]any)
	if response["status"] != float64(http.StatusSwitchingProtocols) {
		t.Errorf("expected a hijacked request to be logged as 101, got %v", response["status"])
	}
}

func TestMiddlewareReadFrom(t *testing.T) {
	payload := strings.Repeat("x", 64*1024)

	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			mw, buf := newRegressionMiddleware(t, level,
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					// LimitReader hides strings.Reader's WriterTo, so ReadFrom is actually used.
					_, err := w.(io.ReaderFrom).ReadFrom( //nolint:forcetypeassert
						io.LimitReader(strings.NewReader(payload), int64(len(payload))))
					if err != nil {
						t.Error(err)
					}
				}))

			server := httptest.NewServer(mw)

			resp, err := http.Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}

			body, _ := io.ReadAll(bufio.NewReader(resp.Body))
			_ = resp.Body.Close()

			server.Close()

			if string(body) != payload {
				t.Errorf("expected %d bytes, got %d", len(payload), len(body))
			}

			response, _ := lastHTTPLog(t, buf)["response"].(map[string]any)
			if response["status"] != float64(http.StatusOK) || response["size"] != float64(len(payload)) {
				t.Errorf("unexpected logged status/size: %v %v", response["status"], response["size"])
			}

			// At debug level the body is teed, so it must still be captured.
			if level == slog.LevelDebug && response["body"] != payload {
				t.Error("expected the response body in the debug log")
			}
		})
	}
}

func TestFlushInDiscardMode(t *testing.T) {
	rec := httptest.NewRecorder()
	ww := NewWrapResponseWriter(rec, 1)
	ww.Discard()
	ww.(http.Flusher).Flush() //nolint:forcetypeassert

	if rec.Flushed || ww.Status() != 0 {
		t.Errorf("expected no flush and no status in discard mode, got flushed=%v status=%d", rec.Flushed, ww.Status())
	}
}
