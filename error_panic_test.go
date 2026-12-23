package ogenotel_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ogen-contrib/ogen-otel"
)

// sliceValidationError is a non-comparable error type (slice) verifying that
// error deduplication never panics when comparing interface values.
type sliceValidationError []string

func (e sliceValidationError) Error() string {
	return strings.Join(e, "; ")
}

var _ = Describe("RecordError & RecordPanic", func() {
	var h *telemetryHarness

	BeforeEach(func() {
		h = newTelemetryHarness()
	})

	AfterEach(func() {
		h.Shutdown()
	})

	It("safely no-ops on nil contexts, nil values, non-recording spans, and ended spans", func() {
		//nolint:staticcheck // Deliberately verifying defensive nil context handling.
		ogenotel.RecordError(nil, errors.New("boom"))
		//nolint:staticcheck // Deliberately verifying defensive nil context handling.
		ogenotel.RecordPanic(nil, "boom", debug.Stack())
		//nolint:staticcheck // Deliberately verifying defensive nil context handling.
		_, matched := ogenotel.GetRoute(nil)
		Expect(matched).To(BeFalse())

		// Non-recording span in context.Background()
		ogenotel.RecordError(context.Background(), errors.New("boom"))
		ogenotel.RecordPanic(context.Background(), "boom", debug.Stack())

		// Active span with nil error / nil panic value
		ctx, span := h.tp.Tracer("test").Start(context.Background(), "active")
		ogenotel.RecordError(ctx, nil)
		ogenotel.RecordPanic(ctx, nil, debug.Stack())
		span.End()

		// Ended span is non-recording
		ogenotel.RecordError(ctx, errors.New("after-end"))
		ogenotel.RecordPanic(ctx, "after-end", debug.Stack())

		spans := h.Spans()
		Expect(spans).To(HaveLen(1))
		Expect(spans[0].Events).To(BeEmpty())
		Expect(spans[0].Status.Code).To(Equal(codes.Unset))
	})

	It("records errors with custom trace.EventOptions and handles non-comparable slice error types", func() {
		ctx, span := h.tp.Tracer("test").Start(context.Background(), "direct-record-error")
		ogenotel.RecordError(
			ctx,
			errors.New("decode failure"),
			trace.WithAttributes(attribute.String("ogen.stage", "decode")),
		)
		span.End()

		spans := h.Spans()
		Expect(spans).To(HaveLen(1))
		Expect(spans[0].Status.Code).To(Equal(codes.Unset))
		Expect(spans[0].Events).To(HaveLen(1))
		Expect(attrMap(spans[0].Events[0].Attributes)).To(HaveKeyWithValue("ogen.stage", "decode"))
		Expect(attrMap(spans[0].Events[0].Attributes)).To(HaveKeyWithValue("exception.message", "decode failure"))

		// Non-comparable slice error recorded twice inside Wrap must never panic
		h.ResetSpans()
		handler := ogenotel.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := sliceValidationError{"field a required", "field b invalid"}
				ogenotel.RecordError(r.Context(), err)
				ogenotel.RecordError(r.Context(), err)
				w.WriteHeader(http.StatusUnprocessableEntity)
			}),
			h.Options()...,
		)
		Expect(func() {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/validate", nil))
		}).NotTo(Panic())
		Expect(h.Spans()[0].Events).NotTo(BeEmpty())
	})

	It("gates raw panic message and stack trace behind WithPanic and WithStack while always setting codes.Error and exception.type", func() {
		// 1. Direct span without ogenotel config defaults to privacy-safe (exception.type only, status "panic")
		ctx, span := h.tp.Tracer("test").Start(context.Background(), "direct-panic")
		ogenotel.RecordPanic(ctx, errors.New("secret-db-password-in-panic"), debug.Stack())
		span.End()

		spans := h.Spans()
		Expect(spans).To(HaveLen(1))
		Expect(spans[0].Status.Code).To(Equal(codes.Error))
		Expect(spans[0].Status.Description).To(Equal("panic"))
		Expect(spans[0].Events).To(HaveLen(1))
		evAttrs := attrMap(spans[0].Events[0].Attributes)
		Expect(evAttrs).To(HaveKeyWithValue("exception.type", "*errors.errorString"))
		Expect(evAttrs).NotTo(HaveKey("exception.message"))
		Expect(evAttrs).NotTo(HaveKey("exception.stacktrace"))

		// 2. WithPanic(true) and WithStack(true) enabled inside WrapHandler
		h.ResetSpans()
		optInHandler := ogenotel.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Mid-stream panic after HTTP 200 header was already written:
				// RecordPanic marks codes.Error ("panic") even though HTTP status is 200!
				w.WriteHeader(http.StatusOK)
				ogenotel.RecordPanic(r.Context(), "explicit-panic-detail", []byte("goroutine 1 [running]:\nmain.go:42"))
			}),
			h.Options(
				ogenotel.WithPanic(true),
				ogenotel.WithStack(true),
			)...,
		)
		optInHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil))

		spans = h.Spans()
		Expect(spans).To(HaveLen(1))
		Expect(spans[0].Status.Code).To(Equal(codes.Error))
		Expect(spans[0].Status.Description).To(Equal("panic"))
		Expect(spans[0].Events).To(HaveLen(1))
		evAttrs = attrMap(spans[0].Events[0].Attributes)
		Expect(evAttrs).To(HaveKeyWithValue("exception.type", "string"))
		Expect(evAttrs).To(HaveKeyWithValue("exception.message", "explicit-panic-detail"))
		Expect(evAttrs).To(HaveKeyWithValue("exception.stacktrace", "goroutine 1 [running]:\nmain.go:42"))

		// 3. WithStack(true) omits exception.stacktrace when stack slice is empty, and filtered requests no-op RecordPanic/RecordError
		h.ResetSpans()
		emptyStackHandler := ogenotel.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ogenotel.RecordPanic(r.Context(), 42, nil)
				w.WriteHeader(http.StatusInternalServerError)
			}),
			h.Options(ogenotel.WithStack(true))...,
		)
		emptyStackHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/empty-stack", nil))
		evAttrs = attrMap(h.Spans()[0].Events[0].Attributes)
		Expect(evAttrs).To(HaveKeyWithValue("exception.type", "int"))
		Expect(evAttrs).NotTo(HaveKey("exception.stacktrace"))

		h.ResetSpans()
		outerCtx, outerSpan := h.tp.Tracer("outer").Start(context.Background(), "outer")
		filteredHandler := ogenotel.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ogenotel.RecordError(r.Context(), errors.New("filtered-err"))
				ogenotel.RecordPanic(r.Context(), "filtered-panic", debug.Stack())
				w.WriteHeader(http.StatusOK)
			}),
			h.Options(ogenotel.IgnoreMethod(http.MethodGet))...,
		)
		filteredHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/filtered", nil).WithContext(outerCtx))
		outerSpan.End()
		Expect(h.Spans()).To(HaveLen(1))
		Expect(h.Spans()[0].Events).To(BeEmpty())
	})
})
