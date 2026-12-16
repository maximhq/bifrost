package freequota

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/sjson"
)

type Guard struct {
	config Config
	ledger *ledger
}

// Open does not infer enrollment from names or credentials. Operators must verify
// the account offer and route all usage in that organization through this ledger.
func Open(c Config) (*Guard, error) {
	c.AllowedKeyIDs = slices.Clone(c.AllowedKeyIDs)
	c.Models = maps.Clone(c.Models)
	l, err := openLedger(c, time.Now)
	if err != nil {
		return nil, err
	}
	return &Guard{config: c, ledger: l}, nil
}
func (g *Guard) Close() error { return g.ledger.Close() }

func (g *Guard) Reserve(ctx context.Context, r schemas.OpenAIQuotaRequest, count schemas.OpenAIInputCounter) ([]byte, schemas.OpenAIQuotaLease, *schemas.BifrostError) {
	refuse := func(code, message string) ([]byte, schemas.OpenAIQuotaLease, *schemas.BifrostError) {
		return nil, nil, schemas.NewFreeOnlyError(code, message)
	}
	chat := r.URL == "https://api.openai.com/v1/chat/completions"
	if r.Method != "POST" || (!chat && r.URL != "https://api.openai.com/v1/responses") {
		return refuse("free_only_endpoint", "unverified upstream endpoint on free-only route")
	}
	if !slices.Contains(g.config.AllowedKeyIDs, r.KeyID) || (r.Organization != "" && r.Organization != g.config.OrganizationID) || (r.Project != "" && r.Project != g.config.ProjectID) {
		return refuse("free_only_identity", "unverified key, organization or project on free-only route")
	}
	root, err := decodeRequest(r.Body)
	if err != nil {
		return refuse("free_only_request", err.Error())
	}
	model, ok := root["model"].(string)
	if !ok {
		return refuse("free_only_model", "explicit model required")
	}
	policy, ok := g.config.Models[model]
	if !ok {
		return refuse("free_only_model", "model is not in the verified complimentary allowlist")
	}
	allowed := responsesFields
	if chat {
		allowed = chatFields
	}
	for field := range root {
		if !strings.Contains(" "+allowed+" ", " "+field+" ") {
			return refuse("free_only_feature", "unverified request parameter: "+field)
		}
	}
	if tier, present := root["service_tier"]; present && tier != "default" && tier != "auto" {
		return refuse("free_only_service_tier", "only standard service tier is permitted")
	}
	if retention, present := root["prompt_cache_retention"]; present && retention != "in_memory" {
		return refuse("free_only_feature", "unverified cache retention policy")
	}
	if n, present := root["n"]; present {
		v, e := integer(n)
		if e != nil || v != 1 {
			return refuse("free_only_feature", "exactly one completion is permitted")
		}
	}
	if include, present := root["include"]; present {
		values, ok := include.([]any)
		if !ok {
			return refuse("free_only_feature", "invalid include list")
		}
		for _, value := range values {
			if value != "reasoning.encrypted_content" {
				return refuse("free_only_feature", "unverified include option")
			}
		}
	}
	// The complimentary-token offer excludes tool use, so no tool definition,
	// tool call or tool result may reach a free-only route.
	if tools, present := root["tools"]; present && tools != nil {
		if a, ok := tools.([]any); !ok || len(a) > 0 {
			return refuse("free_only_feature", "tool use is not covered by complimentary tokens")
		}
	}
	if choice, present := root["tool_choice"]; present && choice != nil && choice != "none" && choice != "auto" {
		return refuse("free_only_feature", "tool use is not covered by complimentary tokens")
	}
	inputField := "input"
	if chat {
		inputField = "messages"
	}
	if err = validateTextInput(root[inputField], !chat); err != nil {
		return refuse("free_only_input", err.Error())
	}
	if effort, present := root["reasoning_effort"]; present && !validEffort(effort) {
		return refuse("free_only_feature", "unverified reasoning effort")
	}
	if reasoning, present := root["reasoning"]; present && reasoning != nil {
		obj, ok := reasoning.(map[string]any)
		if !ok {
			return refuse("free_only_feature", "invalid reasoning configuration")
		}
		for k, v := range obj {
			if k == "effort" {
				if !validEffort(v) {
					return refuse("free_only_feature", "unverified reasoning effort")
				}
			} else if k != "summary" {
				return refuse("free_only_feature", "unverified reasoning option")
			}
		}
	}
	body := slices.Clone(r.Body)
	capField := "max_output_tokens"
	if chat {
		capField = "max_completion_tokens"
	}
	cap := g.config.MaxOutputTokens
	if v, present := root[capField]; present {
		n, e := integer(v)
		if e != nil || n <= 0 {
			return refuse("free_only_output", "a positive integer output limit is required")
		}
		if n < cap {
			cap = n
		}
	}
	if v, present := root["max_tokens"]; present {
		if _, also := root[capField]; also {
			return refuse("free_only_output", "conflicting output limits")
		}
		n, e := integer(v)
		if e != nil || n <= 0 {
			return refuse("free_only_output", "invalid legacy output limit")
		}
		if n < cap {
			cap = n
		}
		body, err = sjson.DeleteBytes(body, "max_tokens")
		if err != nil {
			return refuse("free_only_request", "cannot normalize output limit")
		}
	}
	body, err = sjson.SetBytes(body, capField, cap)
	if err != nil {
		return refuse("free_only_request", "cannot enforce output limit")
	}
	body, err = sjson.SetBytes(body, "service_tier", "default")
	if err != nil {
		return refuse("free_only_request", "cannot enforce standard tier")
	}
	if chat && root["stream"] == true {
		body, err = sjson.SetBytes(body, "stream_options.include_usage", true)
		if err != nil {
			return refuse("free_only_request", "cannot require streaming usage")
		}
	}
	var input int64
	if chat {
		input = policy.ChatInputCeiling
		if input <= 0 {
			return refuse("free_only_input", "Chat requires a verified full input-context ceiling; use Responses for exact preflight counting")
		}
	} else {
		if count == nil {
			return refuse("free_only_count", "authoritative input counting is unavailable")
		}
		input, err = count(ctx, body)
		if err != nil || input <= 0 || input > 100000000 {
			return refuse("free_only_count", "authoritative input counting failed or was invalid")
		}
	}
	a, err := g.ledger.reserve(ctx, policy.Pool, input+cap+g.config.SafetyTokens)
	if err != nil {
		return refuse("free_only_allowance", err.Error())
	}
	return body, a, nil
}

