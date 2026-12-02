// Package telemetry provides Prometheus metrics collection and monitoring functionality
// for the Bifrost HTTP service. This file contains the setup and configuration
// for Prometheus metrics collection, including HTTP middleware and metric definitions.
package telemetry

import (
	"log"
	"math"
	"slices"
	"strings"

	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/valyala/fasthttp"
)

// getPrometheusLabelValues takes an array of expected label keys and a map of header values,
// and returns an array of values in the same order as the keys, using empty string for missing values.
func getPrometheusLabelValues(expectedLabels []string, headerValues map[string]string) []string {
	values := make([]string, len(expectedLabels))
	for i, label := range expectedLabels {
		if value, exists := headerValues[label]; exists {
			values[i] = value
		} else {
			values[i] = "" // Default empty value for missing labels
		}
	}
	return values
}

// collectPrometheusKeyValues collects all metrics for a request including:
// - Default metrics (path, method, status)
// - Custom dimension headers (x-bf-dim-*) — the canonical header prefix
// Returns a map of all label values
func collectPrometheusKeyValues(ctx *fasthttp.RequestCtx) map[string]string {
	path := string(ctx.Path())
	// Prefer the matched route template over the raw path, whose embedded model names
	// and resource IDs would explode metric cardinality.
	if route, ok := ctx.UserValue(string(schemas.BifrostContextKeyHTTPRoute)).(string); ok && route != "" {
		path = route
	}
	method := string(ctx.Method())

	// Initialize with default metrics
	labelValues := map[string]string{
		"path":   path,
		"method": method,
	}

	// Collect custom dimension headers
	ctx.Request.Header.All()(func(key, value []byte) bool {
		keyStr := strings.ToLower(string(key))
		// x-bf-dim-* (canonical custom-dimension prefix)
		if labelName, ok := strings.CutPrefix(keyStr, "x-bf-dim-"); ok && labelName != "" {
			if labelName != "path" && labelName != "method" { // it was prepoulated in the context
				// Label values must be valid UTF-8; a header can carry any bytes.
				v := strings.ToValidUTF8(string(value), "\ufffd")
				labelValues[labelName] = v
				ctx.SetUserValue(keyStr, v)
			}
		}
		return true
	})

	return labelValues
}

// spliceLabelValues returns promLabelValues with extras inserted between the default
// labels (the first nDefault values) and the custom labels that follow them, matching
// metric definitions that declare default labels, then extras, then custom labels.
// The input slice is never mutated.
func spliceLabelValues(promLabelValues []string, nDefault int, extras ...string) []string {
	return slices.Insert(slices.Clone(promLabelValues), nDefault, extras...)
}

// safeObserve safely records a value in a Prometheus histogram.
// It prevents recording invalid values (negative or infinite) that could cause issues.
func safeObserve(histogram *prometheus.HistogramVec, value float64, labels ...string) {
	if value > 0 && value < math.MaxFloat64 {
		metric, err := histogram.GetMetricWithLabelValues(labels...)
		if err != nil {
			log.Printf("Error getting metric with label values: %v", err)
		} else {
			metric.Observe(value)
		}
	}
}

// withoutLabels returns names without the ones in drop, in a slice of its own.
func withoutLabels(names, drop []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !slices.Contains(drop, name) {
			out = append(out, name)
		}
	}
	return out
}

// containsLabel checks if a string slice contains a specific label, ignoring differences
// between underscores and hyphens. It checks for:
// - Direct match
// - Match after removing underscores
// - Match after replacing hyphens with underscores
// - Match after replacing underscores with hyphens
func containsLabel(slice []string, label string) bool {
	for _, s := range slice {
		// Direct match
		if s == label {
			return true
		}
		// Match after replacing hyphens with underscores
		if strings.ReplaceAll(s, "-", "_") == strings.ReplaceAll(label, "-", "_") {
			return true
		}
		// Match after replacing underscores with hyphens
		if strings.ReplaceAll(s, "_", "-") == strings.ReplaceAll(label, "_", "-") {
			return true
		}
	}
	return false
}
