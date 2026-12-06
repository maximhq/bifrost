package cliproxyapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// UsageWindow is one bounded quota window derived from Bifrost governance state.
type UsageWindow struct {
	ID          string
	Seconds     int64
	UsedPercent float64
	ResetAt     time.Time
}

// APICall rebuilds the three upstream quota probes T3 Code sends through CPA.
// It never forwards an arbitrary URL or a credential to a remote host: the URL
// selects a response shape and the data always comes from the Bifrost virtual key.
func (p *Plugin) APICall(ctx context.Context, req APICallRequest) (APICallResponse, error) {
	if req.AuthIndex == "" {
		return APICallResponse{}, fmt.Errorf("%w: auth_index is required", ErrInvalidRequest)
	}
	if req.Method != "" && !strings.EqualFold(req.Method, "GET") {
		return APICallResponse{}, fmt.Errorf("%w: only quota reads are supported", ErrUnsupportedURL)
	}
	if req.Data != "" {
		return APICallResponse{}, fmt.Errorf("%w: upstream writes are not supported", ErrUnsupportedURL)
	}
	vk, err := p.store.GetVirtualKey(ctx, req.AuthIndex)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return APICallResponse{}, ErrNotFound
		}
		return APICallResponse{}, fmt.Errorf("read virtual key: %w", err)
	}

	target, err := url.Parse(req.URL)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return APICallResponse{}, fmt.Errorf("%w: invalid url", ErrInvalidRequest)
	}
	endpoint := strings.ToLower(strings.TrimSuffix(target.Host, ":443") + target.Path)
	if strings.Contains(endpoint, "rate-limit-reset-credits") {
		return APICallResponse{}, fmt.Errorf("%w: Codex reset credits have no Bifrost equivalent", ErrUnsupportedReset)
	}
	snapshot := usageSnapshot(vk, time.Now())
	var body []byte
	switch {
	case strings.HasSuffix(endpoint, "chatgpt.com/backend-api/wham/usage"):
		body, err = json.Marshal(codexUsageFrom(snapshot))
	case strings.HasSuffix(endpoint, "api.anthropic.com/api/oauth/usage"):
		body, err = json.Marshal(claudeUsageFrom(snapshot))
	case strings.HasSuffix(endpoint, "cli-chat-proxy.grok.com/v1/billing"):
		body, err = json.Marshal(grokUsageFrom(snapshot))
	default:
		return APICallResponse{}, fmt.Errorf("%w: %s", ErrUnsupportedURL, req.URL)
	}
	if err != nil {
		return APICallResponse{}, fmt.Errorf("encode quota response: %w", err)
	}
	return APICallResponse{
		StatusCode: 200,
		Header:     map[string][]string{"Content-Type": {"application/json"}},
		Body:       string(body),
	}, nil
}

type codexUsage struct {
	PlanType  string         `json:"plan_type"`
	RateLimit codexRateLimit `json:"rate_limit"`
}

type codexRateLimit struct {
	PrimaryWindow   *codexWindow `json:"primary_window"`
	SecondaryWindow *codexWindow `json:"secondary_window"`
}

type codexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	ResetAt            int64   `json:"reset_at"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
}

func codexUsageFrom(snapshot UsageSnapshot) codexUsage {
	out := codexUsage{PlanType: "bifrost"}
	windows := snapshot.windowsByDuration()
	if len(windows) == 0 {
		return out
	}
	out.RateLimit.PrimaryWindow = &codexWindow{
		UsedPercent:        windows[0].UsedPercent,
		ResetAt:            windows[0].ResetAt.Unix(),
		LimitWindowSeconds: windows[0].Seconds,
	}
	if len(windows) > 1 {
		longest := windows[len(windows)-1]
		out.RateLimit.SecondaryWindow = &codexWindow{
			UsedPercent:        longest.UsedPercent,
			ResetAt:            longest.ResetAt.Unix(),
			LimitWindowSeconds: longest.Seconds,
		}
	}
	return out
}

type claudeUsage struct {
	FiveHour *claudeWindow `json:"five_hour"`
	SevenDay *claudeWindow `json:"seven_day"`
}

type claudeWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

func claudeUsageFrom(snapshot UsageSnapshot) claudeUsage {
	out := claudeUsage{}
	windows := snapshot.windowsByDuration()
	for _, w := range windows {
		bucket := &claudeWindow{
			Utilization: round(w.UsedPercent / 100),
			ResetsAt:    w.ResetAt.UTC().Format(time.RFC3339),
		}
		switch {
		case w.Seconds <= 5*60*60 && out.FiveHour == nil:
			out.FiveHour = bucket
		case w.Seconds > 5*60*60 && out.SevenDay == nil:
			out.SevenDay = bucket
		}
	}
	return out
}

type grokUsage struct {
	Config grokConfig `json:"config"`
}

type grokConfig struct {
	CreditUsagePercent float64    `json:"creditUsagePercent"`
	CurrentPeriod      grokPeriod `json:"currentPeriod"`
}

type grokPeriod struct {
	Type  string `json:"type"`
	Start string `json:"start"`
	End   string `json:"end"`
}

func grokUsageFrom(snapshot UsageSnapshot) grokUsage {
	windows := snapshot.windowsByDuration()
	out := grokUsage{Config: grokConfig{CurrentPeriod: grokPeriod{Type: "USAGE_PERIOD_TYPE_WEEKLY"}}}
	if len(windows) == 0 {
		return out
	}
	longest := windows[len(windows)-1]
	out.Config.CreditUsagePercent = round(longest.UsedPercent)
	out.Config.CurrentPeriod.End = longest.ResetAt.UTC().Format(time.RFC3339)
	start := longest.ResetAt.Add(-time.Duration(longest.Seconds) * time.Second)
	out.Config.CurrentPeriod.Start = start.UTC().Format(time.RFC3339)
	return out
}

// UsageSnapshot is the normalized view Bifrost governance exposes to the adapter.
type UsageSnapshot struct {
	Windows []UsageWindow
}

func usageSnapshot(vk *tables.TableVirtualKey, now time.Time) UsageSnapshot {
	out := UsageSnapshot{Windows: []UsageWindow{}}
	if vk == nil {
		return out
	}
	seen := make(map[string]struct{})
	add := func(w UsageWindow) {
		if w.ID == "" {
			return
		}
		if _, ok := seen[w.ID]; ok {
			return
		}
		seen[w.ID] = struct{}{}
		out.Windows = append(out.Windows, w)
	}
	for i := range vk.Budgets {
		b := &vk.Budgets[i]
		duration := tableDuration(b.ResetDuration)
		start := b.WindowStart(now)
		if duration <= 0 {
			start = b.LastReset
		}
		add(window(b.ID, b.CurrentUsage, b.EffectiveMaxLimit(), start, duration))
	}
	if rl := vk.RateLimit; rl != nil {
		addLimit(&out, seen, "token", rl.TokenCurrentUsage, rl.TokenMaxLimit, rl.TokenResetDuration, rl.TokenLastReset, now)
		addLimit(&out, seen, "request", rl.RequestCurrentUsage, rl.RequestMaxLimit, rl.RequestResetDuration, rl.RequestLastReset, now)
	}
	for i := range vk.ProviderConfigs {
		pc := &vk.ProviderConfigs[i]
		for j := range pc.Budgets {
			b := &pc.Budgets[j]
			duration := tableDuration(b.ResetDuration)
			start := b.WindowStart(now)
			if duration <= 0 {
				start = b.LastReset
			}
			add(window(pc.Provider+"."+b.ID, b.CurrentUsage, b.EffectiveMaxLimit(), start, duration))
		}
		if rl := pc.RateLimit; rl != nil {
			addLimit(&out, seen, pc.Provider+".token", rl.TokenCurrentUsage, rl.TokenMaxLimit, rl.TokenResetDuration, rl.TokenLastReset, now)
			addLimit(&out, seen, pc.Provider+".request", rl.RequestCurrentUsage, rl.RequestMaxLimit, rl.RequestResetDuration, rl.RequestLastReset, now)
		}
	}
	return out
}

func addLimit(out *UsageSnapshot, seen map[string]struct{}, id string, used int64, max *int64, resetDuration *string, lastReset time.Time, now time.Time) {
	if max == nil || resetDuration == nil {
		return
	}
	if _, ok := seen[id]; ok {
		return
	}
	duration := tableDuration(*resetDuration)
	start := lastReset
	if duration > 0 && !lastReset.IsZero() {
		start = rollingWindowStart(lastReset, duration, now)
	}
	seen[id] = struct{}{}
	out.Windows = append(out.Windows, window(id, float64(used), float64(*max), start, duration))
}

func window(id string, used, max float64, windowStart time.Time, duration time.Duration) UsageWindow {
	usedPercent := 0.0
	if max > 0 {
		usedPercent = round(used / max * 100)
	}
	return UsageWindow{
		ID:          id,
		Seconds:     int64(duration / time.Second),
		UsedPercent: clamp(usedPercent, 0, 100),
		ResetAt:     windowStart.Add(duration),
	}
}

func (s UsageSnapshot) windowsByDuration() []UsageWindow {
	windows := make([]UsageWindow, len(s.Windows))
	copy(windows, s.Windows)
	sort.SliceStable(windows, func(i, j int) bool { return windows[i].Seconds < windows[j].Seconds })
	return windows
}

func tableDuration(value string) time.Duration {
	d, err := tables.ParseDuration(value)
	if err != nil || d < 0 {
		return 0
	}
	return d
}

func rollingWindowStart(anchor time.Time, duration time.Duration, now time.Time) time.Time {
	if !now.After(anchor) || duration <= 0 {
		return anchor
	}
	elapsed := now.Sub(anchor)
	if elapsed < duration {
		return anchor
	}
	return anchor.Add((elapsed / duration) * duration)
}

func clamp(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func round(value float64) float64 {
	return float64(int(value*100+0.5)) / 100
}
