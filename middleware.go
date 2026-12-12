package gotel

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/hasura/gotel/otelutils"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

type tracingMiddleware struct {
	Options                *tracingMiddlewareOptions
	Exporters              *OTelExporters
	Next                   http.Handler
	ActiveRequestsMetric   metric.Int64UpDownCounter
	RequestBodySizeMetric  metric.Int64Histogram
	ResponseBodySizeMetric metric.Int64Histogram
	RequestDurationMetric  metric.Float64Histogram
}

// NewTracingMiddleware creates a middleware with tracing and logger.
func NewTracingMiddleware(
	exporters *OTelExporters,
	options ...TracingMiddlewareOption,
) func(http.Handler) http.Handler {
	tmOptions := &tracingMiddlewareOptions{
		DebugPaths:           []string{"/metrics", "/health", "/healthz"},
		SensitiveQueryParams: otelutils.DefaultSensitiveQueryParams,
		RouteFunc:            ServeMuxRoute,
	}

	for _, option := range options {
		option(tmOptions)
	}

	// metrics follow the opentelemetry semantic convention
	// https://opentelemetry.io/docs/specs/semconv/http/http-metrics/
	requestDurationMetric, err := exporters.Meter.Float64Histogram(
		"http.server.request.duration",
		metric.WithDescription("Duration of HTTP server requests"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(
			0.005,
			0.01,
			0.025,
			0.05,
			0.075,
			0.1,
			0.25,
			0.5,
			0.75,
			1,
			2.5,
			5,
			7.5,
			10,
		),
	)
	if err != nil {
		panic(fmt.Errorf("failed to create http.server.request.duration metric: %w", err))
	}

	activeRequestsMetric, err := exporters.Meter.Int64UpDownCounter(
		"http.server.active_requests",
		metric.WithDescription("Number of active HTTP server requests"),
	)
	if err != nil {
		panic(fmt.Errorf("failed to create http.server.active_requests metric: %w", err))
	}

	requestBodySizeMetric, err := exporters.Meter.Int64Histogram(
		"http.server.request.body.size",
		metric.WithDescription("Size of HTTP server request bodies"),
		metric.WithUnit("By"),
	)
	if err != nil {
		panic(fmt.Errorf("failed to create http.server.request.body.size metric: %w", err))
	}

	responseBodySizeMetric, err := exporters.Meter.Int64Histogram(
		"http.server.response.body.size",
		metric.WithDescription("Size of HTTP server response bodies"),
		metric.WithUnit("By"),
	)
	if err != nil {
		panic(fmt.Errorf("failed to create http.server.response.body.size metric: %w", err))
	}

	return func(next http.Handler) http.Handler {
		return &tracingMiddleware{
			Options:                tmOptions,
			Exporters:              exporters,
			Next:                   next,
			RequestDurationMetric:  requestDurationMetric,
			RequestBodySizeMetric:  requestBodySizeMetric,
			ResponseBodySizeMetric: responseBodySizeMetric,
			ActiveRequestsMetric:   activeRequestsMetric,
		}
	}
}

// ServeHTTP handles and responds to an HTTP request.
func (tm *tracingMiddleware) ServeHTTP( //nolint:gocognit,gocyclo,cyclop,funlen,maintidx
	w http.ResponseWriter,
	r *http.Request,
) {
	start := time.Now()
	ctx := r.Context()
	span := trace.SpanFromContext(ctx)
	urlPath := strings.ToLower(r.URL.Path)

	// r.URL.Scheme is empty for server requests; TLS tells us whether this is HTTPS.
	urlScheme := r.URL.Scheme
	if urlScheme == "" {
		urlScheme = "http"
		if r.TLS != nil {
			urlScheme = "https"
		}
	}

	methodAttr, knownMethod := normalizeHTTPMethod(r.Method)

	metricAttrs := []attribute.KeyValue{
		methodAttr,
		semconv.URLScheme(urlScheme),
	}

	// server.address and server.port come from the client-controlled Host header, so they are
	// opt-in on metrics (as in the semantic conventions) to avoid unbounded series. They are
	// always set on the span, which is per request.
	serverAttrs := make([]attribute.KeyValue, 0, 2)

	serverHost, serverPort, _ := otelutils.SplitHostPort(r.Host, urlScheme)
	if serverHost != "" {
		serverAttrs = append(serverAttrs, semconv.ServerAddress(serverHost))
	}

	if serverPort > 0 {
		serverAttrs = append(serverAttrs, semconv.ServerPort(serverPort))
	}

	if tm.Options.ServerAddressMetrics {
		metricAttrs = append(metricAttrs, serverAttrs...)
	}

	// For debug paths no server span is started, and span is the parent span from the context.
	ownSpan := !slices.Contains(tm.Options.DebugPaths, urlPath)

	if ownSpan {
		ctx, span = tm.Exporters.Tracer.Start(
			otel.GetTextMapPropagator().
				Extract(r.Context(), propagation.HeaderCarrier(r.Header)),
			tm.Options.getRequestSpanName(r, knownMethod),
			trace.WithSpanKind(trace.SpanKindServer),
		)

		defer span.End()
	}

	// Use ctx (not r.Context()) so the request ID falls back to the server span's trace ID.
	requestID := getRequestID(ctx, r.Header)
	logger := tm.Exporters.Logger.With(
		slog.String("request_id", requestID),
		slog.String("type", "http-log"),
	)
	isDebug := logger.Enabled(ctx, slog.LevelDebug)

	if tm.Options.CustomAttributesFunc != nil {
		metricAttrs = append(metricAttrs, tm.Options.CustomAttributesFunc(r)...)
	}
	// Add HTTP semantic attributes to the server span
	// See: https://opentelemetry.io/docs/specs/semconv/http/http-spans/#http-server-semantic-conventions
	span.SetAttributes(metricAttrs...)
	span.SetAttributes(semconv.ClientAddress(r.RemoteAddr))

	if !tm.Options.ServerAddressMetrics {
		span.SetAttributes(serverAttrs...)
	}

	if !knownMethod {
		// Spans are per request, so the raw value is safe to keep here for debugging.
		span.SetAttributes(semconv.HTTPRequestMethodOriginal(r.Method))
	}

	if tm.Options.HighCardinalityMetrics {
		metricAttrs = append(metricAttrs, semconv.URLPath(r.URL.Path))
	}

	activeRequestsAttrSet := metric.WithAttributeSet(attribute.NewSet(metricAttrs...))

	tm.ActiveRequestsMetric.Add(ctx, 1, activeRequestsAttrSet)

	protocolAttr := semconv.NetworkProtocolVersion(fmt.Sprintf("%d.%d", r.ProtoMajor, r.ProtoMinor))

	metricAttrs = append(
		metricAttrs,
		protocolAttr,
	)

	redactedURL := otelutils.RedactURL(r.URL, tm.Options.SensitiveQueryParams...)

	span.SetAttributes(
		protocolAttr,
		semconv.URLFull(redactedURL),
		semconv.UserAgentOriginal(r.UserAgent()),
	)

	peer, peerPort, _ := otelutils.SplitHostPort(r.RemoteAddr, "")

	if peer != "" {
		span.SetAttributes(semconv.NetworkPeerAddress(peer))

		if peerPort > 0 {
			span.SetAttributes(semconv.NetworkPeerPort(peerPort))
		}
	}

	requestBodySize := r.ContentLength
	requestLogHeaders := otelutils.ExtractTelemetryHeaders(
		r.Header,
		tm.Options.SensitivePatterns,
		tm.Options.AllowedRequestHeaders...)

	otelutils.SetSpanHeaderMatrixAttributes(span, "http.request.header", requestLogHeaders)

	var (
		ww             WrapResponseWriter
		responseReader *cappedBuffer
		bodyStr        string
		// rr is the request passed to the next handler; it is set just before calling it.
		rr *http.Request
	)

	if tm.Options.ResponseWriterWrapperFunc != nil {
		ww = tm.Options.ResponseWriterWrapperFunc(w, r.ProtoMajor)
	} else {
		ww = NewWrapResponseWriter(w, r.ProtoMajor)
	}

	if isDebug {
		// The capped buffer bounds memory even if a custom wrapper tees every write.
		responseReader = newCappedBuffer(maxLogBodySize)
		ww.Tee(responseReader)
	}

	traceResponse := func(statusCode int, err any) {
		tm.ActiveRequestsMetric.Add(
			ctx,
			-1,
			activeRequestsAttrSet,
		)

		statusCodeAttr := semconv.HTTPResponseStatusCode(statusCode)
		span.SetAttributes(statusCodeAttr)

		latency := time.Since(start).Seconds()

		metricAttrs = append(metricAttrs, statusCodeAttr)

		// The route is known only after routing, which may happen in the next handler.
		if route := tm.Options.resolveRoute(r, rr); route != "" {
			routeAttr := semconv.HTTPRoute(route)
			metricAttrs = append(metricAttrs, routeAttr)
			span.SetAttributes(routeAttr)

			if ownSpan && !tm.Options.HighCardinalitySpans {
				span.SetName(spanMethodName(r.Method, knownMethod) + " " + route)
			}
		}

		metricAttrSet := metric.WithAttributeSet(attribute.NewSet(metricAttrs...))

		if requestBodySize > 0 {
			tm.RequestBodySizeMetric.Record(ctx, requestBodySize, metricAttrSet)
		}

		bytesWritten := ww.BytesWritten()
		responseLogHeaders := otelutils.ExtractTelemetryHeaders(
			ww.Header(),
			tm.Options.SensitivePatterns,
			tm.Options.AllowedResponseHeaders...)

		span.SetAttributes(semconv.HTTPResponseBodySizeKey.Int(bytesWritten))
		otelutils.SetSpanHeaderMatrixAttributes(span, "http.response.header", responseLogHeaders)

		if bytesWritten > 0 {
			tm.ResponseBodySizeMetric.Record(ctx, int64(bytesWritten), metricAttrSet)
		}

		tm.RequestDurationMetric.Record(ctx, latency, metricAttrSet)

		successLevel := slog.LevelInfo

		if slices.Contains(tm.Options.DebugPaths, urlPath) {
			successLevel = slog.LevelDebug
		}

		if !logger.Enabled(ctx, successLevel) && err == nil &&
			statusCode < http.StatusBadRequest {
			span.SetStatus(codes.Ok, "")

			return
		}

		// build request attributes
		requestLogAttrs := make([]slog.Attr, 0, 6)
		requestLogAttrs = append(
			requestLogAttrs,
			slog.String("url", redactedURL),
			slog.String("method", r.Method),
			slog.String("remote_address", r.RemoteAddr),
			otelutils.NewHeaderMatrixLogGroupAttrs("headers", requestLogHeaders),
		)

		if requestBodySize > 0 {
			requestLogAttrs = append(requestLogAttrs, slog.Int64("size", requestBodySize))
		}

		if bodyStr != "" {
			requestLogAttrs = append(requestLogAttrs, slog.String("body", bodyStr))
		}

		// build response attributes
		responseLogAttrs := make([]slog.Attr, 0, 4)
		responseLogAttrs = append(responseLogAttrs, slog.Int("status", statusCode))
		responseLogAttrs = append(
			responseLogAttrs,
			slog.Int("size", bytesWritten),
			otelutils.NewHeaderMatrixLogGroupAttrs("headers", responseLogHeaders),
		)

		// Omit bodies larger than maxLogBodySize instead of logging a partial body.
		if responseReader != nil && !responseReader.Truncated() && bytesWritten <= maxLogBodySize {
			responseBody := responseReader.String()
			responseLogAttrs = append(responseLogAttrs, slog.String("body", responseBody))
			span.SetAttributes(attribute.String("http.response.body", responseBody))
		}

		var logAttrs []slog.Attr

		if err != nil {
			logAttrs = make([]slog.Attr, 0, 5)
			stack := string(debug.Stack())
			logAttrs = append(
				logAttrs,
				slog.Any("error", fmt.Sprint(err)),
				slog.String("stacktrace", stack),
			)

			span.SetAttributes(semconv.ExceptionStacktrace(stack))
		} else {
			logAttrs = make([]slog.Attr, 0, 3)
		}

		logAttrs = append(
			logAttrs,
			slog.Float64("latency", latency),
			slog.GroupAttrs("request", requestLogAttrs...),
			slog.GroupAttrs("response", responseLogAttrs...),
		)

		if statusCode >= http.StatusBadRequest {
			message := http.StatusText(statusCode)

			// This is an access log, so request data is logged by design. slog handlers encode
			// attribute values, so they cannot inject log records.
			logger.LogAttrs(ctx, slog.LevelError, message, logAttrs...) //nolint:gosec
			span.SetStatus(codes.Error, message)

			return
		}

		logger.LogAttrs(ctx, successLevel, http.StatusText(statusCode), logAttrs...) //nolint:gosec
		span.SetStatus(codes.Ok, "")
	}

	if isDebug && r.Body != nil && r.Body != http.NoBody &&
		otelutils.IsContentTypeDebuggable(r.Header.Get(contentTypeHeader)) {
		body, captured, err := debugRequestBody(ww, r, logger)
		if err != nil {
			statusCode := http.StatusUnprocessableEntity
			traceResponse(statusCode, err)
			span.RecordError(err)

			return
		}

		if captured {
			bodyStr = body
			span.SetAttributes(attribute.String("http.request.body", bodyStr))
			requestBodySize = int64(len(bodyStr))
		}
	}

	if requestBodySize > 0 {
		span.SetAttributes(semconv.HTTPRequestBodySize(int(requestBodySize)))
	}

	defer func() {
		if err := recover(); err != nil {
			if err == http.ErrAbortHandler { //nolint:errorlint,err113
				// The handler intentionally aborted the response. Release the active
				// request counter and re-panic so net/http can abort the connection.
				tm.ActiveRequestsMetric.Add(ctx, -1, activeRequestsAttrSet)
				span.SetStatus(codes.Error, "handler aborted")

				panic(err)
			}

			// Capture before traceResponse so we know whether the handler already
			// started the response.
			headerWritten := ww.Status() != 0
			statusCode := http.StatusInternalServerError
			traceResponse(statusCode, err)

			// Writing a second status line and appending JSON to a partially sent
			// response would corrupt it, so only write the error body if nothing was sent.
			if !headerWritten {
				writePanicResponse(
					w, r, statusCode, requestID, err, tm.Options.ExposePanicDetails, logger,
				)
			}

			// Record the panic as an exception event (exception.type / exception.message).
			// The stack trace is already set on the span by traceResponse.
			panicErr, ok := err.(error)
			if !ok {
				panicErr = fmt.Errorf("%v", err) //nolint:err113
			}

			span.RecordError(panicErr)
			span.SetAttributes(attribute.String("exception.error", fmt.Sprint(err)))
		}
	}()

	rr = r.WithContext(otelutils.NewContextWithLogger(ctx, tm.Exporters.Logger.With(
		slog.String("request_id", requestID),
	)))

	tm.Next.ServeHTTP(ww, rr)

	statusCode := ww.Status()
	if statusCode == 0 {
		// The handler wrote nothing; net/http sends an implicit 200 OK.
		statusCode = http.StatusOK
	}

	traceResponse(statusCode, nil)
}

type tracingMiddlewareOptions struct {
	DebugPaths                []string
	AllowedRequestHeaders     []string
	AllowedResponseHeaders    []string
	SensitivePatterns         []string
	SensitiveQueryParams      []string
	ResponseWriterWrapperFunc NewWrapResponseWriterFunc
	CustomAttributesFunc      CustomAttributesFunc
	RouteFunc                 RouteFunc
	HighCardinalitySpans      bool
	HighCardinalityMetrics    bool
	ExposePanicDetails        bool
	ServerAddressMetrics      bool
}

// RouteFunc returns the matched route template of a request, such as "/users/{id}", for the
// http.route attribute, or an empty string if it is unknown. It is called after the next
// handler returns, so routers that record the match on the request or its context can be read.
type RouteFunc func(r *http.Request) string

// ServeMuxRoute is the default RouteFunc. It reads the pattern matched by http.ServeMux
// (Go 1.22+) and strips the method and host, so "GET example.com/users/{id}" becomes
// "/users/{id}". The "{$}" exact-match marker is removed.
func ServeMuxRoute(r *http.Request) string {
	start := strings.IndexByte(r.Pattern, '/')
	if start < 0 {
		return ""
	}

	return strings.TrimSuffix(r.Pattern[start:], "{$}")
}

// resolveRoute returns the route of the request. next is the request passed to the next handler,
// which carries the pattern when the router runs after this middleware; it may be nil if the
// middleware returned before calling the next handler.
func (opts *tracingMiddlewareOptions) resolveRoute(original, next *http.Request) string {
	if opts.RouteFunc == nil {
		return ""
	}

	if next != nil {
		if route := opts.RouteFunc(next); route != "" {
			return route
		}
	}

	return opts.RouteFunc(original)
}

// spanMethodName returns the method for span names: unknown methods are named "HTTP",
// as the semantic conventions require, so that clients cannot create arbitrary span names.
func spanMethodName(method string, knownMethod bool) string {
	if !knownMethod {
		return "HTTP"
	}

	return method
}

// WithRouteFunc sets the function that resolves the http.route attribute, which is added to spans
// and metrics and used in the span name ("{method} {route}") unless high cardinality spans are on.
// The default is ServeMuxRoute. For other routers, return their route template, e.g. with chi:
// chi.RouteContext(r.Context()).RoutePattern(). Pass nil to disable.
func WithRouteFunc(fn RouteFunc) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.RouteFunc = fn
	}
}

