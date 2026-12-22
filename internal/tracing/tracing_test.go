package tracing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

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

func TestEnabled(t *testing.T) {
	tests := []struct {
		name           string
		endpoint       string
		tracesEndpoint string
		disabled       string
		want           bool
	}{
		{name: "unset", want: false},
		{name: "blank endpoint", endpoint: "   ", want: false},
		{name: "generic endpoint", endpoint: "http://collector:4318", want: true},
		{name: "traces endpoint only", tracesEndpoint: "http://collector:4318/v1/traces", want: true},
		{name: "disabled", endpoint: "http://collector:4318", disabled: "true", want: false},
		{name: "disabled with spaces", endpoint: "http://collector:4318", disabled: " TRUE ", want: false},
		{name: "invalid disabled value keeps tracing on", endpoint: "http://collector:4318", disabled: "nonsense", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", tc.tracesEndpoint)
			t.Setenv("OTEL_SDK_DISABLED", tc.disabled)

			assert.Equal(t, tc.want, Enabled())
		})
	}
}

func TestInitWithoutEndpointIsNoop(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	shutdown, err := Init(context.Background(), "test")
	require.NoError(t, err)
	require.NotNil(t, shutdown)
	require.NoError(t, shutdown(context.Background()))
}

func TestSamplerFromNameAndArg(t *testing.T) {
	tests := []struct {
		name string
		arg  string
		want sdktrace.SamplingDecision
	}{
		{name: "", want: sdktrace.RecordAndSample},
		{name: "parentbased_always_on", want: sdktrace.RecordAndSample},
		{name: "always_on", want: sdktrace.RecordAndSample},
		{name: "always_off", want: sdktrace.Drop},
		{name: "parentbased_always_off", want: sdktrace.Drop},
		{name: "parentbased_traceidratio", arg: "0", want: sdktrace.Drop},
		{name: "parentbased_traceidratio", arg: "1", want: sdktrace.RecordAndSample},
		{name: "traceidratio", arg: "0.0", want: sdktrace.Drop},
		{name: "ParentBased_Always_On", want: sdktrace.RecordAndSample},
		{name: "unknown_falls_back", want: sdktrace.RecordAndSample},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/"+tc.arg, func(t *testing.T) {
			sampler := samplerFrom(tc.name, tc.arg)
			decision := sampler.ShouldSample(sdktrace.SamplingParameters{
				ParentContext: context.Background(),
				TraceID:       trace.TraceID{0x01},
				Name:          "test",
			})
			assert.Equal(t, tc.want, decision.Decision)
		})
	}

	// An out-of-range or non-numeric argument must not crash and must leave
	// the sampler usable (ratio defaults to 1.0).
	for _, arg := range []string{"2", "-1", "not-a-number"} {
		sampler := samplerFrom("parentbased_traceidratio", arg)
		decision := sampler.ShouldSample(sdktrace.SamplingParameters{
			ParentContext: context.Background(),
			TraceID:       trace.TraceID{0x02},
		})
		assert.Equal(t, sdktrace.RecordAndSample, decision.Decision, "arg=%q", arg)
	}
}

// newTestProvider installs a provider that records every span in memory and
// restores the previous global tracing state when the test ends.
func newTestProvider(t *testing.T) *tracetest.InMemoryExporter {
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportRecordsClientSpanAndInjectsTraceparent(t *testing.T) {
	exporter := newTestProvider(t)

	var receivedTraceparent string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		receivedTraceparent = r.Header.Get("traceparent")
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	client := &http.Client{Transport: NewTransport(base)}
	req, err := http.NewRequest(http.MethodGet, "http://paperless.local/api/documents/?token=secret", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	span := spans[0]

	assert.Equal(t, http.MethodGet, span.Name)
	assert.Equal(t, trace.SpanKindClient, span.SpanKind)
	assert.Equal(t, codes.Error, span.Status.Code, "5xx responses are error spans")
	assert.Equal(t, http.StatusServiceUnavailable, attributeValue(span.Attributes, "http.response.status_code"))

	// Only the path is recorded; the query string can carry document content
	// or tokens and must never end up in a span.
	assert.Equal(t, "/api/documents/", attributeValue(span.Attributes, "url.path"))
	assert.Equal(t, "paperless.local", attributeValue(span.Attributes, "server.address"))
	for _, attr := range span.Attributes {
		assert.NotContains(t, string(attr.Key), "query", "query strings must not be recorded")
	}

	assert.NotEmpty(t, receivedTraceparent, "the outbound request must carry a W3C traceparent")
	assert.True(t, strings.HasSuffix(receivedTraceparent, "-01"), "a sampled span is propagated as sampled")
}

func TestTransportRecordsError(t *testing.T) {
	exporter := newTestProvider(t)

	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	client := &http.Client{Transport: NewTransport(base)}
	req, err := http.NewRequest(http.MethodPost, "http://docling:5001/v1/convert/file", nil)
	require.NoError(t, err)
	_, err = client.Do(req)
	require.Error(t, err)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, codes.Error, spans[0].Status.Code)
	require.NotEmpty(t, spans[0].Events, "the transport error is recorded as a span event")
}

func TestTransportWithoutProviderOnlyForwardsExistingTrace(t *testing.T) {
	// No SDK provider: the transport must still work and must not invent a
	// traceparent header.
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(trace.NewNoopTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	client := &http.Client{Transport: NewTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Empty(t, r.Header.Get("traceparent"))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}))}

	resp, err := client.Get("http://paperless.local/api/version")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}

func TestExtractContinuesRemoteTrace(t *testing.T) {
	_ = newTestProvider(t)

	incoming := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	header := http.Header{}
	header.Set("traceparent", incoming)

	ctx := Extract(context.Background(), header)
	spanContext := trace.SpanContextFromContext(ctx)
	require.True(t, spanContext.IsValid())
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", spanContext.TraceID().String())
	assert.Equal(t, "00f067aa0ba902b7", spanContext.SpanID().String())

	// A span started from the extracted context is a child in the same trace.
	_, child := Start(ctx, "child")
	defer child.End()
	assert.Equal(t, spanContext.TraceID(), child.SpanContext().TraceID())
	assert.NotEqual(t, spanContext.SpanID(), child.SpanContext().SpanID())
}

func TestTraceparentFromContext(t *testing.T) {
	_ = newTestProvider(t)

	assert.Empty(t, TraceparentFromContext(context.Background()))

	ctx, span := Start(context.Background(), "operation")
	defer span.End()

	traceparent := TraceparentFromContext(ctx)
	require.Len(t, traceparent, 55)
	assert.True(t, strings.HasPrefix(traceparent, "00-"))
	assert.True(t, strings.HasSuffix(traceparent, "-01"))
	assert.Equal(t, span.SpanContext().TraceID().String(), traceparent[3:35])
	assert.Equal(t, span.SpanContext().SpanID().String(), traceparent[36:52])
}

func attributeValue(attrs []attribute.KeyValue, key string) any {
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
