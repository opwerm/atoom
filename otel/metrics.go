package otel

import (
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// The buckets of durations, in seconds. The library's own are made for milliseconds. Which ladder an instrument takes is a matter
// of what it times, not of the host: a histogram gets FastBuckets unless it asks for others, as an instrument of a model does
// with metric.WithExplicitBucketBoundaries(ModelBuckets()...).

// FastBuckets are the buckets for what a store, a file store, a search, a policy, a transport or a key driver does.
func FastBuckets() []float64 {
	return []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1, 5}
}

// ModelBuckets are the buckets for what asks a model: embed, rerank, describe, transcribe and convert.
func ModelBuckets() []float64 {
	return []float64{0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 10, 30, 60, 120, 300, 900}
}

// aggregation is how both readers count: histograms with FastBuckets where the instrument names none, and no smallest or largest
// value, which is the exact value of one call.
func aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	if kind == sdkmetric.InstrumentKindHistogram {
		return sdkmetric.AggregationExplicitBucketHistogram{Boundaries: FastBuckets(), NoMinMax: true}
	}
	return sdkmetric.DefaultAggregationSelector(kind)
}
