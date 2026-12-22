package main

import (
	"net"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"paperless-gpt/internal/tracing"
)

// requestHost returns the host of an incoming request without its port, as the
// server.address attribute expects.
func requestHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	if trimmed, _, err := net.SplitHostPort(host); err == nil {
		return trimmed
	}
	return host
}

// tracingMiddleware records one server span per HTTP request. An incoming W3C
// trace context is continued, so a request that crosses Traefik (or paperless-gpt's
// own LiteLLM gateway) and lands in the paperless-gpt UI or API stays a single
// trace. Without an OTLP endpoint every helper is a no-op.
//
// Span attributes are limited to the HTTP method, path, host, route and
// status: query strings, request headers and bodies may carry document content
// or credentials and are deliberately not recorded.
func tracingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := tracing.Extract(c.Request.Context(), c.Request.Header)

		attrs := []attribute.KeyValue{
			semconv.HTTPRequestMethodKey.String(c.Request.Method),
			semconv.URLPath(c.Request.URL.Path),
		}
		if host := requestHost(c.Request); host != "" {
			attrs = append(attrs, semconv.ServerAddress(host))
		}

		// The span name is the method, matching the ingress spans paperless-gpt
		// is a child of and keeping trace aggregation low-cardinality.
		ctx, span := tracing.StartServer(ctx, c.Request.Method, attrs...)
		defer span.End()
		c.Request = c.Request.WithContext(ctx)

		c.Next()

		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		status := c.Writer.Status()
		span.SetAttributes(
			semconv.HTTPRoute(route),
			semconv.HTTPResponseStatusCode(status),
		)
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(status))
		}
	}
}
