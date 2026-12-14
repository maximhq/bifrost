package schemas

import (
	"slices"
	"strings"
)

// MetricLabelIn reports whether label is one of names, treating '-' and '_' as the same
// character so "team-id" collides with "team_id".
func MetricLabelIn(names []string, label string) bool {
	normalized := strings.ReplaceAll(label, "-", "_")
	for _, name := range names {
		if name == label || strings.ReplaceAll(name, "-", "_") == normalized {
			return true
		}
	}
	return false
}

// FilterCustomLabels splits configured custom metric labels into the ones to emit and the
// ones ignored because a reserved list already has that name. Names are trimmed; empty
// and repeated names are dropped silently.
func FilterCustomLabels(labels []string, reserved ...[]string) (kept, ignored []string) {
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if label == "" || slices.Contains(kept, label) || slices.Contains(ignored, label) {
			continue
		}
		if slices.ContainsFunc(reserved, func(names []string) bool { return MetricLabelIn(names, label) }) {
			ignored = append(ignored, label)
			continue
		}
		kept = append(kept, label)
	}
	return kept, ignored
}

// ContextDimensions returns the request's x-bf-dim-* dimensions, or nil when absent.
func ContextDimensions(ctx *BifrostContext) map[string]string {
	if ctx == nil {
		return nil
	}
	dims, _ := ctx.Value(BifrostContextKeyDimensions).(map[string]string)
	return dims
}

// CustomLabelValue resolves one custom metric label for a request. The x-bf-dim-*
// dimensions win; otherwise a string stored under a context key of the same name is
// used, which is how a plugin or the Go SDK supplies a value. dims is passed in
// (see ContextDimensions) so a caller resolving several labels loads it once.
// Context keys that hold a caller credential are never read.
func CustomLabelValue(ctx *BifrostContext, dims map[string]string, label string) (string, bool) {
	if v, ok := dims[label]; ok {
		return v, true
	}
	key := BifrostContextKey(label)
	if ctx == nil || key == BifrostContextKeyVirtualKey || key == BifrostContextKeySessionToken || key == BifrostContextKeyExchangeSubjectToken {
		return "", false
	}
	v, ok := ctx.Value(key).(string)
	return v, ok
}