// WithServerAddressMetrics sets whether server.address and server.port are added to metrics.
// They are always set on spans. It is disabled by default, as in the semantic conventions,
// because the values come from the client-controlled Host header and can create unbounded
// metric series. Enable it only behind a proxy that restricts the Host header.
func WithServerAddressMetrics(enabled bool) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.ServerAddressMetrics = enabled
	}
}

// writePanicResponse writes an RFC 9457 problem details response for a recovered panic.
// The panic value is only included when exposeDetails is true, because it can contain
// internal details such as queries, file paths or credentials. The request ID is always
// included so clients can quote it and operators can find the matching log and trace.
func writePanicResponse(
	w http.ResponseWriter,
	r *http.Request,
	statusCode int,
	requestID string,
	recovered any,
	exposeDetails bool,
	logger *slog.Logger,
) {
	extensions := map[string]any{
		"request_id": requestID,
	}

	if exposeDetails {
		extensions["cause"] = fmt.Sprint(recovered)
	}

	writeResponseJSON(w, statusCode, contentTypeProblemJSON, map[string]any{
		"type":       "about:blank",
		"status":     statusCode,
		"title":      http.StatusText(statusCode),
		"instance":   r.URL.Path,
		"extensions": extensions,
	}, logger)
}

// WithExposePanicDetails sets whether the recovered panic value is returned to the client in the
// "extensions.cause" field of the 500 response. It is disabled by default because panic values
// can leak internal details; enable it only for development. The panic value and stack trace
// are always recorded in logs and spans.
func WithExposePanicDetails(enabled bool) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.ExposePanicDetails = enabled
	}
}

