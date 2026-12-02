// Package telemetry provides Prometheus metrics collection and monitoring functionality
// for the Bifrost HTTP service. This file contains the setup and configuration
// for Prometheus metrics collection, including HTTP middleware and metric definitions.
package telemetry

import (
	"log"
	"math"
	"regexp"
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
	// Prefer the matched route template over the raw path, whose embedded model names
	// and resource IDs would explode metric cardinality.
	path, _ := ctx.UserValue(string(schemas.BifrostContextKeyHTTPRoute)).(string)
	if path == "" {
		// Label values must be valid UTF-8; a decoded path can carry any bytes.
		path = strings.ToValidUTF8(string(ctx.Path()), "\ufffd")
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

// entityLabelTypePattern is an entity type slug that can stand in a Prometheus label name.
var entityLabelTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// resolveEntityLabelTypes keeps the configured entity types that are valid slugs, once each, in the
// order given. Labels are fixed at registration, so a bad slug is dropped with a warning rather than
// failing every observation.
func resolveEntityLabelTypes(types []string, logger schemas.Logger) []string {
	var out []string
	for _, raw := range types {
		entityType := strings.TrimSpace(raw)
		if !entityLabelTypePattern.MatchString(entityType) {
			if logger != nil {
				logger.Warn("telemetry plugin: entity_label_types entry %q is not an entity type slug, it will be ignored", raw)
			}
			continue
		}
		if slices.Contains(out, entityType) {
			continue
		}
		out = append(out, entityType)
	}
	return out
}

// entityLabelName is the Prometheus label carrying the record names of entityType.
func entityLabelName(entityType string) string { return "entity_" + entityType }

// entityLabelNames maps each entity type to its label name, in order.
func entityLabelNames(types []string) []string {
	out := make([]string, len(types))
	for i, entityType := range types {
		out[i] = entityLabelName(entityType)
	}
	return out
}

// entitySetNames is the canonical record names of entityType among sets, or "" when there are none.
func entitySetNames(sets []schemas.EntityAttrSet, entityType string) string {
	for _, set := range sets {
		if set.Type == entityType {
			return set.NamesCSV()
		}
	}
	return ""
}

// spanEntitySets reads a completed span's records by type, from its enrichment when set and from
// its entity attributes otherwise.
func spanEntitySets(span *schemas.Span) []schemas.EntityAttrSet {
	if e := span.Enrichment; e != nil && len(e.Entities) > 0 {
		return schemas.EntityAttrSets(e.Entities)
	}
	return schemas.EntityAttrSetsFromAttrs(span.Attributes)
}

// entityLabelValue is the value of the entity_<type> label name among sets, and whether name is one.
func entityLabelValue(sets []schemas.EntityAttrSet, name string) (string, bool) {
	entityType, ok := strings.CutPrefix(name, "entity_")
	if !ok {
		return "", false
	}
	return entitySetNames(sets, entityType), true
}
