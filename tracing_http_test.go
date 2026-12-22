package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// newHTTPTracingProvider installs an in-memory tracer provider and restores
// the previous global tracing state when the test ends.
func newHTTPTracingProvider(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)

	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})
	return exporter
}

func tracingAttrValue(attrs []attribute.KeyValue, key string) any {
	for _, attr := range attrs {
		if string(attr.Key) == key {
			switch attr.Value.Type() {
			case attribute.INT64:
				return int(attr.Value.AsInt64())
			case attribute.STRING:
				return attr.Value.AsString()
			}
			return attr.Value.AsInterface()
		}
	}
	return nil
}

func TestTracingMiddlewareContinuesIncomingTrace(t *testing.T) {
	exporter := newHTTPTracingProvider(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tracingMiddleware())

	spanVisibleInHandler := false
	router.GET("/api/documents/:id", func(c *gin.Context) {
		spanVisibleInHandler = trace.SpanContextFromContext(c.Request.Context()).IsValid()
		c.Status(http.StatusOK)
	})

	incoming := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	req := httptest.NewRequest(http.MethodGet, "/api/documents/42?token=secret", nil)
	req.Header.Set("traceparent", incoming)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, spanVisibleInHandler, "handlers must see the active span")

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	span := spans[0]

	assert.Equal(t, http.MethodGet, span.Name, "span names stay low-cardinality like the ingress spans")
	assert.Equal(t, trace.SpanKindServer, span.SpanKind)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", span.SpanContext.TraceID().String(), "the upstream trace is continued")
	assert.Equal(t, "00f067aa0ba902b7", span.Parent.SpanID().String())
	assert.Equal(t, http.StatusOK, tracingAttrValue(span.Attributes, "http.response.status_code"))
	assert.Equal(t, "/api/documents/:id", tracingAttrValue(span.Attributes, "http.route"))
	assert.Equal(t, "/api/documents/42", tracingAttrValue(span.Attributes, "url.path"))
	assert.NotEqual(t, codes.Error, span.Status.Code)
}

func TestTracingMiddlewareStartsRootTraceWithoutHeader(t *testing.T) {
	exporter := newHTTPTracingProvider(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tracingMiddleware())
	router.GET("/api/version", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "http://paperless-gpt.local/api/version", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	assert.True(t, spans[0].SpanContext.IsValid())
	assert.False(t, spans[0].Parent.IsValid(), "without an inbound trace the span is a root")
	assert.Equal(t, "paperless-gpt.local", tracingAttrValue(spans[0].Attributes, "server.address"))
}

func TestTracingMiddlewareMarksServerErrors(t *testing.T) {
	exporter := newHTTPTracingProvider(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tracingMiddleware())
	router.GET("/api/fail", func(c *gin.Context) { c.Status(http.StatusInternalServerError) })

	req := httptest.NewRequest(http.MethodGet, "/api/fail", nil)
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, codes.Error, spans[0].Status.Code)
}

func TestCorrelationMiddlewareUsesActiveSpanTraceparent(t *testing.T) {
	exporter := newHTTPTracingProvider(t)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(tracingMiddleware())
	router.Use(requestCorrelationMiddleware())

	var observed string
	router.GET("/api/settings", func(c *gin.Context) {
		observed = traceparentFromContext(c.Request.Context())
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusNoContent, recorder.Code)
	spans := exporter.GetSpans()
	require.Len(t, spans, 1)

	want := fmt.Sprintf("00-%s-%s-01", spans[0].SpanContext.TraceID(), spans[0].SpanContext.SpanID())
	assert.Equal(t, want, observed, "logs and outbound calls must use the recorded span, not just the inbound header")
	assert.NotEmpty(t, recorder.Header().Get(requestIDHeader), "the correlation ID is still returned to the caller")
}
