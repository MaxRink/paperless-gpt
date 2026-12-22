// Package tracing wires OpenTelemetry tracing for paperless-gpt.
//
// Tracing is opt-in. Nothing is exported unless an OTLP/HTTP endpoint is
// configured with the standard OpenTelemetry environment variables:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
//	OTEL_SERVICE_NAME=paperless-gpt
//	OTEL_TRACES_SAMPLER=parentbased_traceidratio
//	OTEL_TRACES_SAMPLER_ARG=0.1
//
// OTEL_SDK_DISABLED=true turns tracing off even when an endpoint is set. When
// tracing is off every helper here is a no-op, so callers never branch on
// whether a collector is configured and a missing or unreachable collector
// can never make paperless-gpt unavailable: the exporter retries in the
// background and drops spans.
//
// Only OTLP over HTTP/protobuf is supported. OTEL_EXPORTER_OTLP_PROTOCOL and
// OTEL_EXPORTER_OTLP_TRACES_PROTOCOL are ignored; set an http(s) endpoint.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	// defaultServiceName is used when OTEL_SERVICE_NAME and a service.name
	// entry in OTEL_RESOURCE_ATTRIBUTES are both unset.
	defaultServiceName = "paperless-gpt"

	// tracerName is the instrumentation scope reported on every span.
	tracerName = "paperless-gpt/internal/tracing"
)

var log = logrus.WithField("component", "tracing")

// Enabled reports whether tracing is configured and not explicitly disabled.
func Enabled() bool {
	if sdkDisabled() {
		return false
	}
	return endpoint() != ""
}

// sdkDisabled implements the OTEL_SDK_DISABLED switch. Unparseable values are
// treated as "not disabled" so a typo does not silently hide telemetry.
func sdkDisabled() bool {
	raw := strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED"))
	if raw == "" {
		return false
	}
	disabled, err := strconv.ParseBool(raw)
	return err == nil && disabled
}

// endpoint returns the configured OTLP endpoint. The traces-specific variable
// takes precedence over the generic one, as the specification requires.
func endpoint() string {
	if traces := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")); traces != "" {
		return traces
	}
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
}

// Init configures the global tracer provider when tracing is enabled and
// returns a shutdown function that flushes buffered spans. Callers are
// expected to log a returned error and keep running: tracing is diagnostic
// and must never prevent paperless-gpt from starting.
func Init(ctx context.Context, serviceVersion string) (func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }

	// The W3C trace context propagator is installed even when tracing is off:
	// it is then a cheap no-op, and it keeps the traceparent header the rest of
	// the code forwards on outbound calls consistent with the active span.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	if !Enabled() {
		return noop, nil
	}

	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return noop, fmt.Errorf("create OTLP/HTTP trace exporter: %w", err)
	}

	res, err := resource.New(ctx,
		// Defaults first; the environment detector below wins on conflict so
		// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES always take effect.
		resource.WithAttributes(
			semconv.ServiceName(defaultServiceName),
			semconv.ServiceVersion(serviceVersion),
		),
		resource.WithTelemetrySDK(),
		resource.WithFromEnv(),
	)
	if err != nil {
		// A schema URL conflict still yields a usable partial resource.
		log.Warnf("Building the trace resource returned %v; continuing with the partial resource", err)
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(SamplerFromEnv()),
	)
	otel.SetTracerProvider(provider)

	// The default handler writes to stderr; route exporter complaints through
	// the application logger instead. Error messages contain no span payload.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		log.Warnf("OpenTelemetry: %v", err)
	}))

	log.Infof("Tracing enabled (endpoint %s)", endpoint())
	return provider.Shutdown, nil
}

// SamplerFromEnv builds the sampler described by OTEL_TRACES_SAMPLER and
// OTEL_TRACES_SAMPLER_ARG. Unknown or invalid values fall back to the
// specification default (parentbased_always_on) instead of failing startup.
func SamplerFromEnv() sdktrace.Sampler {
	return samplerFrom(os.Getenv("OTEL_TRACES_SAMPLER"), os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
}

func samplerFrom(name, arg string) sdktrace.Sampler {
	name = strings.ToLower(strings.TrimSpace(name))

	ratio := 1.0
	if raw := strings.TrimSpace(arg); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		switch {
		case err != nil || math.IsNaN(parsed) || parsed < 0 || parsed > 1:
			log.Warnf("Ignoring invalid OTEL_TRACES_SAMPLER_ARG %q: expected a number between 0 and 1", raw)
		default:
			ratio = parsed
		}
	}

	switch name {
	case "", "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	default:
		log.Warnf("Unknown OTEL_TRACES_SAMPLER %q, using parentbased_always_on", name)
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

// Start begins an internal span using the package tracer. It never returns a
// nil span, so callers can End unconditionally.
func Start(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(tracerName).Start(ctx, name, trace.WithAttributes(attrs...))
}

// StartServer begins a server span, used for inbound HTTP requests.
func StartServer(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(tracerName).Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attrs...),
	)
}

// StartClient begins a client span, used for outbound HTTP requests.
func StartClient(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(tracerName).Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
}

// End finishes a span and records err when it is set. A cancelled context is
// not recorded as an error: it usually means paperless-gpt is shutting down,
// not that the operation failed.
func End(span trace.Span, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// Extract continues an inbound trace from the request headers. The W3C
// traceparent header set by an upstream proxy (Traefik, Alloy) is honoured so
// one trace covers the ingress and the application work it triggers.
func Extract(ctx context.Context, header http.Header) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(header))
}

// TraceparentFromContext formats the active span as a W3C traceparent header
// value, or returns "" when the context carries no valid span. The existing
// request-correlation code uses it to keep its forwarded header and log field
// aligned with the trace the SDK actually records.
func TraceparentFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.IsValid() {
		return ""
	}
	flags := "00"
	if spanContext.IsSampled() {
		flags = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", spanContext.TraceID(), spanContext.SpanID(), flags)
}

// transport is an http.RoundTripper that records one client span per outbound
// request and injects the W3C trace context so downstream services (LiteLLM,
// Docling, paperless-ngx) can join the same trace.
type transport struct {
	base http.RoundTripper
}

// NewTransport wraps base with client-span instrumentation. A nil base uses
// http.DefaultTransport.
func NewTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

// RoundTrip implements http.RoundTripper.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	// Query strings, headers and bodies can carry document content or
	// credentials; the method, host and path are enough to identify the call.
	attrs := []attribute.KeyValue{
		semconv.HTTPRequestMethodKey.String(req.Method),
	}
	if req.URL != nil {
		attrs = append(attrs, semconv.URLPath(req.URL.Path))
		if host := req.URL.Hostname(); host != "" {
			attrs = append(attrs, semconv.ServerAddress(host))
		}
	}
	ctx, span := StartClient(ctx, req.Method, attrs...)
	defer span.End()

	outbound := req.Clone(ctx)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(outbound.Header))

	resp, err := t.base.RoundTrip(outbound)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	span.SetAttributes(semconv.HTTPResponseStatusCode(resp.StatusCode))
	if resp.StatusCode >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
	}
	return resp, nil
}
