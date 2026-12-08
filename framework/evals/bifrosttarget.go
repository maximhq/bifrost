package evals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// ModelCallRequest is one model call a test run makes to the model under test.
type ModelCallRequest struct {
	Provider string
	Model    string
	Messages []schemas.ChatMessage
	Params   map[string]any // provider model parameters, in wire form
}

// ModelCallResponse is what the model under test answered.
type ModelCallResponse struct {
	Text      string
	ToolCalls json.RawMessage // the tool calls as a JSON list, in the OpenAI shape; nil when there were none
	Usage     *Usage
	Cost      *float64
}

// ModelCaller calls the model under test. NewBifrostModelCaller adapts the gateway
// client to this shape; tests pass a stub.
type ModelCaller func(ctx context.Context, req ModelCallRequest) (ModelCallResponse, error)

// NewBifrostModelCaller returns a ModelCaller that calls models through the gateway,
// the same way the judge does: through the plugin pipeline, tagged as evaluation
// traffic, and pinned to the eval key the runner placed the job on. A call with no eval
// key is refused, because it would land on a production key.
func NewBifrostModelCaller(chat ChatExecutor, responses ResponsesExecutor, opts BifrostJudgeOptions) ModelCaller {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultJudgeTimeout
	}
	return func(ctx context.Context, req ModelCallRequest) (ModelCallResponse, error) {
		if chat == nil {
			return ModelCallResponse{}, errors.New("no model client is configured")
		}
		keyID := KeyIDFromContext(ctx)
		if keyID == "" {
			return ModelCallResponse{}, fmt.Errorf("%w: a test run's model call must run on an eval key", ErrNoEvalKey)
		}
		chatReq := &schemas.BifrostChatRequest{Provider: schemas.ModelProvider(req.Provider), Model: req.Model, Input: req.Messages, Params: &schemas.ChatParameters{}}
		if len(req.Params) > 0 {
			params, err := decodeChatParams(req.Params, nil)
			if err != nil {
				return ModelCallResponse{}, fmt.Errorf("invalid model parameters: %w", err)
			}
			chatReq.Params = params
		}

		bifrostCtx, cancel := newEvalRequestContext(ctx, keyID, timeout, opts.PrepareContext)
		defer cancel()

		response, bifrostErr := chat(bifrostCtx, chatReq)
		if bifrostErr != nil && responses != nil && shouldRetryOnResponsesAPI(bifrostErr) {
			responsesReq := chatReq.ToResponsesRequest()
			if responsesReq.Params != nil {
				responsesReq.Params.Temperature = nil
			}
			responsesResponse, responsesErr := responses(bifrostCtx, responsesReq)
			if responsesErr != nil {
				return ModelCallResponse{}, errors.New(responsesErr.GetErrorString())
			}
			response, bifrostErr = responsesResponse.ToBifrostChatResponse(), nil
		}
		if bifrostErr != nil {
			return ModelCallResponse{}, errors.New(bifrostErr.GetErrorString())
		}
		if response == nil {
			return ModelCallResponse{}, errors.New("the model returned no response")
		}
		judged := judgeResponseFromChat(response)
		out := ModelCallResponse{Text: judged.Text, Usage: judged.Usage, Cost: judged.Cost}
		for _, choice := range response.Choices {
			if choice.ChatNonStreamResponseChoice == nil || choice.Message == nil || choice.Message.ChatAssistantMessage == nil {
				continue
			}
			if calls := choice.Message.ChatAssistantMessage.ToolCalls; len(calls) > 0 {
				data, err := providerUtils.MarshalSorted(calls)
				if err != nil {
					return ModelCallResponse{}, fmt.Errorf("the model's tool calls could not be encoded: %w", err)
				}
				out.ToolCalls = data
				break
			}
		}
		return out, nil
	}
}

// chatParamKeys are the wire keys ChatParameters decodes itself: its own fields and the
// flat reasoning_* shorthands it folds into Reasoning.
var chatParamKeys = func() map[string]struct{} {
	keys := map[string]struct{}{"reasoning_effort": {}, "reasoning_max_tokens": {}, "reasoning_display": {}}
	kind := reflect.TypeOf(schemas.ChatParameters{})
	for i := 0; i < kind.NumField(); i++ {
		name, _, _ := strings.Cut(kind.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys[name] = struct{}{}
		}
	}
	return keys
}()

// decodeChatParams turns model parameters in wire form into chat parameters, the way
// the chat completions endpoint reads a request: a key ChatParameters does not declare
// goes in ExtraParams, and the legacy max_tokens fills max_completion_tokens when that
// is unset. data is params already encoded, or nil to encode them here. Each call
// returns parameters of its own.
func decodeChatParams(params map[string]any, data []byte) (*schemas.ChatParameters, error) {
	if len(data) == 0 {
		var err error
		if data, err = providerUtils.MarshalSorted(params); err != nil {
			return nil, err
		}
	}
	out := &schemas.ChatParameters{}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, err
	}
	for key, value := range params {
		if _, known := chatParamKeys[key]; known {
			continue
		}
		if key == "max_tokens" {
			if out.MaxCompletionTokens == nil {
				if tokens, ok := wholeNumber(value); ok {
					out.MaxCompletionTokens = &tokens
				}
			}
			continue
		}
		if out.ExtraParams == nil {
			out.ExtraParams = make(map[string]any)
		}
		out.ExtraParams[key] = value
	}
	return out, nil
}

// wholeNumber reads a token count from a decoded JSON value.
func wholeNumber(value any) (int, bool) {
	switch number := value.(type) {
	case int:
		return number, true
	case int64:
		return int(number), true
	case float64:
		return int(number), true
	case json.Number:
		n, err := number.Int64()
		return int(n), err == nil
	}
	return 0, false
}
