package ogenotel_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"

	"github.com/ogen-go/ogen/middleware"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ogen-contrib/ogen-otel"
)

type exampleRoute struct {
	name, id, group, pattern string
}

func (r exampleRoute) Name() string           { return r.name }
func (r exampleRoute) OperationID() string    { return r.id }
func (r exampleRoute) OperationGroup() string { return r.group }
func (r exampleRoute) PathPattern() string    { return r.pattern }

type exampleServer struct {
	mw middleware.Middleware
}

func (s *exampleServer) FindPath(method string, u *url.URL) (exampleRoute, bool) {
	if method == http.MethodGet && u.Path == "/v1/items/42" {
		return exampleRoute{
			name:    "GetItem",
			id:      "Items_get",
			group:   "Items",
			pattern: "/v1/items/{item_id}",
		}, true
	}
	return exampleRoute{}, false
}

func (s *exampleServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.mw != nil {
		req := middleware.Request{
			Context:       r.Context(),
			OperationName: "GetItem",
			OperationID:   "Items_get",
			Raw:           r,
		}
		_, _ = s.mw(req, func(_ middleware.Request) (middleware.Response, error) {
			return middleware.Response{}, nil
		})
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"id":"42"}`))
}

func ExampleWrap() {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	srv := &exampleServer{
		mw: ogenotel.Middleware(),
	}

	handler := ogenotel.Wrap(
		srv,
		ogenotel.WithTracerProvider(tp),
	)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/42", nil))

	span := exporter.GetSpans()[0]
	attrs := attrMap(span.Attributes)
	fmt.Printf("span=%q route=%s op_id=%s group=%s\n",
		span.Name,
		attrs["http.route"],
		attrs["ogen.operation.id"],
		attrs["ogen.operation.group"],
	)

	// Output:
	// span="GET /v1/items/{item_id}" route=/v1/items/{item_id} op_id=Items_get group=Items
}

func ExampleRecordPanic() {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	recoverMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if recovered := recover(); recovered != nil {
					ogenotel.RecordPanic(r.Context(), recovered, debug.Stack())
					w.WriteHeader(http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}

	srv := &exampleServer{}
	var chain http.Handler = http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		panic("unexpected nil pointer")
	})
	chain = recoverMiddleware(chain)
	chain = ogenotel.WrapHandler(
		chain,
		ogenotel.WithFinder(srv),
		ogenotel.WithTracerProvider(tp),
	)

	chain.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/42", nil))

	span := exporter.GetSpans()[0]
	evAttrs := attrMap(span.Events[0].Attributes)
	fmt.Printf("span=%q status=%s exception.type=%s has_message=%t\n",
		span.Name,
		span.Status.Code,
		evAttrs["exception.type"],
		evAttrs["exception.message"] != nil,
	)

	// Output:
	// span="GET /v1/items/{item_id}" status=Error exception.type=string has_message=false
}
