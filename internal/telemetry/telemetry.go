// Package telemetry sends traces and metrics over OTLP/HTTP, using the
// OpenTelemetry GenAI semantic conventions for model calls.
//
// It is off unless OTEL_EXPORTER_OTLP_ENDPOINT is set (for the local stack:
// http://localhost:4318, see scripts/observability.sh). When off, the global
// no-op providers make every span and metric call free.
//
// Any OTLP backend works: the Grafana LGTM container (Tempo for traces,
// Prometheus for metrics, Grafana dashboards) or Langfuse, which accepts
// OTLP traces at /api/public/otel and reads the gen_ai.* attributes.
package telemetry

import (
	"context"
	"errors"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const scope = "github.com/rishi-sangare/sleuth"

// Setup installs the exporters if OTEL_EXPORTER_OTLP_ENDPOINT is set and
// returns a function that flushes and stops them.
func Setup(ctx context.Context, service string) (func(context.Context) error, error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	res := resource.NewSchemaless(attribute.String("service.name", service))
	te, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(te), sdktrace.WithResource(res))
	me, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, err
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(me, sdkmetric.WithInterval(5*time.Second))),
		sdkmetric.WithResource(res),
		// Latency buckets in seconds that resolve 20 ms to 10 s.
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Kind: sdkmetric.InstrumentKindHistogram, Unit: "s"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.02, 0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3, 5, 10}}},
		)),
	)
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	instruments = newInstruments()
	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, nil
}

// Tracer is the package tracer.
func Tracer() trace.Tracer { return otel.Tracer(scope) }

// Instruments are created from whichever meter provider is installed.
type Instruments struct {
	// GenAI semantic conventions.
	OpDuration metric.Float64Histogram // gen_ai.client.operation.duration
	TokenUsage metric.Int64Histogram   // gen_ai.client.token.usage
	// Sleuth's own.
	Requests  metric.Int64Counter     // sleuth.qassist.requests
	Duration  metric.Float64Histogram // sleuth.qassist.duration
	Agreement metric.Int64Counter     // sleuth.rollout.shadow_comparisons
	Percent   metric.Int64Gauge       // sleuth.rollout.percent
	Events    metric.Int64Counter     // sleuth.rollout.events
	ToolCalls metric.Int64Counter     // sleuth.agent.tool_calls
}

var instruments = newInstruments()

// M returns the instruments.
func M() *Instruments { return instruments }

func newInstruments() *Instruments {
	m := otel.Meter(scope)
	i := &Instruments{}
	i.OpDuration, _ = m.Float64Histogram("gen_ai.client.operation.duration", metric.WithUnit("s"),
		metric.WithDescription("GenAI operation duration"))
	i.TokenUsage, _ = m.Int64Histogram("gen_ai.client.token.usage", metric.WithUnit("{token}"),
		metric.WithDescription("Tokens used per call, by gen_ai.token.type"))
	i.Requests, _ = m.Int64Counter("sleuth.qassist.requests",
		metric.WithDescription("Query assist requests by arm, outcome and escalation reason"))
	i.Duration, _ = m.Float64Histogram("sleuth.qassist.duration", metric.WithUnit("s"),
		metric.WithDescription("End-to-end query assist latency by arm"))
	i.Agreement, _ = m.Int64Counter("sleuth.rollout.shadow_comparisons",
		metric.WithDescription("Shadowed requests, by whether candidate and incumbent found the same files"))
	i.Percent, _ = m.Int64Gauge("sleuth.rollout.percent",
		metric.WithDescription("Share of traffic the candidate serves (0 = shadow or rolled back)"))
	i.Events, _ = m.Int64Counter("sleuth.rollout.events",
		metric.WithDescription("Rollout promotions, holds and rollbacks"))
	i.ToolCalls, _ = m.Int64Counter("sleuth.agent.tool_calls",
		metric.WithDescription("Agent tool calls by tool and error"))
	return i
}

// ModelCall records one model call as a GenAI client span plus the two
// GenAI metrics. Call end with the token counts and the error.
//
//	ctx, end := telemetry.ModelCall(ctx, "chat", "llama.cpp", "qmodel-1.5b-Q8_0")
//	... call ...
//	end(responseModel, inTokens, outTokens, err)
func ModelCall(ctx context.Context, op, provider, model string) (context.Context, func(respModel string, in, out int, err error)) {
	start := time.Now()
	ctx, span := Tracer().Start(ctx, op+" "+model, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("gen_ai.operation.name", op),
			attribute.String("gen_ai.provider.name", provider),
			attribute.String("gen_ai.request.model", model),
		))
	return ctx, func(respModel string, in, out int, err error) {
		if respModel == "" {
			respModel = model
		}
		attrs := []attribute.KeyValue{
			attribute.String("gen_ai.operation.name", op),
			attribute.String("gen_ai.provider.name", provider),
			attribute.String("gen_ai.request.model", model),
			attribute.String("gen_ai.response.model", respModel),
		}
		span.SetAttributes(attribute.String("gen_ai.response.model", respModel),
			attribute.Int("gen_ai.usage.input_tokens", in),
			attribute.Int("gen_ai.usage.output_tokens", out))
		if err != nil {
			span.RecordError(err)
			span.SetAttributes(attribute.String("error.type", "model_error"))
			attrs = append(attrs, attribute.String("error.type", "model_error"))
		}
		span.End()
		M().OpDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
		M().TokenUsage.Record(ctx, int64(in), metric.WithAttributes(append(attrs, attribute.String("gen_ai.token.type", "input"))...))
		M().TokenUsage.Record(ctx, int64(out), metric.WithAttributes(append(attrs, attribute.String("gen_ai.token.type", "output"))...))
	}
}