// CustomAttributesFunc abstracts a hook function to add custom attributes.
type CustomAttributesFunc func(r *http.Request) []attribute.KeyValue

// TracingMiddlewareOption abstracts a function to apply options to the tracing middleware.
type TracingMiddlewareOption func(*tracingMiddlewareOptions)

// WithHighCardinalitySpans set the option to enable high cardinality spans.
// The request path is removed from the span name.
func WithHighCardinalitySpans(enabled bool) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.HighCardinalitySpans = enabled
	}
}

// WithHighCardinalityMetrics set the option to enable high cardinality request path labels.
func WithHighCardinalityMetrics(enabled bool) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.HighCardinalityMetrics = enabled
	}
}

// WithCustomAttributesFunc set the option to add custom OpenTelemetry attributes.
func WithCustomAttributesFunc(fn CustomAttributesFunc) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.CustomAttributesFunc = fn
	}
}

// WithSensitivePatterns set the option to add sensitive patterns to be masked.
func WithSensitivePatterns(patterns []string) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.SensitivePatterns = otelutils.NormalizeStrings(patterns)
	}
}

// WithSensitiveQueryParams sets the query parameter names whose values are redacted from the
// request URL in logs and spans. Names are matched case-insensitively and exactly.
// The list replaces otelutils.DefaultSensitiveQueryParams, which apply when this option is not set.
// Pass an empty slice to disable query parameter redaction.
func WithSensitiveQueryParams(names []string) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		// Drop blank names so an entry like "" cannot match a parameter with an empty key.
		tmo.SensitiveQueryParams = slices.DeleteFunc(
			otelutils.NormalizeStrings(names),
			func(name string) bool { return name == "" },
		)
	}
}

