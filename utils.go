package gotel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	contentTypeJSON        = "application/json"
	contentTypeProblemJSON = "application/problem+json"
	contentTypeHeader      = "Content-Type"
)

// knownHTTPMethods maps the HTTP methods defined by the OpenTelemetry semantic conventions to
// their attributes. Matching is case-sensitive, as the conventions require.
var knownHTTPMethods = map[string]attribute.KeyValue{
	http.MethodConnect: semconv.HTTPRequestMethodConnect,
	http.MethodDelete:  semconv.HTTPRequestMethodDelete,
	http.MethodGet:     semconv.HTTPRequestMethodGet,
	http.MethodHead:    semconv.HTTPRequestMethodHead,
	http.MethodOptions: semconv.HTTPRequestMethodOptions,
	http.MethodPatch:   semconv.HTTPRequestMethodPatch,
	http.MethodPost:    semconv.HTTPRequestMethodPost,
	http.MethodPut:     semconv.HTTPRequestMethodPut,
	"QUERY":            semconv.HTTPRequestMethodQuery,
	http.MethodTrace:   semconv.HTTPRequestMethodTrace,
}

// normalizeHTTPMethod returns the http.request.method attribute for method. Unknown methods map
// to "_OTHER" so that clients cannot create unbounded metric series or span names; known is false
// in that case and callers should record the raw value as http.request.method_original.
func normalizeHTTPMethod(method string) (attribute.KeyValue, bool) {
	if attr, ok := knownHTTPMethods[method]; ok {
		return attr, true
	}

	return semconv.HTTPRequestMethodOther, false
}

// returns the first pointer or default one if GetDefaultPtr is nil.
func getDefaultPtr[T any](value *T, defaultValue *T) *T {
	if value == nil {
		return defaultValue
	}

	return value
}

// getRequestID returns the X-Request-ID header if present, otherwise the trace ID
// of the span in ctx, otherwise a random UUID.
func getRequestID(ctx context.Context, header http.Header) string {
	requestID := header.Get("X-Request-ID")
	if requestID != "" {
		return requestID
	}

	spanContext := trace.SpanContextFromContext(ctx)
	if spanContext.HasTraceID() {
		return spanContext.TraceID().String()
	}

	return uuid.New().String()
}

// readCloser combines a Reader with the Closer of the original request body.
type readCloser struct {
	io.Reader
	io.Closer
}

// debugRequestBody captures the request body for debug logging and restores it for the next handler.
// At most maxLogBodySize+1 bytes are buffered in memory.
// It returns the body, whether it was captured (false if it is too large; the next handler still
// receives the complete, unmodified stream), and the read error, if any.
func debugRequestBody(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
) (string, bool, error) {
	if r.ContentLength > maxLogBodySize {
		return "", false, nil
	}

	original := r.Body

	bodyBytes, err := io.ReadAll(io.LimitReader(original, maxLogBodySize+1))
	if err != nil {
		writeResponseJSON(w, http.StatusUnprocessableEntity, contentTypeJSON, map[string]any{
			"title":  "Failed to read request body",
			"detail": err.Error(),
		}, logger)

		return "", false, err
	}

	if len(bodyBytes) > maxLogBodySize {
		// Too large to log: replay the bytes already read, then continue streaming the rest.
		r.Body = readCloser{
			Reader: io.MultiReader(bytes.NewReader(bodyBytes), original),
			Closer: original,
		}

		return "", false, nil
	}

	r.Body = readCloser{Reader: bytes.NewReader(bodyBytes), Closer: original}

	return string(bodyBytes), true, nil
}

func writeResponseJSON(
	w http.ResponseWriter,
	statusCode int,
	contentType string,
	body any,
	logger *slog.Logger,
) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	w.Header().Set(contentTypeHeader, contentType)
	w.WriteHeader(statusCode)

	err := enc.Encode(body)
	if err != nil {
		logger.Error("failed to write response: " + err.Error())
	}
}
