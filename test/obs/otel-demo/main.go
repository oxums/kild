// Command otel-demo is an ordinary OpenTelemetry-instrumented program, used by
// the P2 observability demo (core/api/ops_traces_demo_linux_test.go). It knows
// nothing about Kild: the OTEL_* variables Kild injects configure the SDK.
// It records one checkout trace (server → db → payment, the payment failing)
// and exits after flushing.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func main() {
	ctx := context.Background()
	exp, err := otlptracehttp.New(ctx) // endpoint, headers, protocol from OTEL_EXPORTER_OTLP_*
	if err != nil {
		fmt.Fprintln(os.Stderr, "exporter:", err)
		os.Exit(1)
	}
	res, _ := resource.Merge(resource.Default(), resource.Environment()) // OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	tr := tp.Tracer("otel-demo")

	ctx, root := tr.Start(ctx, "POST /checkout", trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.route", "/checkout"), attribute.Int("http.response.status_code", 502)))
	_, db := tr.Start(ctx, "SELECT cart", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("db.system", "postgresql")))
	time.Sleep(15 * time.Millisecond)
	db.End()
	_, pay := tr.Start(ctx, "POST payments/charge", trace.WithSpanKind(trace.SpanKindClient))
	time.Sleep(40 * time.Millisecond)
	pay.RecordError(errors.New("card processor timed out"))
	pay.SetStatus(codes.Error, "card processor timed out")
	pay.End()
	root.SetStatus(codes.Error, "payment failed")
	root.End()
	fmt.Println(root.SpanContext().TraceID().String())

	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tp.Shutdown(sctx); err != nil { // flushes; fails if the receiver refused the batch
		fmt.Fprintln(os.Stderr, "flush:", err)
		os.Exit(1)
	}
}
