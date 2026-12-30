package schemas

import "testing"

func TestClaude5Minor(t *testing.T) {
	for _, tt := range []struct {
		model, family string
		want          int
	}{
		{"claude-opus-5", "opus", 0},
		{"claude-opus-5-20260601", "opus", 0},
		{"claude-opus-5@20260601", "opus", 0},
		{"claude-opus-5-1m", "opus", 0},
		{"claude-sonnet-5-64k", "sonnet", 0},
		{"claude-opus-5-v1:0", "opus", 0},
		{"claude-opus-5-6[1m]", "opus", 6},
		{"claude-fable-5-20260401", "fable", 0},
		{"arn:aws:bedrock:us-east-1:1:inference-profile/us.anthropic.claude-opus-5-6-v1:0", "opus", 6},
		{"claude-opus-5-5", "opus", 5},
		{"claude-opus-5.6", "opus", 6},
		{"Claude-Opus-5-6-20261201", "opus", 6},
		{"us.anthropic.claude-opus-5-6-v1:0", "opus", 6},
		{"claude-sonnet-5-6@20261201", "sonnet", 6},
		{"databricks-claude-sonnet-5-10", "sonnet", 10},
		{"claude-opus-4-5", "opus", -1},
		{"claude-opus-4-5-20251101", "opus", -1},
		{"claude-3-5-sonnet", "sonnet", -1},
		{"claude-opus-55", "opus", -1},
		{"claude-sonnet-5-6", "opus", -1},
		{"gpt-5.6", "opus", -1},
		{"", "opus", -1},
	} {
		if got := Claude5Minor(tt.model, tt.family); got != tt.want {
			t.Errorf("Claude5Minor(%q, %q) = %d, want %d", tt.model, tt.family, got, tt.want)
		}
	}
}

func TestDefaultSupportsForcedToolChoice(t *testing.T) {
	for model, want := range map[string]bool{
		"claude-fable-5": true, "claude-fable-5-1": false, "claude-fable-5-2": false, "claude-mythos-5-2": false,
		"claude-mythos-preview": true, "claude-opus-5": true, "claude-opus-5-5": false, "claude-opus-5-6": false,
		"claude-opus-5-7": false, "claude-sonnet-5": true, "claude-sonnet-5-5": false, "claude-sonnet-5-6": false,
		"claude-haiku-5-5": true, "claude-opus-4-5-20251101": true, "gpt-5.6": true,
	} {
		if got := DefaultSupportsForcedToolChoice(model); got != want {
			t.Errorf("DefaultSupportsForcedToolChoice(%q) = %v, want %v", model, got, want)
		}
	}
}
