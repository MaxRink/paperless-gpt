# OpenTelemetry tracing

paperless-gpt can export distributed traces over OTLP/HTTP. Tracing is
**opt-in and off by default**: unless an OTLP endpoint is configured, every
instrumentation helper is a no-op and the process never opens a connection to a
collector.

## What is traced

| Span | Kind | Attributes |
| --- | --- | --- |
| `GET`/`POST`/… (inbound HTTP) | server | `http.request.method`, `url.path`, `server.address`, `http.route`, `http.response.status_code` |
| `GET`/`POST`/… (outbound HTTP) | client | `http.request.method`, `url.path`, `server.address`, `http.response.status_code` |
| `llm.call`, `llm.generate_content` | internal | `gen_ai.system`, `gen_ai.request.model` |
| `paperless_gpt.poll` | internal | `paperless_gpt.documents.processed` |
| `paperless_gpt.suggestions.document` | internal | `paperless_gpt.document.id` |
| `paperless_gpt.ocr.process` | internal | `paperless_gpt.document.id`, `paperless_gpt.ocr.provider` |

* Inbound requests continue an incoming W3C `traceparent` header, so a trace
  that starts at a reverse proxy (Traefik, nginx, an ingress) or an upstream
  OpenTelemetry-instrumented service covers paperless-gpt's work too.
* Outbound calls to paperless-ngx, Docling, Ollama, OpenAI-compatible
  endpoints, Anthropic and Mistral OCR inject `traceparent`, so the downstream
  service can join the same trace when it is instrumented.
* The background poll and the per-document spans group all provider calls, LLM
  calls and API writes that belong to one document.

## What is deliberately not recorded

Prompts, completions, document text, request/response bodies, query strings and
HTTP headers (including credentials) are never attached to spans. Only the path
of an outbound URL is recorded, not its query string. Document IDs and model
names are recorded because they are needed to find the right trace.

## Enable it

```yaml
services:
  paperless-gpt:
    environment:
      OTEL_EXPORTER_OTLP_ENDPOINT: "http://otel-collector:4318"
      OTEL_SERVICE_NAME: "paperless-gpt"
      OTEL_RESOURCE_ATTRIBUTES: "deployment.environment.name=homelab"
      # 10 % of new traces; parents of an already-sampled trace stay sampled.
      OTEL_TRACES_SAMPLER: "parentbased_traceidratio"
      OTEL_TRACES_SAMPLER_ARG: "0.1"
```

| Variable | Default | Purpose |
| --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(empty — tracing off)* | Collector base URL, e.g. `http://collector:4318`. Spans go to `/v1/traces`. |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | *(empty)* | Trace-specific endpoint; takes precedence over the base URL. Setting only this also enables tracing. |
| `OTEL_EXPORTER_OTLP_HEADERS` | *(empty)* | `Key=Value` headers for collectors that require a token. Treat as a credential. |
| `OTEL_SERVICE_NAME` | `paperless-gpt` | `service.name` resource attribute. |
| `OTEL_RESOURCE_ATTRIBUTES` | *(empty)* | Extra resource attributes such as `deployment.environment.name`. |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_on` | `always_on`, `always_off`, `traceidratio`, `parentbased_traceidratio`, `parentbased_always_off`. Unknown values fall back to the default with a warning. |
| `OTEL_TRACES_SAMPLER_ARG` | *(empty)* | Ratio between `0` and `1` for the ratio samplers. |
| `OTEL_SDK_DISABLED` | `false` | `true` disables tracing without removing the endpoint. |

Only **OTLP over HTTP/protobuf** is supported. `OTEL_EXPORTER_OTLP_PROTOCOL`
and `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` are ignored; use an `http://` or
`https://` endpoint. `OTEL_EXPORTER_OTLP_CERTIFICATE`, client certificates and
compression settings are not exposed as variables; configure TLS termination at
the collector instead.

## Disable it

Remove `OTEL_EXPORTER_OTLP_ENDPOINT`/`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, or set
`OTEL_SDK_DISABLED=true` to keep the configuration but stop exporting. No code
change or rebuild is needed; restart the container.

## Operational behaviour

* Spans are exported in batches (default OpenTelemetry batching, 5 s schedule).
  paperless-gpt has no graceful-shutdown handler, so a `SIGTERM` can drop up to
  one batch (about 5 s of spans). This only affects diagnostics, never document
  processing.
* An unreachable collector never blocks request handling or a document run: the
  exporter retries in the background and drops spans after its own limits. A
  failure to create the exporter at startup is logged and tracing stays off.
* Export errors are logged through the application logger with the
  `component=tracing` field.

## Verification

1. Restart paperless-gpt with the endpoint configured and look for
   `Tracing enabled (endpoint …)` in the log.
2. Run an OCR or suggestion so a document span is produced, or just open the UI.
3. In the trace backend query for the service name (`paperless-gpt` by default)
   and check that a document run shows `paperless_gpt.ocr.process` or
   `paperless_gpt.suggestions.document` with client spans below it.
4. If traces are missing, check the `component=tracing` warnings: a wrong path
   (`/v1/traces` duplicated), an unreachable collector, or a sampler set to
   `always_off` are the usual causes.

## Collector requirements

Any OpenTelemetry collector with an OTLP/HTTP receiver works. Paperless-gpt does
not require a specific backend (Tempo, Jaeger, OTLP-compatible SaaS, …). The
`/api/config` view lists the registry entries under **Observability**; secret
values such as `OTEL_EXPORTER_OTLP_HEADERS` are only reported as set/unset.