// WithDebugPaths return an option to add request paths to be printed logs in the debug level.
// By default, metrics and health check endpoints are added to avoid noisy logs.
func WithDebugPaths(paths []string) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		// Request paths are lower-cased before matching, so normalize here too.
		tmo.DebugPaths = append(tmo.DebugPaths, otelutils.NormalizeStrings(paths)...)
	}
}

// WithAllowedRequestHeaders return an option to set allowed request headers.
// If empty, all headers are allowed.
func WithAllowedRequestHeaders(names []string) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.AllowedRequestHeaders = otelutils.NormalizeStrings(names)
	}
}

// WithAllowedResponseHeaders return an option to set allowed response headers.
// If empty, all headers are allowed.
func WithAllowedResponseHeaders(names []string) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.AllowedResponseHeaders = otelutils.NormalizeStrings(names)
	}
}

// ResponseWriterWrapperFunc return an option to set the response writer wrapper function.
func ResponseWriterWrapperFunc(wrapper NewWrapResponseWriterFunc) TracingMiddlewareOption {
	return func(tmo *tracingMiddlewareOptions) {
		tmo.ResponseWriterWrapperFunc = wrapper
	}
}

// getRequestSpanName builds the span name. Following the semantic conventions, unknown methods
// are named "HTTP" so that clients cannot create arbitrary span names.
func (opts *tracingMiddlewareOptions) getRequestSpanName(
	req *http.Request,
	knownMethod bool,
) string {
	method := spanMethodName(req.Method, knownMethod)

	if !opts.HighCardinalitySpans {
		return method
	}

	if req.URL.Path == "" {
		return method + " /"
	}

	if req.URL.Path[0] == '/' {
		return method + " " + req.URL.Path
	}

	return method + " /" + req.URL.Path
}