const chatFields = "model messages max_completion_tokens max_tokens n stream stream_options temperature top_p stop seed frequency_penalty presence_penalty logit_bias logprobs top_logprobs tools tool_choice parallel_tool_calls response_format reasoning_effort store metadata user safety_identifier prompt_cache_key prompt_cache_retention service_tier"
const responsesFields = "model input include instructions max_output_tokens stream temperature top_p tools tool_choice parallel_tool_calls text reasoning store metadata user safety_identifier prompt_cache_key prompt_cache_retention service_tier truncation"

func integer(v any) (int64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("not an integer")
	}
	return n.Int64()
}
func validEffort(v any) bool {
	s, ok := v.(string)
	return ok && slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh"}, s)
}

// Multimodal inputs, files, server-side conversation references, hosted tools,
// and opaque compaction items are deliberately outside this initial policy.
func validateTextInput(v any, allowReasoning bool) error {
	switch x := v.(type) {
	case string:
		return nil
	case []any:
		for _, item := range x {
			if err := validateTextInput(item, allowReasoning); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if raw, ok := x["type"]; ok {
			kind, isString := raw.(string)
			if kind == "reasoning" && allowReasoning {
				return validateReasoningInput(x)
			}
			if !isString || !slices.Contains([]string{"message", "input_text", "output_text", "text"}, kind) {
				return fmt.Errorf("tool calls, tool results and non-text input items are not covered by complimentary tokens")
			}
		} else if role, isMessage := x["role"].(string); !isMessage {
			// Responses treats an untyped {"id": ...} as an item_reference to stored,
			// possibly multimodal, server-side state. Only role-bearing messages may omit type.
			return fmt.Errorf("untyped input item must be an explicit message")
		} else if role == "tool" || role == "function" {
			return fmt.Errorf("tool results are not covered by complimentary tokens")
		}
		for k, item := range x {
			if slices.Contains([]string{"image_url", "image", "file", "file_id", "file_data", "audio", "input_audio", "video"}, k) {
				return fmt.Errorf("multimodal input is not supported by free-only")
			}
			if k == "tool_calls" || k == "function_call" {
				return fmt.Errorf("tool calls are not covered by complimentary tokens")
			}
			if k == "content" || k == "output" {
				if item == nil {
					continue
				}
				if err := validateTextInput(item, allowReasoning); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("explicit text input is required")
	}
}

// Stateless Responses histories may replay encrypted reasoning. The authoritative
// counter sees the complete unchanged item; this is not a character estimate.
func validateReasoningInput(item map[string]any) error {
	for key, value := range item {
		switch key {
		case "type", "id", "status", "encrypted_content":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("invalid reasoning input field")
			}
		case "summary", "content":
			entries, ok := value.([]any)
			if !ok {
				return fmt.Errorf("invalid reasoning content")
			}
			for _, entry := range entries {
				text, ok := entry.(map[string]any)
				if !ok {
					return fmt.Errorf("invalid reasoning text")
				}
				if text["type"] != "summary_text" && text["type"] != "reasoning_text" {
					return fmt.Errorf("unverified reasoning content type")
				}
				if _, ok := text["text"].(string); !ok {
					return fmt.Errorf("invalid reasoning text")
				}
				for field := range text {
					if field != "type" && field != "text" {
						return fmt.Errorf("unverified reasoning text field")
					}
				}
			}
		default:
			return fmt.Errorf("unverified reasoning input field")
		}
	}
	// An ID alone is a server-side reference, not a self-contained history item.
	if _, ok := item["summary"]; !ok {
		return fmt.Errorf("reasoning input requires its explicit summary")
	}
	return nil
}
