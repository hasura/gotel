// Package otelutils contain reusable utilities for OpenTelemetry attributes.
package otelutils

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// MaskString is the constant string for masking sensitive data.
const MaskString = "[REDACTED]"

// UserVisibilityAttribute is the attribute to display on the Trace view.
var UserVisibilityAttribute = attribute.String("internal.visibility", "user")

var excludedSpanHeaderAttributes = map[string]bool{
	"baggage":           true,
	"traceparent":       true,
	"traceresponse":     true,
	"tracestate":        true,
	"x-b3-sampled":      true,
	"x-b3-spanid":       true,
	"x-b3-traceid":      true,
	"x-b3-parentspanid": true,
	"x-b3-flags":        true,
	"b3":                true,
}

var sensitiveKeywords = []string{
	"auth",
	"cookie",
	"password",
	"key",
	"secret",
	"token",
}

// DefaultSensitiveQueryParams are the query parameter names (lower-case) whose values are
// redacted from request URLs by default. They cover common credential, token and
// pre-signed URL parameters.
var DefaultSensitiveQueryParams = []string{
	"access_token",
	"refresh_token",
	"id_token",
	"token",
	"jwt",
	"code",
	"api_key",
	"api-key",
	"apikey",
	"key",
	"secret",
	"client_secret",
	"password",
	"passwd",
	"pwd",
	"auth",
	"authorization",
	"session",
	"sessionid",
	"session_id",
	"signature",
	"sig",
	"x-amz-credential",
	"x-amz-security-token",
	"x-amz-signature",
	"x-goog-credential",
	"x-goog-signature",
}

var errInvalidHostPort = errors.New("invalid host port")

// NewStringSet normalizes the input strings with NormalizeStrings and returns them as a set.
// Empty strings are dropped.
func NewStringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))

	for _, value := range NormalizeStrings(values) {
		if value != "" {
			result[value] = struct{}{}
		}
	}

	return result
}

// RedactURL returns the URL as a string with the values of sensitive query parameters
// replaced by MaskString. Parameter names are compared case-insensitively against
// sensitiveParams, whose keys must be lower-case (see NewStringSet).
// The order and encoding of the other parameters are preserved, and any password in the
// user info is masked as in url.URL.Redacted.
func RedactURL(u *url.URL, sensitiveParams map[string]struct{}) string {
	if u == nil {
		return ""
	}

	if u.RawQuery == "" || len(sensitiveParams) == 0 {
		return u.Redacted()
	}

	rawQuery, changed := redactRawQuery(u.RawQuery, sensitiveParams)
	if !changed {
		return u.Redacted()
	}

	clone := *u
	clone.RawQuery = rawQuery

	return clone.Redacted()
}

func redactRawQuery(rawQuery string, sensitiveParams map[string]struct{}) (string, bool) {
	var (
		builder strings.Builder
		changed bool
	)

	builder.Grow(len(rawQuery))

	for i, segment := range strings.Split(rawQuery, "&") {
		if i > 0 {
			builder.WriteByte('&')
		}

		rawKey, _, hasValue := strings.Cut(segment, "=")

		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			key = rawKey
		}

		if _, ok := sensitiveParams[strings.ToLower(key)]; ok && hasValue {
			builder.WriteString(rawKey)
			builder.WriteByte('=')
			builder.WriteString(MaskString)

			changed = true

			continue
		}

		builder.WriteString(segment)
	}

	return builder.String(), changed
}

// SetSpanHeaderAttributes sets header attributes to the otel span.
func SetSpanHeaderAttributes(
	span trace.Span,
	prefix string,
	headers map[string][]string,
	allowedHeaders ...string,
) {
	allowedHeadersLength := len(allowedHeaders)
	maxLength := len(headers)

	if allowedHeadersLength > 0 && allowedHeadersLength < maxLength {
		maxLength = allowedHeadersLength
	}

	attrs := make([]attribute.KeyValue, 0, maxLength)

	for key, values := range headers {
		if (allowedHeadersLength == 0 && !excludedSpanHeaderAttributes[key]) ||
			(allowedHeadersLength > 0 && slices.Contains(allowedHeaders, key)) {
			attrs = append(attrs, attribute.StringSlice(prefix+"."+key, values))
		}
	}

	span.SetAttributes(attrs...)
}

