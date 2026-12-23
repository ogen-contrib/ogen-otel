# ogen-otel

[![CI](https://github.com/ogen-contrib/ogen-otel/actions/workflows/ci.yml/badge.svg)](https://github.com/ogen-contrib/ogen-otel/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ogen-contrib/ogen-otel?include_prereleases)](https://github.com/ogen-contrib/ogen-otel/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/ogen-contrib/ogen-otel.svg)](https://pkg.go.dev/github.com/ogen-contrib/ogen-otel)
[![License](https://img.shields.io/github/license/ogen-contrib/ogen-otel)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![ogen](https://img.shields.io/badge/ogen-v1-blue)](https://github.com/ogen-go/ogen)

`ogenotel` is a thin, [ogen](https://github.com/ogen-go/ogen)-native OpenTelemetry wrapper built directly on [`otelhttp`](https://pkg.go.dev/go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp) that resolves OpenAPI operations up front via `FindPath`, gives `otelhttp` accurate `http.route` and `"{METHOD} {PathPattern}"` span names on tick 0, and enriches spans (and optionally metrics) with ogen operation attributes.

## Features

- **Tick-0 route resolution without `http.ServeMux` workarounds:** Calls `FindPath` at most once per request before `otelhttp` starts the server span, setting `r.Pattern = route.PathPattern()` on matched routes and clearing `r.Pattern = ""` on unmatched `404`/`405` routes so catch-all mux prefixes (e.g. `/v1/`) never pollute `http.route`.
- **Built directly on `otelhttp`:** Delegates W3C context propagation, HTTP semantic conventions, server span status rules (`5xx` -> `Error`, `4xx` -> `Unset`), and HTTP metrics (`http.server.request.duration`, opt-in body sizes) directly to `otelhttp`.
- **Outer middleware composition via `WithFinder`:** Lets `ogenotel.WrapHandler` sit outermost around [`ogen-slog`](https://github.com/ogen-contrib/ogen-slog) and external panic recovery middlewares so every inner log entry and error handler sees valid `trace_id`/`span_id`.
- **Optional inner ogen `Middleware`:** Records handler errors via `span.RecordError` without marking `4xx` HTTP server spans as failed, backfills webhook operation metadata under `WrapHandler`, and optionally creates a child internal span around handler execution via `WithHandlerSpan(true)`.
- **Privacy-first panic & error helpers:** `RecordPanic` records `exception.type` unconditionally while gating raw panic messages (`exception.message`) and stack traces (`exception.stacktrace`) behind `WithPanic(true)` and `WithStack(true)`.

## Installation

```bash
go get github.com/ogen-contrib/ogen-otel
```

## Usage

### Wrapping an ogen `*Server`

Mount `ogenotel.Middleware()` inside `NewServer` and wrap the generated `*Server` with `ogenotel.Wrap`:

```go
server, err := petstore.NewServer(
    handler,
    petstore.WithMiddleware(ogenotel.Middleware()),
)
if err != nil {
    panic(err)
}

httpHandler := ogenotel.Wrap(
    server,
    ogenotel.IgnoreOperationID("Health_check"),
)
```

For non-`FindPath` handlers such as `WebhookServer.Handler(name)`, OpenAPI documentation endpoints, or standalone probes, use `ogenotel.WrapHandler(next, opts...)`.

### Composing with `ogen-slog` and external panic recovery

Use `ogenotel.WithFinder(server)` on `WrapHandler` so `ogenotel` sits outermost in the HTTP middleware chain while resolving ogen routes once up front:

```go
func WithRecover(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        defer func() {
            if recovered := recover(); recovered != nil {
                stack := debug.Stack()
                ogenotel.RecordPanic(r.Context(), recovered, stack)
                ogenslog.RecordPanic(r.Context(), recovered, stack)
                w.WriteHeader(http.StatusInternalServerError)
            }
        }()
        next.ServeHTTP(w, r)
    })
}

handler := http.Handler(server)
handler = WithRecover(handler)
handler = ogenslog.WrapHandler(handler, ogenslog.WithFinder(server))
handler = ogenotel.WrapHandler(handler, ogenotel.WithFinder(server))
```

Inside `Handler.NewError(ctx, err)` or `WithErrorHandler`, call `ogenotel.RecordError(ctx, err)` to record decode, validation, and handler errors on the active span without altering `otelhttp`'s HTTP status-code mapping.

## Telemetry & Options Reference

### Span Naming & Attributes

| Case | Span Name | `http.route` | `ogen.operation.{name,id,group}` |
| --- | --- | --- | --- |
| Matched route | `"{METHOD} {PathPattern}"` | `PathPattern` | Attached (`id` and `group` omitted when empty) |
| Unmatched route (`404`, `405`) | `"{METHOD}"` | Omitted | Omitted |

By default, `otelhttp` metrics emit strictly standard OpenTelemetry HTTP semantic convention attributes. Pass `ogenotel.WithOperationMetricAttributes(true)` to attach `ogen.operation.{name,id,group}` to server metrics on matched routes.

### Functional Options

| Category | Option | Default |
| --- | --- | --- |
| Routing | `WithFinder(finder)` | `server` in `Wrap`; unset in `WrapHandler` |
| Filtering | `WithFilter(fn)`, `IgnoreOperationID(...)`, `IgnoreOperationGroup(...)`, `IgnorePathPattern(...)`, `IgnoreMethod(...)` | Instrument all requests |
| Providers & Propagation | `WithTracerProvider(tp)`, `WithMeterProvider(mp)`, `WithPropagators(p)` | Global OTel providers |
| Public Endpoints | `WithPublicEndpoint()`, `WithPublicEndpointFn(fn)` | Child span of incoming trace |
| Spans & Metrics | `WithSpanNameFormatter(fn)`, `WithAttributes(...)`, `WithAttributesFn(fn)`, `WithOperationMetricAttributes(bool)`, `WithOtelHTTPOptions(...)` | OTel HTTP semconv |
| Middleware & Privacy | `WithHandlerSpan(bool)`, `WithErrorFilter(fn)`, `WithPanic(bool)`, `WithStack(bool)` | `false`, record all errors, `false`, `false` |

## Development

### Nix

```bash
nix develop
make lint
make test
```

### Run tests

```bash
go tool ginkgo run -v -r --race -coverprofile=coverage.out -covermode=atomic ./...
```

## License

[MIT](LICENSE)