// SetSpanHeaderMatrixAttributes sets header attributes from a matrix to the otel span.
func SetSpanHeaderMatrixAttributes(
	span trace.Span,
	prefix string,
	headers [][]string,
	allowedHeaders ...string,
) {
	allowedHeadersLength := len(allowedHeaders)
	maxLength := len(headers)

	if allowedHeadersLength > 0 && allowedHeadersLength < maxLength {
		maxLength = allowedHeadersLength
	}

	attrs := make([]attribute.KeyValue, 0, maxLength)

	for _, values := range headers {
		if (allowedHeadersLength == 0 && !excludedSpanHeaderAttributes[values[0]]) ||
			(allowedHeadersLength > 0 && slices.Contains(allowedHeaders, values[0])) {
			attrs = append(attrs, attribute.StringSlice(prefix+"."+values[0], values[1:]))
		}
	}

	span.SetAttributes(attrs...)
}

// ExtractTelemetryHeaders creates matrix with sensitive values masked.
func ExtractTelemetryHeaders(
	httpHeaders http.Header,
	sensitivePatterns []string,
	allowedHeaders ...string,
) [][]string {
	if len(httpHeaders) == 0 {
		return nil
	}

	if len(allowedHeaders) > 0 {
		result := make([][]string, 0, len(allowedHeaders))

		for _, key := range allowedHeaders {
			value := httpHeaders.Get(key)
			if value == "" {
				continue
			}

			lowerKey := strings.ToLower(key)
			isSensitive := IsSensitiveHeader(lowerKey, sensitivePatterns...)

			if isSensitive {
				result = append(result, []string{lowerKey, MaskString})
			} else {
				result = append(result, []string{lowerKey, value})
			}
		}

		return result
	}

	result := make([][]string, 0, len(httpHeaders))

	for key, headers := range httpHeaders {
		if len(headers) == 0 {
			continue
		}

		lowerKey := strings.ToLower(key)
		isSensitive := IsSensitiveHeader(lowerKey, sensitivePatterns...)

		if isSensitive {
			result = append(result, []string{lowerKey, MaskString})
		} else {
			row := make([]string, len(headers)+1)

			row[0] = lowerKey
			copy(row[1:], headers)

			result = append(result, row)
		}
	}

	return result
}

// IsSensitiveHeader checks if the header name is sensitive.
func IsSensitiveHeader(name string, patterns ...string) bool {
	if len(patterns) == 0 {
		if len(name) < 3 {
			return false
		}

		patterns = sensitiveKeywords
	}

	for _, word := range patterns {
		if word == "" {
			continue
		}

		if strings.Contains(name, word) {
			return true
		}
	}

	return false
}

// SplitHostPort splits a network address hostport of the form "host",
// "host%zone", "[host]", "[host%zone]", "host:port", "host%zone:port",
// "[host]:port", "[host%zone]:port", or ":port" into host or host%zone and
// port.
//
// An empty host is returned if it is not provided or unparsable. A negative
// port is returned if it is not provided or unparsable.
func SplitHostPort(hostport string, urlScheme string) (string, int, error) {
	port := -1

	switch urlScheme {
	case "http":
		port = 80
	case "https":
		port = 443
	}

	// Check if the host is IPv6, and set the default HTTP(S) port if the input string does not have the port.
	if strings.HasPrefix(hostport, "[") {
		addrEnd := strings.LastIndex(hostport, "]")
		if addrEnd < 0 {
			// Invalid hostport.
			return "", port, errInvalidHostPort
		}

		if !strings.Contains(hostport[addrEnd:], ":") {
			host := hostport[1:addrEnd]

			return host, port, nil
		}
	} else if !strings.Contains(hostport, ":") {
		return hostport, port, nil
	}

	host, pStr, err := net.SplitHostPort(hostport)
	if err != nil {
		return host, port, err
	}

	p, err := strconv.Atoi(pStr)
	if err != nil {
		return "", port, err
	}

	return host, p, err
}

// IsContentTypeDebuggable checks if the content type can be debugged.
func IsContentTypeDebuggable(contentType string) bool {
	return strings.HasPrefix(contentType, "application/json") ||
		strings.HasPrefix(contentType, "text/") ||
		strings.HasPrefix(contentType, "application/xml") ||
		strings.HasPrefix(contentType, "multipart/form-data")
}

// NormalizeStrings normalize input strings to the standard format for telemetry evaluation.
func NormalizeStrings(values []string) []string {
	results := make([]string, len(values))

	for i, item := range values {
		results[i] = strings.ToLower(strings.TrimSpace(item))
	}

	return results
}
