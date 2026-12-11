package bifrost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/internal/memtest"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// newEncryptedReasoningRequest builds a Responses request whose input replays a
// reasoning item carrying encrypted_content, the shape a coding CLI sends back on
// every follow-up turn.
func newEncryptedReasoningRequest(encrypted string) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-5.6-sol",
			Input: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{
						ContentStr: schemas.Ptr("run the tests"),
					},
				},
				{
					ID:   schemas.Ptr("rs_067d4968"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{
							{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "planning the run"},
						},
						EncryptedContent: schemas.Ptr(encrypted),
					},
				},
			},
		},
	}
}

// newEncryptedReasoningCompactionRequest builds the /v1/responses/compact counterpart
// of newEncryptedReasoningRequest. Codex sends its remote compaction over this shape,
// replaying the same reasoning items the Responses turns carried.
func newEncryptedReasoningCompactionRequest(encrypted string) *schemas.BifrostRequest {
	responses := newEncryptedReasoningRequest(encrypted).ResponsesRequest
	return &schemas.BifrostRequest{
		RequestType: schemas.CompactionRequest,
		CompactionRequest: &schemas.BifrostCompactionRequest{
			Provider: schemas.OpenAI,
			Model:    responses.Model,
			Input:    responses.Input,
		},
	}
}

func encryptedContentError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("invalid_request_error"),
			Code:    schemas.Ptr("invalid_encrypted_content"),
			Message: "The encrypted content for item rs_067d4968 could not be verified. Reason: Encrypted content could not be decrypted or parsed.",
		},
	}
}

func bedrockReasoningModelMismatchError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("invalid_request_error"),
			Code:    schemas.Ptr("validation_error"),
			Message: "encrypted reasoning was created for a different account or model",
		},
	}
}

// TestExecuteRequestWithRetries_StripsEncryptedContentAndRetries pins the fail-soft
// path for reasoning items the target upstream cannot decrypt (a different org, key,
// tenancy, or provider minted them). The retry must happen even at the default
// MaxRetries of 0, since this is not a transient failure the retry budget covers.
func TestExecuteRequestWithRetries_StripsEncryptedContentAndRetries(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext.eyJlbmRwb2ludF9zbHVnIjoieCJ9")

	callCount := 0
	var secondAttemptInput []schemas.ResponsesMessage
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", encryptedContentError()
		}
		secondAttemptInput = req.ResponsesRequest.Input
		return "success", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
	}
	if len(secondAttemptInput) != 2 {
		t.Fatalf("expected both input items to survive the strip, got %d", len(secondAttemptInput))
	}
	reasoning := secondAttemptInput[1].ResponsesReasoning
	if reasoning == nil {
		t.Fatal("expected the reasoning item to survive with its summary")
	}
	if reasoning.EncryptedContent != nil {
		t.Errorf("expected encrypted_content to be stripped, got %q", *reasoning.EncryptedContent)
	}
	if len(reasoning.Summary) != 1 || reasoning.Summary[0].Text != "planning the run" {
		t.Errorf("expected the summary to be preserved, got %+v", reasoning.Summary)
	}
	if secondAttemptInput[1].ID != nil {
		t.Errorf("expected the reasoning item id to be cleared with its ciphertext, got %q", *secondAttemptInput[1].ID)
	}
}

// TestExecuteRequestWithRetries_HealsOnEveryProviderRejection runs the whole fail-soft
// loop once per provider that can refuse a replayed payload, with the refusal that
// provider actually returns.
//
// TestIsEncryptedReasoningRejection covers the predicate in isolation; this covers the
// consequence. The two are worth keeping apart: a predicate that answers correctly is
// only useful if the retry it gates reaches the upstream with the payload rewritten,
// and the fail-soft's whole purpose is that the second attempt succeeds where the first
// could not. Every case asserts both -- two attempts, and encrypted_content gone from
// the second one.
func TestExecuteRequestWithRetries_HealsOnEveryProviderRejection(t *testing.T) {
	rejections := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		err      *schemas.BifrostError
	}{
		{
			name:     "openai",
			provider: schemas.OpenAI,
			model:    "gpt-5.6-sol",
			err:      encryptedContentError(),
		},
		{
			name:     "anthropic",
			provider: schemas.Anthropic,
			model:    "claude-haiku-4-5-20251001",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.1.content.0: Invalid `data` in `redacted_thinking` block",
				},
			},
		},
		{
			name:     "bedrock",
			provider: schemas.Bedrock,
			model:    "global.anthropic.claude-haiku-4-5-20251001-v1:0",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("ValidationException"),
					Message: "The signature in the reasoningContent block at messages.1.content.0 is invalid",
				},
			},
		},
		{
			name:     "vertex",
			provider: schemas.Vertex,
			model:    "claude-opus-4-8",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Message: "Publisher Model error: messages.1.content.0: Invalid `data` in `redacted_thinking` block",
				},
			},
		},
		{
			name:     "bedrock runtime model switch",
			provider: schemas.Bedrock,
			model:    "us.openai.gpt-5.6-terra",
			err:      bedrockReasoningModelMismatchError(),
		},
		{
			// Bedrock Mantle serves OpenAI-family models over an OpenAI-compatible
			// /v1/responses surface, so a fallback from Azure to Mantle replays an
			// Azure-minted encrypted_content at an upstream that mints its own
			// `rsn_`/`smry_`-prefixed tokens. Mantle refuses on the prefix, before
			// it ever tries to decrypt, and names neither the wire field nor any of
			// the vocabulary the other providers use.
			name:     "bedrock mantle",
			provider: schemas.BedrockMantle,
			model:    "gpt-5.6-sol",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "encrypted content missing recognized prefix (expected `rsn_` or `smry_`)",
				},
			},
		},
		{
			// A non-Anthropic Bedrock model reached mid-conversation: it never mints a
			// reasoningContent signature, so it rejects the one the previous model left
			// behind instead of failing to verify it.
			name:     "bedrock non-anthropic model",
			provider: schemas.Bedrock,
			model:    "moonshotai.kimi-k2.5",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("ValidationException"),
					Message: "This model doesn't support the reasoningContent.reasoningText.signature field. Remove reasoningContent.reasoningText.signature and try again.",
				},
			},
		},
		{
			name:     "gemini",
			provider: schemas.Gemini,
			model:    "gemini-2.5-flash",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("INVALID_ARGUMENT"),
					Message: "Unable to submit request because thought_signature is invalid.",
				},
			},
		},
	}

	for _, rejection := range rejections {
		t.Run(rejection.name, func(t *testing.T) {
			config := createTestConfig(0, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			logger := NewDefaultLogger(schemas.LogLevelError)

			req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext")
			req.ResponsesRequest.Provider = rejection.provider
			req.ResponsesRequest.Model = rejection.model

			// On Anthropic the reasoning item is removed rather than emptied, so the
			// replayed turn comes back one item shorter. The extra pair gives the
			// Anthropic-family cases a second reasoning item to account for, which is
			// what a replayed agent loop looks like.
			wantItems := 2
			if dropsWholeReasoningBlocks(nil, rejection.model) {
				req.ResponsesRequest.Input = append(req.ResponsesRequest.Input,
					schemas.ResponsesMessage{
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						Status: schemas.Ptr("completed"),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("toolu_1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr("done"),
							},
						},
					},
					schemas.ResponsesMessage{
						ID:   schemas.Ptr("rs_latest"),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
						ResponsesReasoning: &schemas.ResponsesReasoning{
							Summary:          []schemas.ResponsesReasoningSummary{},
							EncryptedContent: schemas.Ptr("PROTECTED_PAYLOAD"),
						},
					},
				)
				// Both reasoning items go; the user turn and the tool result stay.
				wantItems = 2
			}

			callCount := 0
			var secondAttemptInput []schemas.ResponsesMessage
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				callCount++
				if callCount == 1 {
					return "", rejection.err
				}
				secondAttemptInput = req.ResponsesRequest.Input
				return "success", nil
			}

			result, err := executeRequestWithRetries(ctx, config, handler, nil,
				schemas.ResponsesRequest, rejection.provider, rejection.model, req, logger)

			if err != nil {
				t.Fatalf("expected the stripped retry to succeed, got %v", err)
			}
			if result != "success" {
				t.Fatalf("expected 'success', got %q", result)
			}
			if callCount != 2 {
				t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
			}
			if len(secondAttemptInput) != wantItems {
				t.Fatalf("expected %d items after the strip, got %d", wantItems, len(secondAttemptInput))
			}
			for i, item := range secondAttemptInput {
				if item.ResponsesReasoning != nil && item.ResponsesReasoning.EncryptedContent != nil {
					t.Errorf("item %d still carries encrypted_content %q", i, *item.ResponsesReasoning.EncryptedContent)
				}
			}
			if dropsWholeReasoningBlocks(nil, rejection.model) {
				for i, item := range secondAttemptInput {
					if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning {
						t.Errorf("item %d: Anthropic must receive no replayed reasoning item at all", i)
					}
				}
			} else if secondAttemptInput[1].ResponsesReasoning == nil {
				t.Error("expected the OpenAI reasoning item to survive with its summary")
			}
		})
	}
}

// TestExecuteRequestWithRetries_EncryptedContentStripRetriesOnce ensures the extra
// attempt is granted exactly once, so an upstream that keeps rejecting cannot drive
// an unbounded retry loop.
func TestExecuteRequestWithRetries_EncryptedContentStripRetriesOnce(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("gAAAAABciphertext")

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		return "", encryptedContentError()
	}

	_, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger)

	if err == nil {
		t.Fatal("expected the upstream error to be returned after the stripped retry also failed")
	}
	if callCount != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", callCount)
	}
}

// TestExecuteRequestWithRetries_FailSoftRetrySkipsBackoff pins the no-backoff half of the
// fail-soft contract. Backoff exists to let a transient upstream condition clear, but an
// encrypted-reasoning rejection is deterministic: the same ciphertext will be refused for
// as long as the identity that minted it stays unavailable. Waiting buys nothing and adds
// latency to a turn the user is watching, so the stripped retry is issued immediately.
//
// Asserted on wall time because the retry path calls time.Sleep directly, with no
// injectable clock. The margin is deliberately wide (3s configured, 1s bound) so this
// cannot flake on a loaded machine while still failing loudly if the sleep returns.
// TestExecuteRequestWithRetries_OrdinaryRetryPaysBackoff is the negative control: without
// it, this test would also pass if the backoff configuration were ignored entirely.
func TestExecuteRequestWithRetries_FailSoftRetrySkipsBackoff(t *testing.T) {
	config := createTestConfig(0, 3*time.Second, 3*time.Second)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext")

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", encryptedContentError()
		}
		return "success", nil
	}

	start := time.Now()
	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
	}
	if elapsed > time.Second {
		t.Fatalf("fail-soft retry must skip the %s backoff, but the call took %s",
			config.NetworkConfig.RetryBackoffInitial, elapsed)
	}
}

// TestExecuteRequestWithRetries_OrdinaryRetryPaysBackoff is the negative control for
// TestExecuteRequestWithRetries_FailSoftRetrySkipsBackoff. An ordinary retryable failure
// is exactly the transient case backoff is for, so it must still sleep -- which is what
// makes the fail-soft test's fast completion meaningful rather than a config that never
// took effect.
func TestExecuteRequestWithRetries_OrdinaryRetryPaysBackoff(t *testing.T) {
	config := createTestConfig(1, 300*time.Millisecond, 300*time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext")

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", &schemas.BifrostError{
				StatusCode: schemas.Ptr(500),
				Error:      &schemas.ErrorField{Message: "upstream unavailable"},
			}
		}
		return "success", nil
	}

	start := time.Now()
	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected the retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts, got %d", callCount)
	}
	// calculateBackoff jitters by [0.8, 1.2), so the shortest legal sleep for the
	// configured 300ms is 240ms. The floor must sit below that: this is a negative
	// control proving backoff was paid at all (vs the fail-soft test's ~0ms), so it
	// only needs to separate "slept" from "did not sleep", and a floor at or above
	// 240ms fails a correctly-paid backoff on roughly one run in eight.
	if elapsed < 200*time.Millisecond {
		t.Fatalf("an ordinary retryable failure must still back off (configured %s), took %s",
			config.NetworkConfig.RetryBackoffInitial, elapsed)
	}
}

// TestExecuteRequestWithRetries_FailSoftAttemptCountsTowardRotationAccounting pins the
// interaction between the fail-soft extra attempt and the attempt trail's rotation
// bookkeeping. The rotation candidate is only recorded while another iteration can still
// run, and the fail-soft strip widens the loop bound by extraAttempts -- so an attempt at
// the old MaxRetries boundary is no longer terminal and its per-key failure really can
// trigger a rotation that the trail must report.
//
// Timeline with MaxRetries=1: attempt 0 is an encrypted-content rejection (fail soft,
// same key, extraAttempts becomes 1), attempt 1 is a 429 on key-a, attempt 2 runs on
// key-b and succeeds. Attempt 1 is therefore what triggered the rotation.
func TestExecuteRequestWithRetries_FailSoftAttemptCountsTowardRotationAccounting(t *testing.T) {
	config := createTestConfig(1, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext")

	keyA := schemas.Key{ID: "key-a", Name: "key-a", Value: schemas.SecretVar{Val: "a"}}
	keyB := schemas.Key{ID: "key-b", Name: "key-b", Value: schemas.SecretVar{Val: "b"}}
	keyProvider := func(usedKeyIDs, deadKeyIDs map[string]bool) (schemas.Key, error) {
		if usedKeyIDs["key-a"] || deadKeyIDs["key-a"] {
			return keyB, nil
		}
		return keyA, nil
	}

	callCount := 0
	var keysSeen []string
	handler := func(key schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		keysSeen = append(keysSeen, key.ID)
		switch callCount {
		case 1:
			return "", encryptedContentError()
		case 2:
			return "", &schemas.BifrostError{
				StatusCode: schemas.Ptr(429),
				Error:      &schemas.ErrorField{Message: "rate limited"},
			}
		default:
			return "success", nil
		}
	}

	result, err := executeRequestWithRetries(ctx, config, handler, keyProvider,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger)

	if err != nil {
		t.Fatalf("expected the rotated attempt to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 3 {
		t.Fatalf("expected 3 attempts (rejection, 429, rotated success), got %d (keys %v)", callCount, keysSeen)
	}
	if len(keysSeen) != 3 || keysSeen[2] != "key-b" {
		t.Fatalf("expected the final attempt to run on the rotated key, got %v", keysSeen)
	}

	trail, ok := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	if !ok {
		t.Fatal("expected an attempt trail in context")
	}
	if len(trail) < 2 {
		t.Fatalf("expected at least 2 recorded attempts, got %d: %+v", len(trail), trail)
	}
	// The 429 on key-a is what forced key selection onto key-b.
	rotating := trail[1]
	if rotating.KeyID != "key-a" {
		t.Fatalf("expected the second recorded attempt to be on key-a, got %+v", trail)
	}
	if !rotating.TriggeredRotation {
		t.Fatalf("expected the per-key failure that preceded the rotation to be marked TriggeredRotation, got %+v", trail)
	}
}

// TestExecuteRequestWithRetries_NoStripWhenNothingEncrypted keeps an unrelated 400
// terminal: with no encrypted_content to remove there is nothing to fail soft on,
// so the request must not burn a second upstream call.
func TestExecuteRequestWithRetries_NoStripWhenNothingEncrypted(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newEncryptedReasoningRequest("ciphertext")
	req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil

	callCount := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		return "", encryptedContentError()
	}

	if _, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, logger); err == nil {
		t.Fatal("expected the upstream error to be returned")
	}
	if callCount != 1 {
		t.Fatalf("expected a single attempt when there is nothing to strip, got %d", callCount)
	}
}

func TestStripResponsesEncryptedContent(t *testing.T) {
	t.Run("drops a reasoning item left empty by the strip", func(t *testing.T) {
		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.Input[1].ResponsesReasoning.Summary = nil

		if !stripResponsesEncryptedContent(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		if len(req.ResponsesRequest.Input) != 1 {
			t.Fatalf("expected the now-empty reasoning item to be dropped, got %d items", len(req.ResponsesRequest.Input))
		}
	})

	// Compaction is the one shape that resolves a replayed reasoning id server-side.
	// The id was issued by the identity that minted the encrypted_content this upstream
	// just refused, so /v1/responses/compact answers a stripped retry that still carries
	// it with 404 "Items are not persisted when `store` is set to false" -- a second
	// upstream call spent to earn a different error. Summary and content stay: those are
	// the client's own bytes, not the upstream's handle.
	//
	// TestExecuteRequestWithRetries_StripsEncryptedContentAndRetries pins the opposite
	// for /v1/responses, which accepts an inline item id it never issued and where the
	// id still links the item to the turn that produced it.
	t.Run("drops the item id from a surviving compaction reasoning item", func(t *testing.T) {
		req := newEncryptedReasoningCompactionRequest("ciphertext")

		if !stripResponsesEncryptedContent(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		if len(req.CompactionRequest.Input) != 2 {
			t.Fatalf("expected the summarised reasoning item to survive, got %d items", len(req.CompactionRequest.Input))
		}
		if req.CompactionRequest.Input[1].ID != nil {
			t.Errorf("expected the foreign item id to be dropped, got %q", *req.CompactionRequest.Input[1].ID)
		}
		if len(req.CompactionRequest.Input[1].ResponsesReasoning.Summary) != 1 {
			t.Error("expected the summary to survive alongside the dropped id")
		}
	})

	t.Run("drops the item id from a surviving raw compaction reasoning item", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningCompactionRequest("ciphertext")
		req.CompactionRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"message","id":"msg_1","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"cipher"}` +
			`]}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw body to be rewritten")
		}

		body := string(req.CompactionRequest.RawRequestBody)
		if strings.Contains(body, `"rs_1"`) {
			t.Errorf("expected the foreign item id to be dropped, got %s", body)
		}
		if !strings.Contains(body, `"summary_text"`) {
			t.Errorf("expected the summary to survive alongside the dropped id, got %s", body)
		}
		if strings.Contains(body, `"msg_1"`) {
			t.Errorf("expected message ids to be cleared with the reasoning they pair with, got %s", body)
		}
	})

	t.Run("drops the item id from a surviving raw responses reasoning item", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"cipher"}` +
			`]}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw body to be rewritten")
		}
		if body := string(req.ResponsesRequest.RawRequestBody); strings.Contains(body, `"rs_1"`) {
			t.Errorf("expected the item id to be dropped on the responses shape, got %s", body)
		}
	})

	// Kept ids earn 400 "without its required 'reasoning' item" or 404 "Item with id 'rs_..' not found".
	t.Run("clears the item ids paired with stripped reasoning and keeps call ids", func(t *testing.T) {
		input := []schemas.ResponsesMessage{
			{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("order status?")}},
			{ID: new("rs_A"), Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new("cipher-a")}},
			{ID: new("fc_A"), Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_A"), Name: new("lookup"), Arguments: new("{}")}},
			{Type: new(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_A"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("shipped")}}},
			{ID: new("rs_B"), Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "answer from the lookup"}}, EncryptedContent: new("cipher-b")}},
			{ID: new("msg_B"), Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant), Content: &schemas.ResponsesMessageContent{ContentStr: new("it shipped")}},
			{ID: new("fs_B"), Type: new(schemas.ResponsesMessageTypeFileSearchCall)},
			{ID: new("rs_ref"), Type: new(schemas.ResponsesMessageTypeItemReference)},
			{ID: new("rs_C"), Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}},
			{ID: new("rs_D"), Type: new(schemas.ResponsesMessageTypeReasoning)},
		}
		req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Azure, Model: "gpt-6-luna", Input: input}}

		if !stripResponsesEncryptedContent(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		got := req.ResponsesRequest.Input
		if len(got) != 9 {
			t.Fatalf("expected only the summary-less reasoning item to be dropped, got %d items", len(got))
		}
		for i, wantID := range []string{"", "", "", "", "", "fs_B", "rs_ref", "rs_C", "rs_D"} {
			gotID := ""
			if got[i].ID != nil {
				gotID = *got[i].ID
			}
			if gotID != wantID {
				t.Errorf("item %d (%s): id = %q, want %q", i, responsesItemType(&got[i]), gotID, wantID)
			}
		}
		if *got[1].ResponsesToolMessage.CallID != "call_A" || *got[2].ResponsesToolMessage.CallID != "call_A" {
			t.Error("expected the call and its output to keep their shared call_id")
		}
		if got[3].ResponsesReasoning == nil || len(got[3].ResponsesReasoning.Summary) != 1 || got[3].ResponsesReasoning.EncryptedContent != nil {
			t.Errorf("expected the summarised reasoning to survive without ciphertext, got %+v", got[3].ResponsesReasoning)
		}
		if *input[2].ID != "fc_A" || *input[5].ID != "msg_B" {
			t.Error("the caller's input was mutated in place")
		}
	})

	t.Run("clears the paired item ids on the raw passthrough body", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-6-luna","input":[` +
			`{"role":"user","content":"order status?"},` +
			`{"type":"reasoning","id":"rs_A","summary":[],"encrypted_content":"cipher-a"},` +
			`{"type":"function_call","id":"fc_A","call_id":"call_A","name":"lookup","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"call_A","output":"shipped"},` +
			`{"type":"reasoning","id":"rs_B","summary":[{"type":"summary_text","text":"answer"}],"encrypted_content":"cipher-b"},` +
			`{"type":"message","id":"msg_B","role":"assistant","content":"it shipped"},` +
			`{"type":"file_search_call","id":"fs_B","status":"completed","queries":["x"]},` +
			`{"type":"item_reference","id":"rs_ref"},` +
			`{"type":"reasoning","id":"rs_C","summary":[]},` +
			`{"type":"reasoning","id":"rs_D"}` +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw body to be rewritten")
		}
		body := string(req.ResponsesRequest.RawRequestBody)
		for _, gone := range []string{"rs_A", "fc_A", "rs_B", "msg_B", "encrypted_content"} {
			if strings.Contains(body, gone) {
				t.Errorf("expected %s to be gone, got %s", gone, body)
			}
		}
		for _, kept := range []string{`"id":"fs_B"`, `"id":"rs_ref"`, `"id":"rs_C"`, `"id":"rs_D"`, `"summary_text"`} {
			if !strings.Contains(body, kept) {
				t.Errorf("expected %s to survive, got %s", kept, body)
			}
		}
		if strings.Count(body, `"call_id":"call_A"`) != 2 {
			t.Errorf("expected the call and its output to keep their shared call_id, got %s", body)
		}
	})

	// Only OpenAI's Responses API pairs item ids with reasoning; Anthropic builds server_tool_use and mcp_tool_use ids from them.
	t.Run("clears item ids only on a retry to the OpenAI Responses API", func(t *testing.T) {
		targets := []struct {
			name     string
			provider schemas.ModelProvider
			base     schemas.ModelProvider
			model    string
			clears   bool
		}{
			{name: "openai", provider: schemas.OpenAI, model: "gpt-5.6-sol", clears: true},
			{name: "azure openai model", provider: schemas.Azure, model: "gpt-6-luna", clears: true},
			{name: "custom provider on openai", provider: "my-openai", base: schemas.OpenAI, model: "gpt-5.6-sol", clears: true},
			{name: "anthropic", provider: schemas.Anthropic, model: "claude-haiku-4-5", clears: false},
			{name: "azure claude model", provider: schemas.Azure, model: "claude-opus-4-7", clears: false},
			{name: "vertex claude model", provider: schemas.Vertex, model: "claude-sonnet-4-6", clears: false},
			{name: "bedrock mantle", provider: schemas.BedrockMantle, model: "openai.gpt-6-luna", clears: false},
			{name: "gemini", provider: schemas.Gemini, model: "gemini-3.7-flash", clears: false},
		}
		for _, target := range targets {
			t.Run(target.name, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if target.base != "" {
					ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, target.base)
				}
				input := []schemas.ResponsesMessage{
					{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("search the order")}},
					{ID: new("rs_A"), Type: new(schemas.ResponsesMessageTypeReasoning), ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: new("cipher-a")}},
					{ID: new("ws_A"), Type: new(schemas.ResponsesMessageTypeWebSearchCall)},
					{ID: new("mcp_A"), Type: new(schemas.ResponsesMessageTypeMCPCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{Name: new("lookup"), Arguments: new("{}")}},
					{ID: new("msg_A"), Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant), Content: &schemas.ResponsesMessageContent{ContentStr: new("found it")}},
				}
				req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: target.provider, Model: target.model, Input: input}}

				if !stripResponsesEncryptedContent(ctx, req) {
					t.Fatal("expected the strip to report a change")
				}
				got := req.ResponsesRequest.Input
				if len(got) != 4 {
					t.Fatalf("expected only the summary-less reasoning item to be dropped, got %d items", len(got))
				}
				for i, id := range []string{"ws_A", "mcp_A", "msg_A"} {
					item := got[i+1]
					if kept := item.ID != nil && *item.ID == id; kept == target.clears {
						t.Errorf("%s: id kept = %v, want %v", id, kept, !target.clears)
					}
				}
			})
		}
	})

	t.Run("keeps item ids on a raw passthrough retry to a provider outside the OpenAI Responses API", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.Provider = schemas.Anthropic
		req.ResponsesRequest.Model = "claude-haiku-4-5"
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"claude-haiku-4-5","input":[` +
			`{"role":"user","content":"search the order"},` +
			`{"type":"reasoning","id":"rs_A","summary":[],"encrypted_content":"cipher-a"},` +
			`{"type":"web_search_call","id":"ws_A","status":"completed"},` +
			`{"type":"mcp_call","id":"mcp_A","name":"lookup","arguments":"{}"},` +
			`{"type":"message","id":"msg_A","role":"assistant","content":"found it"}` +
			`]}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw body to be rewritten")
		}
		body := string(req.ResponsesRequest.RawRequestBody)
		if strings.Contains(body, "rs_A") || strings.Contains(body, "encrypted_content") {
			t.Errorf("expected the reasoning item to be dropped, got %s", body)
		}
		for _, kept := range []string{`"id":"ws_A"`, `"id":"mcp_A"`, `"id":"msg_A"`} {
			if !strings.Contains(body, kept) {
				t.Errorf("expected %s to survive, got %s", kept, body)
			}
		}
	})

	t.Run("does not mutate the caller's reasoning struct", func(t *testing.T) {
		req := newEncryptedReasoningRequest("ciphertext")
		original := req.ResponsesRequest.Input[1].ResponsesReasoning

		stripResponsesEncryptedContent(nil, req)

		if original.EncryptedContent == nil || *original.EncryptedContent != "ciphertext" {
			t.Error("expected the original reasoning struct to be left untouched")
		}
	})

	t.Run("reports no change when there is nothing to strip", func(t *testing.T) {
		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil

		if stripResponsesEncryptedContent(nil, req) {
			t.Error("expected no change to be reported")
		}
	})

	// Codex's remote compaction replays the same reasoning items over
	// /v1/responses/compact, which Bifrost models as its own request shape. The
	// upstream rejects an unverifiable payload there exactly as it does on a normal
	// turn, so the strip has to reach it or the 400 is handed straight to the client.
	t.Run("strips a compaction request", func(t *testing.T) {
		req := newEncryptedReasoningCompactionRequest("ciphertext")

		if !stripResponsesEncryptedContent(nil, req) {
			t.Fatal("expected the strip to report a change on a compaction request")
		}
		if len(req.CompactionRequest.Input) != 2 {
			t.Fatalf("expected the summarised reasoning item to survive, got %d items", len(req.CompactionRequest.Input))
		}
		if req.CompactionRequest.Input[1].ResponsesReasoning.EncryptedContent != nil {
			t.Error("expected encrypted_content to be cleared on the compaction input")
		}
	})

	t.Run("rewrites a compaction raw body under passthrough", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningCompactionRequest("ciphertext")
		req.CompactionRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"cipher"}` +
			`]}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the compaction raw body to be rewritten")
		}
		if body := string(req.CompactionRequest.RawRequestBody); strings.Contains(body, "encrypted_content") {
			t.Errorf("expected encrypted_content to be gone, got %s", body)
		}
	})

	t.Run("ignores non-responses requests", func(t *testing.T) {
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}
		if stripResponsesEncryptedContent(nil, req) {
			t.Error("expected no change for a chat request")
		}
		if stripResponsesEncryptedContent(nil, nil) {
			t.Error("expected no change for a nil request")
		}
	})

	t.Run("rewrites the raw body under passthrough", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"cipher","unmodeled_field":7},` +
			`{"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":"cipher"}` +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw body to be rewritten")
		}

		body := string(req.ResponsesRequest.RawRequestBody)
		if strings.Contains(body, "encrypted_content") {
			t.Errorf("expected encrypted_content to be gone, got %s", body)
		}
		if strings.Contains(body, `"rs_2"`) {
			t.Errorf("expected the summary-less reasoning item to be dropped, got %s", body)
		}
		if !strings.Contains(body, `"unmodeled_field":7`) {
			t.Errorf("expected fields Bifrost does not model to survive, got %s", body)
		}
		if !strings.Contains(body, `"store":false`) || !strings.Contains(body, `"run the tests"`) {
			t.Errorf("expected the rest of the body to be untouched, got %s", body)
		}
	})

	t.Run("declines large payload mode", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)

		req := newEncryptedReasoningRequest("ciphertext")
		if stripResponsesEncryptedContent(ctx, req) {
			t.Error("expected no change to be claimed when the body streams past core unparsed")
		}
		if req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent == nil {
			t.Error("expected the typed input to be left alone in large payload mode")
		}
	})
}

func TestIsEncryptedReasoningRejection_BedrockModelSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		want          bool
	}{
		{"exact refusal", "encrypted reasoning was created for a different account or model", 400, true},
		{"wrapped mixed case", "Bedrock: Encrypted Reasoning Was Created For A Different Account Or Model.", 400, true},
		{"server error", "encrypted reasoning was created for a different account or model", 500, false},
		{"auth error", "encrypted reasoning was created for a different account or model", 403, false},
		{"unrelated validation", "invalid max_output_tokens", 400, false},
		{"different resource", "resource was created for a different account or model", 400, false},
		{"reasoning field only", "encrypted reasoning is required", 400, false},
		{"reasoning validation", "invalid encrypted reasoning length", 400, false},
		{"modified block exclusion", "encrypted reasoning was created for a different account or model; thinking blocks cannot be modified", 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := bedrockReasoningModelMismatchError()
			err.Error.Message = tc.message
			err.StatusCode = &tc.status
			if got := isEncryptedReasoningRejection(err); got != tc.want {
				t.Fatalf("isEncryptedReasoningRejection() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Exercise the real Bedrock runtime route and OpenAI error parser, including an HTTP
// rejection before SSE starts. Capturing both bodies proves recovery changes the wire
// payload without changing the model, credential, or ordinary conversation history.
func TestBedrockResponsesModelSwitchRecovery(t *testing.T) {
	const model = "us.openai.gpt-5.6-terra"
	const refusal = `{"error":{"type":"invalid_request_error","code":"validation_error","message":"encrypted reasoning was created for a different account or model"}}`
	for _, streaming := range []bool{false, true} {
		mode := "unary"
		if streaming {
			mode = "streaming"
		}
		for _, tc := range []struct {
			name          string
			encrypted     bool
			keepRejecting bool
			wantAttempts  int
		}{
			{"heals", true, false, 2},
			{"second rejection stops", true, true, 2},
			{"nothing to strip", false, true, 1},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				recorder := &recordingServer{}
				upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					attempt := recorder.record(string(body))
					if r.URL.Path != "/openai/v1/responses" || r.Method != http.MethodPost {
						t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
					}
					if r.Header.Get("Authorization") != "Bearer bedrock-test-key" {
						t.Error("runtime request did not use the expected credential")
					}
					if attempt == 1 || tc.keepRejecting {
						writeJSON(w, http.StatusBadRequest, refusal)
						return
					}
					if streaming {
						sseHandler(
							`{"type":"response.output_text.delta","sequence_number":0,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"tests pass"}`,
							`{"type":"response.completed","sequence_number":1,"response":`+successBody+`}`,
						)(w, r)
					} else {
						writeJSON(w, http.StatusOK, successBody)
					}
				}))
				defer upstream.Close()

				account := NewMockAccount()
				account.AddProvider(schemas.Bedrock, 1, 1)
				account.configs[schemas.Bedrock].NetworkConfig.MaxRetries = 0
				account.configs[schemas.Bedrock].NetworkConfig.InsecureSkipVerify = true
				account.SetKeysForProvider(schemas.Bedrock, []schemas.Key{{
					ID: "bedrock-key", Value: *schemas.NewSecretVar("bedrock-test-key"),
					Models: schemas.WhiteList{"*"}, Weight: 100, UseOpenAIEndpoints: schemas.Ptr(true),
					BedrockKeyConfig: &schemas.BedrockKeyConfig{
						Region:    schemas.NewSecretVar("us-east-1"),
						Endpoints: &schemas.BedrockEndpoints{Runtime: schemas.NewSecretVar(strings.TrimPrefix(upstream.URL, "https://"))},
					},
				}})
				client := newStreamTestClient(t, account)
				req := newEncryptedReasoningRequest("foreign-luna-ciphertext").ResponsesRequest
				req.Provider, req.Model = schemas.Bedrock, model
				if !tc.encrypted {
					req.Input[1].ResponsesReasoning.EncryptedContent = nil
				}
				req.Input = append(req.Input,
					schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_pwd"), Name: schemas.Ptr("pwd"), Arguments: schemas.Ptr("{}"),
						},
					},
					schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_pwd"),
							Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("/home/test")},
						},
					},
				)
				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
				var requestErr *schemas.BifrostError
				if streaming {
					var stream chan *schemas.BifrostStreamChunk
					stream, requestErr = client.ResponsesStreamRequest(ctx, req)
					var text strings.Builder
					completed := false
					if stream != nil {
						for chunk := range stream {
							if chunk.BifrostError != nil {
								t.Errorf("unexpected stream error: %v", chunk.BifrostError)
							}
							if response := chunk.BifrostResponsesStreamResponse; response != nil {
								if response.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && response.Delta != nil {
									text.WriteString(*response.Delta)
								}
								completed = completed || response.Type == schemas.ResponsesStreamResponseTypeCompleted
							}
						}
					}
					if !tc.keepRejecting && (text.String() != "tests pass" || !completed) {
						t.Errorf("expected successful completed stream, got text=%q completed=%v", text.String(), completed)
					}
				} else {
					var response *schemas.BifrostResponsesResponse
					response, requestErr = client.ResponsesRequest(ctx, req)
					if !tc.keepRejecting && (response == nil || response.ID == nil || *response.ID != "resp_healed_1") {
						t.Errorf("expected healed response, got %v", response)
					}
				}
				if tc.keepRejecting {
					if requestErr == nil || requestErr.Error == nil || requestErr.Error.Message != bedrockReasoningModelMismatchError().Error.Message {
						t.Errorf("expected original rejection, got %v", requestErr)
					}
				} else if requestErr != nil {
					t.Errorf("expected recovery, got %v", requestErr)
				}
				bodies := recorder.snapshot()
				if len(bodies) != tc.wantAttempts {
					t.Fatalf("attempts = %d, want %d", len(bodies), tc.wantAttempts)
				}
				for _, body := range bodies {
					if gjson.Get(body, "model").String() != model || gjson.Get(body, "stream").Bool() != streaming {
						t.Errorf("model or stream mode changed: %s", body)
					}
				}
				if tc.encrypted {
					if gjson.Get(bodies[0], "input.1.encrypted_content").String() != "foreign-luna-ciphertext" || gjson.Get(bodies[1], "input.1.encrypted_content").Exists() {
						t.Fatal("expected ciphertext only on the first attempt")
					}
					for _, path := range []string{"input.#", "input.0", "input.1.id", "input.1.summary", "input.2", "input.3"} {
						before, after := gjson.Get(bodies[0], path), gjson.Get(bodies[1], path)
						if !before.Exists() || before.Raw != after.Raw {
							t.Errorf("retry changed %s: %s -> %s", path, before.Raw, after.Raw)
						}
					}
				}
				stripLogs := 0
				for _, entry := range ctx.GetRoutingEngineLogs() {
					if strings.Contains(entry.Message, "Stripped unverifiable encrypted reasoning content") {
						stripLogs++
					}
				}
				if stripLogs != tc.wantAttempts-1 {
					t.Errorf("strip log count = %d, want %d", stripLogs, tc.wantAttempts-1)
				}
			})
		}
	}
}

// TestShouldStripReasoningAfterClientError pins the fail-soft gate: a 400 that names a
// reasoning token by family word earns the one stripped retry, whatever verdict the
// upstream attaches, and nothing else does. The verdict-based classifier is tested
// separately and only labels the log line. The TRUE rows are the refusals each surface
// was observed to return after a provider or model switch; only Anthropic's is
// documented.
func TestShouldStripReasoningAfterClientError(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		want          bool
	}{
		{"bedrock mantle", "invalid encrypted reasoning", 400, true},
		{"bedrock mantle prefix", "encrypted content missing recognized prefix (expected `rsn_` or `smry_`)", 400, true},
		{"bedrock runtime account or model", "encrypted reasoning was created for a different account or model", 400, true},
		{"bedrock cross-region", "Encrypted content cannot be used in a different region from the one that created it.", 400, true},
		{"openai", "The encrypted content for item rs_1 could not be verified. Reason: Encrypted content organization_id did not match the target organization.", 400, true},
		{"xai", "Could not decrypt the provided encrypted_content. Ensure the value is the unmodified encrypted_content from a previous response.", 400, true},
		{"anthropic signature", "messages.1.content.0: Invalid `signature` in `thinking` block", 400, true},
		{"anthropic redacted", "messages.1.content.0: Invalid `data` in `redacted_thinking` block", 400, true},
		{"bedrock converse unsupported field", "This model doesn't support the reasoningContent.reasoningText.signature field. Remove reasoningContent.reasoningText.signature and try again.", 400, true},
		{"gemini invalid", "Invalid thought signature.", 400, true},
		{"gemini corrupted", "Corrupted thought signature.", 400, true},
		{"vertex gemini not valid", "Unable to submit request because Thought signature is not valid.", 400, true},
		{"unrelated parameter", "unsupported parameter: `temperature` is not supported with this model", 400, false},
		{"context length", "input exceeds the maximum context length for this model", 400, false},
		{"max output tokens", "Invalid value for max_output_tokens", 400, false},
		{"openai unsupported reasoning effort", "Unsupported parameter: 'reasoning.effort' is not supported with this model.", 400, false},
		{"openai chat unsupported reasoning effort", "Unsupported value: 'reasoning_effort' does not support 'none' with this model.", 400, false},
		{"openai unsupported reasoning summary", "Unsupported parameter: 'reasoning.summary' is not supported with this model.", 400, false},
		{"anthropic budget below minimum", "thinking.budget_tokens: Input should be greater than or equal to 1024", 400, false},
		{"anthropic retired thinking mode", "\"thinking.type.enabled\" is not supported for this model. Use \"thinking.type.adaptive\" and \"output_config.effort\" instead.", 400, false},
		{"openrouter outer envelope alone", "Provider returned error", 400, false},
		{"openrouter after the provider lifts metadata.raw", "Provider returned error (Anthropic): messages.1.content.0: Invalid `signature` in `thinking` block", 400, true},
		{"anthropic prefix binding mismatch", "messages.402.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \"drop_block\". That setting requires the `thinking-binding-controls-2026-08-01` value in the `anthropic-beta` header. This block was created as the first `thinking` block after its prompt, but another one now precedes it.", 400, false},
		{"openrouter wrapping a prefix binding mismatch", "Provider returned error (Anthropic): messages.4.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation.", 400, false},
		{"anthropic latest-turn block is never healable", "messages.3.content.0: `thinking` or `redacted_thinking` blocks in the latest assistant message cannot be modified. These blocks must remain as they were in the original response.", 400, false},
		{"unauthorized", "invalid encrypted reasoning", 401, false},
		{"sigv4 mismatch", "The request signature we calculated does not match the signature you provided", 403, false},
		{"not found", "The encrypted content for item rs_1 could not be verified.", 404, false},
		{"rate limited", "The encrypted content for item rs_1 could not be verified.", 429, false},
		{"server error", "invalid encrypted reasoning", 500, false},
		{"unavailable", "invalid encrypted reasoning", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &schemas.BifrostError{
				StatusCode: schemas.Ptr(tc.status),
				Error:      &schemas.ErrorField{Type: schemas.Ptr("invalid_request_error"), Code: schemas.Ptr("validation_error"), Message: tc.message},
			}
			if got := shouldStripReasoningAfterClientError(err); got != tc.want {
				t.Fatalf("shouldStripReasoningAfterClientError() = %v, want %v", got, tc.want)
			}
		})
	}
	if shouldStripReasoningAfterClientError(nil) ||
		shouldStripReasoningAfterClientError(&schemas.BifrostError{Error: &schemas.ErrorField{Message: "invalid encrypted reasoning"}}) ||
		shouldStripReasoningAfterClientError(&schemas.BifrostError{StatusCode: schemas.Ptr(400)}) {
		t.Fatal("an error without a 400 status and a message must not trigger the strip")
	}
}

// contextLengthError is an ordinary 400 that has nothing to do with reasoning tokens.
func contextLengthError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("invalid_request_error"),
			Code:    schemas.Ptr("validation_error"),
			Message: "input exceeds the maximum context length for this model",
		},
	}
}

// unknownWordingRefusal is a 400 that names the token in words the verdict-based
// classifier does not know, the shape every new provider surface has produced so far.
func unknownWordingRefusal() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("invalid_request_error"),
			Code:    schemas.Ptr("validation_error"),
			Message: "invalid encrypted reasoning",
		},
	}
}

// TestClientErrorRetryIsGatedOnTokenFamilyWord pins both sides of the gate through the
// real retry loop. A 400 that names the token, in wording the classifier has never
// seen, spends exactly one more attempt with the token gone and then returns the
// upstream's own error. An unrelated 400 spends nothing and leaves the request as it
// was, and so does a request with no token to strip.
func TestClientErrorRetryIsGatedOnTokenFamilyWord(t *testing.T) {
	for _, tc := range []struct {
		name         string
		encrypted    bool
		refusal      func() *schemas.BifrostError
		wantAttempts int
	}{
		{"names the token, unknown wording", true, unknownWordingRefusal, 2},
		{"unrelated 400 with a token present", true, contextLengthError, 1},
		{"names the token, nothing to strip", false, unknownWordingRefusal, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := createTestConfig(0, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			req := newEncryptedReasoningRequest("foreign-luna-ciphertext")
			if !tc.encrypted {
				req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil
			}
			attempts := 0
			var lastInput []schemas.ResponsesMessage
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				attempts++
				lastInput = req.ResponsesRequest.Input
				return "", tc.refusal()
			}
			_, err := executeRequestWithRetries(ctx, config, handler, nil,
				schemas.ResponsesRequest, schemas.BedrockMantle, "openai.gpt-6-luna", req, NewDefaultLogger(schemas.LogLevelError))
			if err == nil || err.Error == nil || err.Error.Message != tc.refusal().Error.Message {
				t.Fatalf("expected the upstream's own error back, got %v", err)
			}
			if attempts != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d", attempts, tc.wantAttempts)
			}
			stripped := tc.encrypted && lastInput[1].ResponsesReasoning.EncryptedContent == nil
			if stripped != (tc.wantAttempts == 2) {
				t.Fatalf("stripped = %v, want %v", stripped, tc.wantAttempts == 2)
			}
		})
	}
}

// TestCannotBeModifiedNeverRetries keeps the one documented exclusion: dropping the
// latest assistant turn's thinking blocks cannot satisfy a complaint that they were
// changed, so no attempt is spent.
func TestCannotBeModifiedNeverRetries(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	req := newEncryptedReasoningRequest("foreign-luna-ciphertext")
	attempts := 0
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		attempts++
		return "", &schemas.BifrostError{
			StatusCode: schemas.Ptr(400),
			Error: &schemas.ErrorField{
				Type:    schemas.Ptr("invalid_request_error"),
				Message: "messages.1.content.0: `thinking` or `redacted_thinking` blocks in the latest assistant message cannot be modified. These blocks must remain as they were in the original response.",
			},
		}
	}
	if _, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.Anthropic, "claude-opus-5", req, NewDefaultLogger(schemas.LogLevelError)); err == nil {
		t.Fatal("expected the refusal to be returned")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent == nil {
		t.Fatal("the request was stripped although no retry could help")
	}
}

// TestNon400NeverStrips keeps the strip out of the transient and identity classes: a
// 429 or 5xx that happens to mention encrypted content goes through the ordinary retry
// path with the token intact on every attempt.
func TestNon400NeverStrips(t *testing.T) {
	for _, status := range []int{429, 500} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			config := createTestConfig(1, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			req := newEncryptedReasoningRequest("foreign-luna-ciphertext")
			attempts := 0
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				attempts++
				if req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent == nil {
					t.Errorf("attempt %d lost the token on a %d", attempts, status)
				}
				return "", &schemas.BifrostError{
					StatusCode: schemas.Ptr(status),
					Error:      &schemas.ErrorField{Message: "The encrypted content for item rs_067d4968 could not be verified."},
				}
			}
			if _, err := executeRequestWithRetries(ctx, config, handler, nil,
				schemas.ResponsesRequest, schemas.OpenAI, "gpt-5.6-sol", req, NewDefaultLogger(schemas.LogLevelError)); err == nil {
				t.Fatal("expected the error to be returned")
			}
			if attempts < 1 {
				t.Fatal("handler was never called")
			}
		})
	}
}

// mantleInvalidEncryptedReasoningBody is the 400 Bedrock Mantle's OpenAI-compatible
// /responses endpoint returned, verbatim, when a Codex conversation whose reasoning
// items were minted through bedrock/openai.gpt-6-luna was moved to
// bedrock_mantle/openai.gpt-6-luna. The classifier does not know this wording; the
// status-only gate heals it anyway.
const mantleInvalidEncryptedReasoningBody = `{"error":{"param":null,"type":"invalid_request_error","code":"validation_error","message":"invalid encrypted reasoning"}}`

// TestBedrockMantleResponsesModelSwitchRecovery drives the real bedrock_mantle
// provider, its OpenAI-compatible route and error parser, against a test server
// reached through BedrockEndpoints.Mantle. Capturing both bodies proves recovery
// changes the wire payload without changing the model, credential, or ordinary
// conversation history, unary and streaming.
func TestBedrockMantleResponsesModelSwitchRecovery(t *testing.T) {
	const model = "openai.gpt-6-luna"
	wantPath := "/" + string(schemas.ResolveBedrockMantleBasePath(model)) + "/responses"
	for _, streaming := range []bool{false, true} {
		mode := "unary"
		if streaming {
			mode = "streaming"
		}
		for _, tc := range []struct {
			name          string
			encrypted     bool
			keepRejecting bool
			wantAttempts  int
		}{
			{"heals", true, false, 2},
			{"second rejection stops", true, true, 2},
			{"nothing to strip", false, true, 1},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				recorder := &recordingServer{}
				upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					attempt := recorder.record(string(body))
					if r.URL.Path != wantPath || r.Method != http.MethodPost {
						t.Errorf("unexpected route: %s %s (want POST %s)", r.Method, r.URL.Path, wantPath)
					}
					if r.Header.Get("Authorization") != "Bearer mantle-test-key" {
						t.Error("mantle request did not use the expected credential")
					}
					if attempt == 1 || tc.keepRejecting {
						writeJSON(w, http.StatusBadRequest, mantleInvalidEncryptedReasoningBody)
						return
					}
					if streaming {
						sseHandler(
							`{"type":"response.output_text.delta","sequence_number":0,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"tests pass"}`,
							`{"type":"response.completed","sequence_number":1,"response":`+successBody+`}`,
						)(w, r)
						return
					}
					writeJSON(w, http.StatusOK, successBody)
				}))
				defer upstream.Close()

				account := NewMockAccount()
				account.AddProvider(schemas.BedrockMantle, 1, 1)
				account.configs[schemas.BedrockMantle].NetworkConfig.MaxRetries = 0
				account.configs[schemas.BedrockMantle].NetworkConfig.InsecureSkipVerify = true
				account.SetKeysForProvider(schemas.BedrockMantle, []schemas.Key{{
					ID: "mantle-key", Value: *schemas.NewSecretVar("mantle-test-key"),
					Models: schemas.WhiteList{"*"}, Weight: 100,
					BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
						Region:    schemas.NewSecretVar("us-east-1"),
						Endpoints: &schemas.BedrockEndpoints{Mantle: schemas.NewSecretVar(strings.TrimPrefix(upstream.URL, "https://"))},
					},
				}})
				client := newStreamTestClient(t, account)
				req := newEncryptedReasoningRequest("foreign-luna-ciphertext").ResponsesRequest
				req.Provider, req.Model = schemas.BedrockMantle, model
				if !tc.encrypted {
					req.Input[1].ResponsesReasoning.EncryptedContent = nil
				}
				ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
				var requestErr *schemas.BifrostError
				if streaming {
					var stream chan *schemas.BifrostStreamChunk
					stream, requestErr = client.ResponsesStreamRequest(ctx, req)
					var text strings.Builder
					completed := false
					if stream != nil {
						for chunk := range stream {
							if chunk.BifrostError != nil {
								t.Errorf("unexpected stream error: %v", chunk.BifrostError)
							}
							if response := chunk.BifrostResponsesStreamResponse; response != nil {
								if response.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && response.Delta != nil {
									text.WriteString(*response.Delta)
								}
								completed = completed || response.Type == schemas.ResponsesStreamResponseTypeCompleted
							}
						}
					}
					if !tc.keepRejecting && (text.String() != "tests pass" || !completed) {
						t.Errorf("expected successful completed stream, got text=%q completed=%v", text.String(), completed)
					}
				} else {
					var response *schemas.BifrostResponsesResponse
					response, requestErr = client.ResponsesRequest(ctx, req)
					if !tc.keepRejecting && (response == nil || response.ID == nil || *response.ID != "resp_healed_1") {
						t.Errorf("expected healed response, got %v", response)
					}
				}
				if tc.keepRejecting {
					if requestErr == nil || requestErr.Error == nil || requestErr.Error.Message != "invalid encrypted reasoning" {
						t.Errorf("expected original rejection, got %v", requestErr)
					}
				} else if requestErr != nil {
					t.Errorf("expected recovery, got %v", requestErr)
				}
				bodies := recorder.snapshot()
				if len(bodies) != tc.wantAttempts {
					t.Fatalf("attempts = %d, want %d", len(bodies), tc.wantAttempts)
				}
				for _, body := range bodies {
					if gjson.Get(body, "model").String() != model || gjson.Get(body, "stream").Bool() != streaming {
						t.Errorf("model or stream mode changed: %s", body)
					}
				}
				if tc.encrypted {
					if gjson.Get(bodies[0], "input.1.encrypted_content").String() != "foreign-luna-ciphertext" || gjson.Get(bodies[1], "input.1.encrypted_content").Exists() {
						t.Fatal("expected ciphertext only on the first attempt")
					}
					for _, path := range []string{"input.#", "input.0", "input.1.id", "input.1.summary"} {
						before, after := gjson.Get(bodies[0], path), gjson.Get(bodies[1], path)
						if !before.Exists() || before.Raw != after.Raw {
							t.Errorf("retry changed %s: %s -> %s", path, before.Raw, after.Raw)
						}
					}
				}
				stripLogs := 0
				for _, entry := range ctx.GetRoutingEngineLogs() {
					if strings.Contains(entry.Message, "Stripped unverifiable encrypted reasoning content") {
						stripLogs++
					}
				}
				if stripLogs != tc.wantAttempts-1 {
					t.Errorf("strip log count = %d, want %d", stripLogs, tc.wantAttempts-1)
				}
			})
		}
	}
}

func TestIsEncryptedReasoningRejection(t *testing.T) {
	tests := []struct {
		name string
		err  *schemas.BifrostError
		want bool
	}{
		{"code match", encryptedContentError(), true},
		{
			name: "message match without a code",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Message: "The encrypted content for item rs_1 could not be verified. Reason: Encrypted content item_id did not match the target item id.",
				},
			},
			want: true,
		},
		// One replayed encrypted_content reaches each provider as a different
		// field, so each provider refuses it in its own vocabulary. The cases
		// below name the egress converter that produces the field, since that
		// -- not vendor prose -- is what the detector has to keep up with.
		{
			name: "anthropic redacted_thinking data (convertBifrostReasoningToAnthropicThinking)",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.1.content.0: Invalid `data` in `redacted_thinking` block",
				},
			},
			want: true,
		},
		{
			name: "anthropic on vertex, same refusal wrapped by the platform",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Message: "Publisher Model error: messages.2.content.0: Invalid `data` in `redacted_thinking` block",
				},
			},
			want: true,
		},
		{
			name: "bedrock converse reasoning signature (reasoningSignatureForBedrock)",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("ValidationException"),
					Message: "The signature in the reasoningContent block at messages.1.content.0 is invalid",
				},
			},
			want: true,
		},
		{
			// Bedrock Mantle's OpenAI-compatible surface rejects a foreign
			// encrypted_content on its prefix, before decryption is attempted, so
			// the refusal names neither the wire field nor any of the
			// decrypt/verify vocabulary the other upstreams use.
			name: "bedrock mantle foreign encrypted content prefix",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "encrypted content missing recognized prefix (expected `rsn_` or `smry_`)",
				},
			},
			want: true,
		},
		{
			// The same Bedrock egress field, refused for a different reason: the model
			// takes no signature at all rather than failing to verify one. This is what
			// a mid-conversation switch off a reasoning model produces -- a Claude-minted
			// signature replayed onto Kimi -- and the strip fixes it identically.
			name: "bedrock converse model does not accept a reasoning signature",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("ValidationException"),
					Message: "This model doesn't support the reasoningContent.reasoningText.signature field. Remove reasoningContent.reasoningText.signature and try again.",
				},
			},
			want: true,
		},
		{
			name: "gemini thought signature (thoughtSignatureFromEncryptedContent)",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("INVALID_ARGUMENT"),
					Message: "Unable to submit request because thought_signature is invalid.",
				},
			},
			want: true,
		},
		// The neighbouring Anthropic 400 that must NOT match. It fires because
		// thinking blocks were dropped or rewritten, and the strip drops the
		// redacted block outright -- retrying would re-send the exact shape the
		// upstream just refused, one wasted call to reach the same error.
		{
			name: "anthropic thinking blocks modified is not an encryption refusal",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.1.content.0: `thinking` or `redacted_thinking` blocks in the latest assistant message cannot be modified. These blocks must remain as they were in the original response.",
				},
			},
			want: false,
		},
		// A prefix binding mismatch: the signature is valid, but the content before the
		// block changed. Stripping cannot fix it (see shouldStripReasoningAfterClientError).
		{
			name: "anthropic prefix binding mismatch is not an encryption refusal",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.402.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \"drop_block\". That setting requires the `thinking-binding-controls-2026-08-01` value in the `anthropic-beta` header. This block was created as the first `thinking` block after its prompt, but another one now precedes it.",
				},
			},
			want: false,
		},
		// A request-signing failure names a signature and nothing about
		// reasoning. Stripping encrypted_content cannot fix a credential.
		{
			name: "request signing failure is not a reasoning refusal",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("InvalidSignatureException"),
					Message: "The request signature we calculated does not match the signature you provided. Check your AWS Secret Access Key and signing method.",
				},
			},
			want: false,
		},
		{
			// Anthropic's refusal of a foreign payload: no code, block named in the message.
			name: "anthropic redacted_thinking rejection",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.1.content.0: Invalid `data` in `redacted_thinking` block",
				},
			},
			want: true,
		},
		{
			// This case expected false while the strip only cleared encrypted_content
			// on Responses-shaped requests: a retry would have resent the same
			// signature and earned the same 400, so recognising the refusal only
			// bought a wasted upstream call.
			//
			// stripChatUnverifiableReasoning (#6110) removed that constraint. It is
			// the chat-shaped strip, and stripChatReasoningDetails clears
			// detail.Signature and detail.Data on every replayed assistant turn -- so
			// the retry now goes out without the signature the new model refused.
			// This exact message is the trigger that function's doc comment names:
			// a complexity or virtual-model router picks a model per turn, and turn
			// N+1 replays a thinking block minted by whoever answered turn N.
			//
			// Recognising it is therefore correct, and the remediation is real.
			name: "anthropic thinking signature rejection triggers the chat-shaped strip",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Message: "messages.1.content.0: Invalid `signature` in `thinking` block",
				},
			},
			want: true,
		},
		{
			// The guard the case above relies on: a bare "signature" with no reasoning
			// word must stay unrecognised. SigV4 mismatches read like this, and
			// stripping reasoning cannot fix one.
			name: "request-signing failure is not a reasoning rejection",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Message: "The request signature we calculated does not match the signature you provided",
				},
			},
			want: false,
		},
		{
			name: "unrelated anthropic 400 naming thinking",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error:      &schemas.ErrorField{Message: "Invalid value for `thinking.budget_tokens`: must be >= 1024"},
			},
			want: false,
		},
		{
			name: "unrelated 400",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error:      &schemas.ErrorField{Message: "Invalid 'input': value did not match any expected variant"},
			},
			want: false,
		},
		{
			name: "right code, wrong status",
			err: &schemas.BifrostError{
				StatusCode: schemas.Ptr(500),
				Error:      &schemas.ErrorField{Code: schemas.Ptr("invalid_encrypted_content")},
			},
			want: false,
		},
		{"nil error", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isEncryptedReasoningRejection(tt.err); got != tt.want {
				t.Errorf("isEncryptedReasoningRejection() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsReasoningItemIDRejection(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		message string
		want    bool
	}{
		{
			name:    "OpenCode missing or expired reasoning item",
			status:  400,
			message: "Referenced reasoning item 'rs_provider:rs_turn' was not found or has expired.",
			want:    true,
		},
		{
			name:    "expired reasoning item",
			status:  400,
			message: "Referenced reasoning item rs_1 has expired",
			want:    true,
		},
		{
			name:    "unrelated missing resource",
			status:  400,
			message: "Referenced file item file_1 was not found",
			want:    false,
		},
		{
			name:    "server error with similar text",
			status:  500,
			message: "Referenced reasoning item rs_1 was not found",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &schemas.BifrostError{
				StatusCode: schemas.Ptr(tt.status),
				Error:      &schemas.ErrorField{Message: tt.message},
			}
			if got := isReasoningItemIDRejection(err); got != tt.want {
				t.Fatalf("isReasoningItemIDRejection(%q) = %v, want %v", tt.message, got, tt.want)
			}
		})
	}
	if isReasoningItemIDRejection(nil) {
		t.Fatal("nil error must not trigger a reasoning item id retry")
	}
}

// Regression test for the production sequence a Claude Code session hit when its
// Azure primary was saturated. Reconstructed from the request logs, which record
// four attempts on azure/gpt-5.6-sol (all HTTP 429), a transition to
// bedrock_mantle/openai.gpt-5.6-sol at fallback_index 1, and a single fallback
// attempt ending in HTTP 400:
//
//	{"type": "invalid_request_error", "code": "validation_error",
//	 "message": "encrypted content missing recognized prefix (expected `rsn_` or `smry_`)"}
//
// The attempt_trail is the tell. It holds exactly one entry -- attempt 0, fail_reason
// invalid_request_error, triggered_rotation false -- so the fail-soft strip in
// executeRequestWithRetries never fired. Mantle mints its own `rsn_`/`smry_`-prefixed
// tokens and rejects a foreign payload on the prefix before attempting to decrypt it,
// naming neither the encrypted_content field nor any of the decrypt/verify vocabulary
// the OpenAI, Anthropic, Bedrock Converse and Gemini refusals use. The detector saw an
// ordinary 400 and handed it to the client, ending the coding session's turn.
//
// The cases above pin the predicate and the retry it gates against stubbed handlers.
// This one pins the whole sequence over real HTTP: the primary exhausting
// its retry budget, the fallback transition, the refusal on the fallback's first
// attempt, and the retry that reaches the same upstream with encrypted_content gone
// from the serialized body.
//
// Fidelity note: the fallback runs as schemas.OpenAI rather than schemas.BedrockMantle.
// The surface being emulated is the same one -- Mantle serves OpenAI-family models over
// an OpenAI-compatible /v1/responses endpoint, which is why its refusal arrives in an
// OpenAI error envelope -- and the fail-soft path under test is provider-agnostic.
// TestBedrockMantleResponsesModelSwitchRecovery drives the real bedrock_mantle provider
// against a test server through BedrockEndpoints.Mantle.
const mantleEncryptedContentRefusal = "encrypted content missing recognized prefix (expected `rsn_` or `smry_`)"

// azureRateLimitBody is the 429 envelope the primary returned on all four attempts.
const azureRateLimitBody = `{"error":{"message":"Requests to the Responses_Create Operation under Azure OpenAI API have exceeded token rate limit of your current AIServices S0 pricing tier.","type":"too_many_requests","code":"429"}}`

// mantleRefusalBody reproduces the fallback's 400 verbatim from the logged
// error_details.error object.
const mantleRefusalBody = `{"error":{"type":"invalid_request_error","code":"validation_error","message":"encrypted content missing recognized prefix (expected ` + "`rsn_`" + ` or ` + "`smry_`" + `)"}}`

// mantleRateLimitBody is the 429 envelope the Mantle-shaped upstream returns when it
// is the saturated primary rather than the fallback.
const mantleRateLimitBody = `{"error":{"message":"Too many tokens, please wait before trying again.","type":"too_many_requests","code":"429"}}`

// azureRefusalBody is the mirror-image refusal: an Azure endpoint handed a
// Mantle-minted `rsn_`-prefixed payload it has no key for. Azure and OpenAI share the
// Responses surface and its error vocabulary, so the refusal carries the stable
// invalid_encrypted_content code rather than a prefix complaint.
const azureRefusalBody = `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content for item rs_067d4968 could not be verified. Reason: Encrypted content could not be decrypted or parsed."}}`

// successBody is a minimal completed Responses payload for the healed retry.
const successBody = `{"id":"resp_healed_1","object":"response","created_at":1,"status":"completed","model":"gpt-5.6-sol","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"tests pass","annotations":[],"logprobs":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

// recordingServer captures every request body it serves so the test can assert on
// what actually went over the wire, not just on hit counts.
type recordingServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
}

func (rs *recordingServer) record(body string) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.bodies = append(rs.bodies, body)
	return len(rs.bodies)
}

func (rs *recordingServer) snapshot() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.bodies...)
}

// newRecordingServer serves handler(attempt, body) where attempt is 1-based.
func newRecordingServer(handler func(attempt int, w http.ResponseWriter)) *recordingServer {
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		handler(rs.record(string(body)), w)
	}))
	return rs
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// configureUpstream registers provider on account, pointed at url with maxRetries.
// Azure takes its endpoint from the key config; every other provider here takes it
// from NetworkConfig.BaseURL.
func configureUpstream(account *MockAccount, provider schemas.ModelProvider, keyID, url string, maxRetries int) {
	key := schemas.Key{
		ID:     keyID,
		Value:  *schemas.NewSecretVar("sk-" + keyID),
		Models: schemas.WhiteList{"*"},
		Weight: 100,
	}
	if provider == schemas.Azure {
		account.AddProvider(provider, 1, 1)
		key.AzureKeyConfig = &schemas.AzureKeyConfig{Endpoint: *schemas.NewSecretVar(url)}
	} else {
		account.AddProviderWithBaseURL(provider, 1, 1, url)
	}
	account.configs[provider].NetworkConfig.MaxRetries = maxRetries
	account.configs[provider].NetworkConfig.RetryBackoffInitial = time.Millisecond
	account.configs[provider].NetworkConfig.RetryBackoffMax = 2 * time.Millisecond
	account.SetKeysForProvider(provider, []schemas.Key{key})
}

// TestResponsesFallbackHealsEncryptedContentRefusal walks the logged production
// sequence end to end: the primary 429s through its whole retry budget, core falls
// back, the fallback refuses the replayed encrypted_content minted by the primary's
// identity, and the fail-soft strip earns one more attempt that succeeds with the
// reasoning summary intact.
//
// Both fallback directions run, because a pool that lists two upstreams for one model
// will sooner or later cross in each direction, and the two upstreams do not refuse
// alike. Azure rejects on decryption and says so with the stable
// invalid_encrypted_content code; Mantle rejects on prefix shape before decryption is
// attempted and quotes neither a code the detector knows nor the field name. Only the
// azure -> mantle direction reached users, which is precisely why the other direction
// needs pinning too: it works today by a different branch of the same predicate, and
// nothing but a test stops a later edit from taking that branch away.
func TestResponsesFallbackHealsEncryptedContentRefusal(t *testing.T) {
	const primaryMaxRetries = 3

	directions := []struct {
		name string
		// The saturated primary and the fallback that refuses the replay.
		primaryProvider, fallbackProvider schemas.ModelProvider
		primaryModel, fallbackModel       string
		primaryKeyID, fallbackKeyID       string
		rateLimitBody                     string
		// The fallback's refusal of the primary-minted ciphertext, and the
		// ciphertext itself in the shape the primary would have issued it.
		refusalBody, encryptedContent string
	}{
		{
			// The logged incident: gpt-5.6-sol pinned to azure with a
			// bedrock_mantle fallback, Claude Code replaying reasoning every turn.
			name:             "azure primary falls back to mantle",
			primaryProvider:  schemas.Azure,
			fallbackProvider: schemas.OpenAI,
			primaryModel:     "gpt-5.6-sol",
			fallbackModel:    "openai.gpt-5.6-sol",
			primaryKeyID:     "azure-hrt",
			fallbackKeyID:    "AWS Bedrock Mantle us-east-2",
			rateLimitBody:    azureRateLimitBody,
			refusalBody:      mantleRefusalBody,
			// Azure-minted: Fernet-shaped, carrying none of the `rsn_`/`smry_`
			// prefixes Mantle requires.
			encryptedContent: "gAAAAABqc9R3ciphertext.eyJlbmRwb2ludF9zbHVnIjoieCJ9",
		},
		{
			// The mirror image, which the same pool produces as soon as Mantle is
			// the saturated side.
			name:             "mantle primary falls back to azure",
			primaryProvider:  schemas.OpenAI,
			fallbackProvider: schemas.Azure,
			primaryModel:     "openai.gpt-5.6-sol",
			fallbackModel:    "gpt-5.6-sol",
			primaryKeyID:     "AWS Bedrock Mantle us-east-2",
			fallbackKeyID:    "azure-hrt",
			rateLimitBody:    mantleRateLimitBody,
			refusalBody:      azureRefusalBody,
			// Mantle-minted: prefixed exactly as Mantle stamps a reasoning body,
			// and undecryptable by any Azure deployment.
			encryptedContent: "rsn_01K9mantleciphertextpayload",
		},
	}

	for _, direction := range directions {
		t.Run(direction.name, func(t *testing.T) {
			var primaryHits atomic.Int32
			primary := newRecordingServer(func(attempt int, w http.ResponseWriter) {
				primaryHits.Add(1)
				writeJSON(w, http.StatusTooManyRequests, direction.rateLimitBody)
			})
			defer primary.Close()

			fallback := newRecordingServer(func(attempt int, w http.ResponseWriter) {
				if attempt == 1 {
					writeJSON(w, http.StatusBadRequest, direction.refusalBody)
					return
				}
				writeJSON(w, http.StatusOK, successBody)
			})
			defer fallback.Close()

			account := NewMockAccount()
			configureUpstream(account, direction.primaryProvider, direction.primaryKeyID, primary.URL, primaryMaxRetries)
			// MaxRetries 0 on the fallback so the only extra attempt it can make
			// is the fail-soft one. A second hit means the strip ran, and nothing else.
			configureUpstream(account, direction.fallbackProvider, direction.fallbackKeyID, fallback.URL, 0)

			client := newStreamTestClient(t, account)

			ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
			resp, bifrostErr := client.ResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Provider:  direction.primaryProvider,
				Model:     direction.primaryModel,
				Fallbacks: []schemas.Fallback{{Provider: direction.fallbackProvider, Model: direction.fallbackModel}},
				Input: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("run the tests"),
						},
					},
					{
						ID:   schemas.Ptr("rs_067d4968"),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
						ResponsesReasoning: &schemas.ResponsesReasoning{
							Summary: []schemas.ResponsesReasoningSummary{
								{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "planning the run"},
							},
							EncryptedContent: schemas.Ptr(direction.encryptedContent),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					MaxOutputTokens: schemas.Ptr(64000),
				},
			})

			if bifrostErr != nil {
				t.Fatalf("the fallback should have healed after the strip, got %s (primary hits=%d, fallback hits=%d)",
					bifrostErr.Error.Message, primaryHits.Load(), len(fallback.snapshot()))
			}
			if resp == nil {
				t.Fatal("expected a response from the healed retry")
			}

			// 1. The primary burned its whole retry budget on 429s before core gave up.
			if got, want := int(primaryHits.Load()), primaryMaxRetries+1; got != want {
				t.Errorf("primary attempts = %d, want %d (initial + %d retries)", got, want, primaryMaxRetries)
			}

			// 2. The fallback was attempted twice: the refusal, then the stripped
			// retry. One hit is the production bug -- the 400 went straight to the client.
			bodies := fallback.snapshot()
			if len(bodies) != 2 {
				t.Fatalf("fallback attempts = %d, want 2 (refusal + stripped retry); "+
					"1 means the refusal was never recognized as an encrypted-reasoning rejection", len(bodies))
			}

			// 3. The first fallback attempt carried the primary's ciphertext, which
			// is what earned the refusal.
			if !strings.Contains(bodies[0], direction.encryptedContent) {
				t.Errorf("first fallback body should replay the primary's ciphertext, got %s", bodies[0])
			}

			// 4. The retry reached the same upstream with the ciphertext gone and the
			// visible narrative kept -- exactly what a client that never captured
			// encrypted reasoning would have sent.
			if strings.Contains(bodies[1], "encrypted_content") {
				t.Errorf("stripped retry still carries encrypted_content: %s", bodies[1])
			}
			if !strings.Contains(bodies[1], "planning the run") {
				t.Errorf("stripped retry dropped the reasoning summary: %s", bodies[1])
			}
			if strings.Contains(bodies[1], "rs_067d4968") {
				t.Errorf("stripped retry kept the reasoning item id: %s", bodies[1])
			}

			// 5. The strip is auditable. The logged payload's routing_engine_logs is
			// where an operator reconstructs a turn, so the fail-soft has to leave a
			// mark there.
			var stripLogged bool
			for _, entry := range ctx.GetRoutingEngineLogs() {
				if strings.Contains(entry.Message, "Stripped unverifiable encrypted reasoning content") {
					stripLogged = true
					break
				}
			}
			if !stripLogged {
				t.Error("the fail-soft strip left no routing engine log entry for operators to trace")
			}
		})
	}
}

// TestResponsesRetryDropsOnlyNonReplayableReasoningItemID reproduces the
// OpenCode Go Responses failure seen on the second turn of a Prime session.
// The upstream returns a stateless reasoning item with encrypted_content but an
// item id that it will not resolve on the next request. Bifrost must retry once
// without that server-side handle while preserving the encrypted reasoning and
// visible summary that make stateless replay possible.
func TestResponsesRetryDropsOnlyNonReplayableReasoningItemID(t *testing.T) {
	const (
		reasoningID      = "rs_provider:rs_turn"
		encryptedContent = "opaque-stateless-reasoning"
		refusalBody      = `{"error":{"type":"invalid_request_error","message":"Referenced reasoning item 'rs_provider:rs_turn' was not found or has expired."}}`
	)

	upstream := newRecordingServer(func(attempt int, w http.ResponseWriter) {
		if attempt == 1 {
			writeJSON(w, http.StatusBadRequest, refusalBody)
			return
		}
		writeJSON(w, http.StatusOK, successBody)
	})
	defer upstream.Close()

	account := NewMockAccount()
	configureUpstream(account, schemas.OpenAI, "stateless-responses", upstream.URL, 0)
	client := newStreamTestClient(t, account)

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(30*time.Second))
	resp, bifrostErr := client.ResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		// Use a reasoning-capable OpenAI model name so the converter preserves
		// encrypted_content on the wire; the recording server stands in for the
		// OpenCode-compatible endpoint that issued the non-replayable id.
		Model: "gpt-5.6-sol",
		Input: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentStr: schemas.Ptr("continue after the tool result"),
				},
			},
			{
				ID:   schemas.Ptr(reasoningID),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary: []schemas.ResponsesReasoningSummary{
						{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "planning the next turn"},
					},
					EncryptedContent: schemas.Ptr(encryptedContent),
				},
			},
		},
	})

	if bifrostErr != nil {
		t.Fatalf("expected the non-replayable reasoning id to heal, got %s", bifrostErr.Error.Message)
	}
	if resp == nil {
		t.Fatal("expected a response from the healed retry")
	}

	bodies := upstream.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("upstream attempts = %d, want 2 (refusal + id-less retry)", len(bodies))
	}
	if !strings.Contains(bodies[0], reasoningID) || !strings.Contains(bodies[0], encryptedContent) {
		t.Fatalf("first attempt did not reproduce the replayed reasoning item: %s", bodies[0])
	}
	if strings.Contains(bodies[1], reasoningID) {
		t.Errorf("healed retry still carries the non-replayable item id: %s", bodies[1])
	}
	if !strings.Contains(bodies[1], encryptedContent) {
		t.Errorf("healed retry dropped stateless encrypted reasoning: %s", bodies[1])
	}
	if !strings.Contains(bodies[1], "planning the next turn") {
		t.Errorf("healed retry dropped the reasoning summary: %s", bodies[1])
	}

	var stripLogged bool
	for _, entry := range ctx.GetRoutingEngineLogs() {
		if strings.Contains(entry.Message, "non-replayable reasoning item IDs") {
			stripLogged = true
			break
		}
	}
	if !stripLogged {
		t.Error("the id-only fail-soft left no routing engine log entry")
	}
}

func TestStripResponsesReasoningItemIDsRewritesRawPassthrough(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

	req := newEncryptedReasoningRequest("opaque-stateless-reasoning")
	req.ResponsesRequest.RawRequestBody = []byte(`{"model":"muse-spark-1.2-contributor","input":[` +
		`{"type":"message","id":"msg_keep","role":"user","content":"continue"},` +
		`{"type":"reasoning","id":"rs_drop","summary":[{"type":"summary_text","text":"planning"}],"encrypted_content":"opaque-stateless-reasoning","provider_field":7}` +
		`]}`)

	if !stripResponsesReasoningItemIDs(ctx, req) {
		t.Fatal("expected the raw passthrough body to be rewritten")
	}
	body := string(req.ResponsesRequest.RawRequestBody)
	if strings.Contains(body, `"rs_drop"`) {
		t.Errorf("expected the reasoning item id to be removed, got %s", body)
	}
	for _, preserved := range []string{`"msg_keep"`, `"opaque-stateless-reasoning"`, `"provider_field":7`, `"planning"`} {
		if !strings.Contains(body, preserved) {
			t.Errorf("expected %s to survive the id-only rewrite, got %s", preserved, body)
		}
	}
}

// TestMantleEncryptedContentRefusalIsNotConfusedWithOtherValidationErrors guards the
// classifier from the other direction. Mantle returns the same
// invalid_request_error/validation_error/400 envelope for ordinary bad requests, and
// the classifier must not label those as token refusals. The retry itself is gated
// elsewhere (shouldStripReasoningAfterClientError, on status alone), so these cases
// now decide which log line the operator sees, not whether the retry happens.
func TestMantleEncryptedContentRefusalIsNotConfusedWithOtherValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    bool
	}{
		{
			name:    "the logged refusal",
			message: mantleEncryptedContentRefusal,
			want:    true,
		},
		{
			name:    "unsupported parameter shares the envelope but names another field",
			message: "unsupported parameter: `temperature` is not supported with this model",
			want:    false,
		},
		{
			name:    "context length shares the envelope and mentions the input",
			message: "input exceeds the maximum context length for this model",
			want:    false,
		},
		{
			name:    "a prefix complaint about an unrelated field",
			message: "model id missing recognized prefix (expected `openai.` or `anthropic.`)",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &schemas.BifrostError{
				StatusCode: schemas.Ptr(400),
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr("invalid_request_error"),
					Code:    schemas.Ptr("validation_error"),
					Message: tt.message,
				},
			}
			if got := isEncryptedReasoningRejection(err); got != tt.want {
				t.Errorf("isEncryptedReasoningRejection(%q) = %v, want %v", tt.message, got, tt.want)
			}
		})
	}
}

// newThinkingSignatureChatRequest builds the shape a complexity/virtual-model router
// produces: a multi-turn chat conversation whose assistant turn replays a thinking
// block minted by whichever model the router picked on an earlier turn. When the
// router sends the next turn to a different model, the signature travels with it and
// the upstream refuses it.
func newThinkingSignatureChatRequest(signature string) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-sonnet-5",
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("run the tests")},
				},
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("On it.")},
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ReasoningDetails: []schemas.ChatReasoningDetails{
							{
								Index:     0,
								Type:      schemas.BifrostReasoningDetailsTypeText,
								Text:      schemas.Ptr("planning the run"),
								Signature: schemas.Ptr(signature),
							},
						},
					},
				},
				// A second assistant turn, so the fixture covers a multi-turn replay: the
				// strip has to reach Input[1] and Input[3] alike, since Anthropic refuses a
				// signature-less thinking block on any turn it appears in.
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("now lint it")},
				},
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Linting.")},
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ReasoningDetails: []schemas.ChatReasoningDetails{
							{
								Index:     0,
								Type:      schemas.BifrostReasoningDetailsTypeText,
								Text:      schemas.Ptr("planning the lint"),
								Signature: schemas.Ptr(signature + "-latest"),
							},
						},
					},
				},
			},
		},
	}
}

// thinkingSignatureError is the refusal reported against smart-routing-v1: an
// Anthropic model rejecting a thinking-block signature it did not mint.
func thinkingSignatureError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("invalid_request_error"),
			Message: "The model returned the following errors: messages.23.content.0: Invalid `signature` in `thinking` block",
		},
	}
}

// TestIsEncryptedReasoningRejection_ThinkingSignature pins the reported refusal as a
// fail-soft trigger. It matches through the bare-"signature" branch rather than a
// field marker: the message names neither encrypted_content nor redacted_thinking.
func TestIsEncryptedReasoningRejection_ThinkingSignature(t *testing.T) {
	if !isEncryptedReasoningRejection(thinkingSignatureError()) {
		t.Fatal("expected the thinking-block signature refusal to be a fail-soft trigger")
	}

	// A 5xx carrying the same words is a transient upstream fault, not an
	// unverifiable payload; the ordinary retry path owns it.
	transient := thinkingSignatureError()
	transient.StatusCode = schemas.Ptr(503)
	if isEncryptedReasoningRejection(transient) {
		t.Error("expected a 5xx not to trigger the fail-soft strip")
	}
}

// TestStripUnverifiableReasoning_ChatShape covers the chat-shaped request a complexity
// or virtual-model router produces: it picks a model per turn, so turn N+1 replays a
// thinking block minted by whichever model answered turn N.
//
// On Anthropic the detail is removed, not emptied. Blanking the signature and keeping
// the prose is refused with "messages.N.content.M: Invalid `signature` in `thinking`
// block" -- on any turn, not just the latest -- so the rewrite that kept the text spent
// the one retry turning an accepted request into a refused one.
func TestStripUnverifiableReasoning_ChatShape(t *testing.T) {
	details := func(req *schemas.BifrostRequest, i int) []schemas.ChatReasoningDetails {
		return req.ChatRequest.Input[i].ChatAssistantMessage.ReasoningDetails
	}

	t.Run("drops the reasoning detail whole on every assistant turn", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")

		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change on a chat-shaped request")
		}
		for _, i := range []int{1, 3} {
			if got := len(details(req, i)); got != 0 {
				t.Errorf("message %d: expected the reasoning detail to be dropped, got %d", i, got)
			}
		}
	})

	t.Run("drops encrypted reasoning data too", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("sig")
		d := details(req, 1)
		d[0].Type = schemas.BifrostReasoningDetailsTypeEncrypted
		d[0].Signature = nil
		d[0].Data = schemas.Ptr("ciphertext")

		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		if got := len(details(req, 1)); got != 0 {
			t.Errorf("expected the encrypted detail to be dropped, got %d", got)
		}
	})

	// Claiming a change with nothing to strip buys a second identical upstream call.
	t.Run("reports no change when nothing is unverifiable", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("sig")
		details(req, 1)[0].Signature = nil
		details(req, 3)[0].Signature = nil

		if stripUnverifiableReasoning(nil, req) {
			t.Error("expected no change when no signature or encrypted data is present")
		}
	})

	// The caller's slice and structs are shared with plugins and the transport layer,
	// so the rewrite must not mutate them in place.
	t.Run("does not mutate the caller's reasoning details", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("keep-me")
		original := details(req, 1)

		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		if len(original) != 1 || original[0].Signature == nil || *original[0].Signature != "keep-me" {
			t.Error("expected the caller's original reasoning detail to be untouched")
		}
	})

	// Removal is Anthropic's requirement. OpenAI accepts reasoning text with no
	// signature, and the narrative is worth keeping, so that path still blanks.
	t.Run("openai-family keeps the reasoning text", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("sig")
		req.ChatRequest.Provider = schemas.OpenAI
		req.ChatRequest.Model = "gpt-5.6-sol"

		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		d := details(req, 1)
		if len(d) != 1 {
			t.Fatalf("expected the detail to survive for OpenAI, got %d", len(d))
		}
		if d[0].Signature != nil {
			t.Errorf("expected the signature to be cleared, got %q", *d[0].Signature)
		}
		if d[0].Text == nil || *d[0].Text != "planning the run" {
			t.Errorf("expected the reasoning text to survive, got %+v", d[0].Text)
		}
	})
}

// The Gemini chat converter also replays a tool call's signature from
// extra_content.google.thought_signature, so the strip has to remove it there too.
func TestStripUnverifiableReasoning_ChatToolCallExtraContent(t *testing.T) {
	original := json.RawMessage(`{"google":{"thought_signature":"c2ln","other":true}}`)
	toolCalls := []schemas.ChatAssistantMessageToolCall{
		{ID: schemas.Ptr("call_1"), ExtraContent: original},
		{ID: schemas.Ptr("call_2")},
	}
	req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-3.6-flash",
		Input: []schemas.ChatMessage{{
			Role:                 schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: toolCalls},
		}},
	}}

	if !stripUnverifiableReasoning(nil, req) {
		t.Fatal("expected the strip to report a change")
	}
	got := req.ChatRequest.Input[0].ChatAssistantMessage.ToolCalls[0].ExtraContent
	if string(got) != `{"google":{"other":true}}` {
		t.Errorf("expected only thought_signature to be removed, got %s", got)
	}
	if string(toolCalls[0].ExtraContent) != `{"google":{"thought_signature":"c2ln","other":true}}` {
		t.Errorf("expected the caller's extra_content to be untouched, got %s", toolCalls[0].ExtraContent)
	}
	if stripUnverifiableReasoning(nil, req) {
		t.Error("expected no change on a second pass")
	}
}

// TestStripUnverifiableReasoning_ResponsesContentBlockSignature covers the second half
// of the gap: even on the Responses shape the strip only cleared
// ResponsesReasoning.EncryptedContent, never a reasoning content block's signature.
func TestStripUnverifiableReasoning_ResponsesContentBlockSignature(t *testing.T) {
	req := newEncryptedReasoningRequest("ciphertext")
	req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil
	req.ResponsesRequest.Input[1].Content = &schemas.ResponsesMessageContent{
		ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{
				Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
				Text:      schemas.Ptr("planning the run"),
				Signature: schemas.Ptr("ErUBCkYIBRgCKkD..."),
			},
		},
	}

	if !stripUnverifiableReasoning(nil, req) {
		t.Fatal("expected the strip to report a change for a content-block signature")
	}
	blocks := req.ResponsesRequest.Input[1].Content.ContentBlocks
	if len(blocks) != 1 {
		t.Fatalf("expected the block to survive, got %d", len(blocks))
	}
	if blocks[0].Signature != nil {
		t.Errorf("expected the signature to be cleared, got %q", *blocks[0].Signature)
	}
	if blocks[0].Text == nil || *blocks[0].Text != "planning the run" {
		t.Errorf("expected the reasoning text to survive, got %+v", blocks[0].Text)
	}
}

// TestStripUnverifiableReasoning_ResponsesContentBlockEncryptedContent covers the other
// unverifiable field the content block models. ResponsesMessageContentBlock carries both
// Signature and EncryptedContent, so clearing only the signature leaves a block-only
// encrypted payload on the retry -- which earns the same refusal the strip exists to avoid.
func TestStripUnverifiableReasoning_ResponsesContentBlockEncryptedContent(t *testing.T) {
	req := newEncryptedReasoningRequest("ciphertext")
	req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil
	req.ResponsesRequest.Input[1].Content = &schemas.ResponsesMessageContent{
		ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{
				Type:             schemas.ResponsesOutputMessageContentTypeReasoning,
				Text:             schemas.Ptr("planning the run"),
				EncryptedContent: schemas.Ptr("gAAAAABn..."),
			},
		},
	}

	if !stripUnverifiableReasoning(nil, req) {
		t.Fatal("expected the strip to report a change for a content-block encrypted_content")
	}
	blocks := req.ResponsesRequest.Input[1].Content.ContentBlocks
	if len(blocks) != 1 {
		t.Fatalf("expected the block to survive, got %d", len(blocks))
	}
	if blocks[0].EncryptedContent != nil {
		t.Errorf("expected encrypted_content to be cleared, got %q", *blocks[0].EncryptedContent)
	}
	if blocks[0].Text == nil || *blocks[0].Text != "planning the run" {
		t.Errorf("expected the reasoning text to survive, got %+v", blocks[0].Text)
	}
}

// TestStripUnverifiableReasoning_ResponsesContentBlockBothFields pins that one pass clears
// both carriers. Clearing them in separate passes would still need two upstream calls to
// heal, and the strip only gets one retry.
func TestStripUnverifiableReasoning_ResponsesContentBlockBothFields(t *testing.T) {
	req := newEncryptedReasoningRequest("ciphertext")
	req.ResponsesRequest.Input[1].ResponsesReasoning.EncryptedContent = nil
	req.ResponsesRequest.Input[1].Content = &schemas.ResponsesMessageContent{
		ContentBlocks: []schemas.ResponsesMessageContentBlock{
			{
				Type:             schemas.ResponsesOutputMessageContentTypeReasoning,
				Text:             schemas.Ptr("planning the run"),
				Signature:        schemas.Ptr("ErUBCkYIBRgCKkD..."),
				EncryptedContent: schemas.Ptr("gAAAAABn..."),
			},
		},
	}

	if !stripUnverifiableReasoning(nil, req) {
		t.Fatal("expected the strip to report a change")
	}
	blocks := req.ResponsesRequest.Input[1].Content.ContentBlocks
	if len(blocks) != 1 {
		t.Fatalf("expected the block to survive, got %d", len(blocks))
	}
	if blocks[0].Signature != nil {
		t.Errorf("expected the signature to be cleared, got %q", *blocks[0].Signature)
	}
	if blocks[0].EncryptedContent != nil {
		t.Errorf("expected encrypted_content to be cleared, got %q", *blocks[0].EncryptedContent)
	}
}

// TestStripUnverifiableReasoning_RawContentBlockCarriers is the raw-body half of the same
// rule. The passthrough path used to key entirely off a top-level encrypted_content, so an
// item whose only carrier was a content-block signature -- replayed Anthropic thinking --
// was forwarded verbatim AND reported as no-change, which meant the one fail-soft retry
// never fired at all on this path even though the typed path heals the identical request.
func TestStripUnverifiableReasoning_RawContentBlockCarriers(t *testing.T) {
	t.Run("content block signature with no top-level encrypted_content", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[],"content":[` +
			`{"type":"reasoning_text","text":"planning","signature":"ErUBCkYIBRgCKkD...","unmodeled_field":7}` +
			`]}` +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected a content-block signature alone to be rewritten on the raw path")
		}

		body := string(req.ResponsesRequest.RawRequestBody)
		if strings.Contains(body, "signature") {
			t.Errorf("expected the content-block signature to be gone, got %s", body)
		}
		if !strings.Contains(body, `"planning"`) {
			t.Errorf("expected the reasoning text to survive, got %s", body)
		}
		if !strings.Contains(body, `"unmodeled_field":7`) {
			t.Errorf("expected fields Bifrost does not model to survive, got %s", body)
		}
		if !strings.Contains(body, `"store":false`) || !strings.Contains(body, `"run the tests"`) {
			t.Errorf("expected the rest of the body to be untouched, got %s", body)
		}
	})

	t.Run("content block encrypted_content with no top-level encrypted_content", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"content":[` +
			`{"type":"reasoning_text","text":"planning","encrypted_content":"gAAAAABn..."}` +
			`]}` +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected a content-block encrypted_content alone to be rewritten on the raw path")
		}

		body := string(req.ResponsesRequest.RawRequestBody)
		if strings.Contains(body, "encrypted_content") {
			t.Errorf("expected the content-block encrypted_content to be gone, got %s", body)
		}
		if !strings.Contains(body, `"summary_text"`) {
			t.Errorf("expected the summary to survive, got %s", body)
		}
	})

	t.Run("leaves an item with no carrier untouched", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)

		req := newEncryptedReasoningRequest("ciphertext")
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-5.6-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` +
			`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"planning"}],"content":[` +
			`{"type":"reasoning_text","text":"planning"}` +
			`]}` +
			`],"store":false}`)
		before := string(req.ResponsesRequest.RawRequestBody)

		if stripResponsesEncryptedContent(ctx, req) {
			t.Error("expected no change to be claimed when nothing unverifiable is present")
		}
		if body := string(req.ResponsesRequest.RawRequestBody); body != before {
			t.Errorf("expected the body to be untouched, got %s", body)
		}
	})
}

// codexSubagentTask is the task text of a Codex multi_agent v1 agent_message, as recorded
// in a subagent's rollout.
const codexSubagentTask = "Message Type: NEW_TASK\nTask: count the primes below 3000 with a python one-liner."

// newCodexSubagentRequest replays a Codex multi_agent v1 subagent thread: a reasoning item
// minted elsewhere plus the parent's agent_message, whose content[1] is a block of type
// "encrypted_content" that holds nothing but that field. This is the shape behind the
// customer's "Missing required parameter: 'input[N].content[1].encrypted_content'".
func newCodexSubagentRequest() *schemas.BifrostRequest {
	req := newEncryptedReasoningRequest("gAAAAABqc9R3ciphertext")
	req.ResponsesRequest.Provider = schemas.Azure
	req.ResponsesRequest.Model = "gpt-6.1-sol"
	req.ResponsesRequest.Input = append(req.ResponsesRequest.Input, schemas.ResponsesMessage{
		ID:        new("amsg_01a1b1cb-5066-7ae0-84b2-c089317668d9"),
		Type:      new(schemas.ResponsesMessageType("agent_message")),
		Author:    []byte(`"/root"`),
		Recipient: []byte(`"/root/count_primes"`),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: new(codexSubagentTask)},
				{Type: schemas.ResponsesMessageContentBlockType("encrypted_content"), EncryptedContent: new("gAAAAABq7gb9jLud3Rg2")},
			},
		},
	})
	return req
}

func missingBlockEncryptedContentError(itemIdx, blockIdx int) *schemas.BifrostError {
	param := "input[" + strconv.Itoa(itemIdx) + "].content[" + strconv.Itoa(blockIdx) + "].encrypted_content"
	return &schemas.BifrostError{
		StatusCode: new(400),
		Error: &schemas.ErrorField{
			Type:    new("invalid_request_error"),
			Code:    new("missing_required_parameter"),
			Message: "Missing required parameter: '" + param + "'.",
			Param:   param,
		},
	}
}

// TestExecuteRequestWithRetries_CodexSubagentEncryptedContentBlock reproduces ticket 11340
// end to end. Turn N ran on Azure East and turn N+1 on Azure West, so West refuses East's
// ciphertext and the fail-soft strip retries. The strip used to blank encrypted_content on
// the agent_message's "encrypted_content" block, which is nothing but that field, and Azure
// answered the retry with missing_required_parameter -- the error the client saw. The block
// must be dropped whole instead; it carries no text, so nothing visible is lost.
func TestExecuteRequestWithRetries_CodexSubagentEncryptedContentBlock(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newCodexSubagentRequest()

	callCount := 0
	var retryInput []schemas.ResponsesMessage
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", encryptedContentError()
		}
		retryInput = req.ResponsesRequest.Input
		// Mirror Azure's validation: an "encrypted_content" block must carry the field.
		for i, item := range retryInput {
			if item.Content == nil {
				continue
			}
			for j, block := range item.Content.ContentBlocks {
				if block.Type == "encrypted_content" && block.EncryptedContent == nil {
					return "", missingBlockEncryptedContentError(i, j)
				}
			}
		}
		return "success", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.Azure, "gpt-6.1-sol", req, logger)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %q", err.Error.Message)
	}
	if result != "success" || callCount != 2 {
		t.Fatalf("expected success on attempt 2, got %q after %d attempts", result, callCount)
	}
	if len(retryInput) != 3 {
		t.Fatalf("expected the user, reasoning and agent_message items to survive, got %d", len(retryInput))
	}
	agent := retryInput[2]
	blocks := agent.Content.ContentBlocks
	if len(blocks) != 1 || blocks[0].Text == nil || *blocks[0].Text != codexSubagentTask {
		t.Fatalf("expected only the task text block to survive, got %+v", blocks)
	}
	if string(agent.Author) != `"/root"` || string(agent.Recipient) != `"/root/count_primes"` {
		t.Errorf("expected author and recipient to survive, got %s / %s", agent.Author, agent.Recipient)
	}
}

// TestStripUnverifiableReasoning_EncryptedContentBlockOnly pins the scope of the drop: only a
// block of type "encrypted_content" goes whole. Any other block keeps its text and loses the
// field, as before, so no visible history is removed.
func TestStripUnverifiableReasoning_EncryptedContentBlockOnly(t *testing.T) {
	t.Run("drops the encrypted_content block and keeps its sibling", func(t *testing.T) {
		req := newCodexSubagentRequest()
		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		blocks := req.ResponsesRequest.Input[2].Content.ContentBlocks
		if len(blocks) != 1 || blocks[0].Type != schemas.ResponsesInputMessageContentBlockTypeText {
			t.Fatalf("expected only the input_text block to survive, got %+v", blocks)
		}
	})

	t.Run("drops an item left with no blocks", func(t *testing.T) {
		req := newCodexSubagentRequest()
		item := &req.ResponsesRequest.Input[2]
		item.Content.ContentBlocks = item.Content.ContentBlocks[1:]
		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		if got := len(req.ResponsesRequest.Input); got != 2 {
			t.Fatalf("expected the emptied agent_message to be dropped, got %d items", got)
		}
	})

	t.Run("keeps a text block that carries encrypted_content", func(t *testing.T) {
		req := newCodexSubagentRequest()
		blocks := req.ResponsesRequest.Input[2].Content.ContentBlocks
		blocks[0].EncryptedContent = new("gAAAAABtextblock")
		if !stripUnverifiableReasoning(nil, req) {
			t.Fatal("expected the strip to report a change")
		}
		got := req.ResponsesRequest.Input[2].Content.ContentBlocks
		if len(got) != 1 || got[0].Text == nil || *got[0].Text != codexSubagentTask {
			t.Fatalf("expected the text block to survive, got %+v", got)
		}
		if got[0].EncryptedContent != nil {
			t.Errorf("expected encrypted_content to be cleared from the text block, got %q", *got[0].EncryptedContent)
		}
	})
}

// TestStripUnverifiableReasoning_RawEncryptedContentBlock is the passthrough half (Codex on
// /openai/v1/responses with the raw body forwarded).
func TestStripUnverifiableReasoning_RawEncryptedContentBlock(t *testing.T) {
	rawCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		return ctx
	}
	agentMessage := func(content string) string {
		return `{"type":"agent_message","id":"amsg_1","author":"/root","recipient":"/root/count_primes",` +
			`"content":[` + content + `],"internal_chat_message_metadata_passthrough":{"turn_id":"t1"}}`
	}
	taskBlock := `{"type":"input_text","text":"count the primes"}`
	cipherBlock := `{"type":"encrypted_content","encrypted_content":"gAAAAABq7gb9"}`

	t.Run("drops the block and keeps its sibling and unmodeled fields", func(t *testing.T) {
		req := newCodexSubagentRequest()
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-6.1-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` + agentMessage(taskBlock+","+cipherBlock) +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(rawCtx(), req) {
			t.Fatal("expected the raw strip to report a change")
		}
		body := req.ResponsesRequest.RawRequestBody
		content := gjson.GetBytes(body, "input.1.content")
		if len(content.Array()) != 1 || content.Get("0.type").Str != "input_text" {
			t.Errorf("expected only the input_text block to survive, got %s", content.Raw)
		}
		if gjson.GetBytes(body, "input.1.author").Str != "/root" || !gjson.GetBytes(body, "input.1.internal_chat_message_metadata_passthrough").Exists() {
			t.Errorf("expected author and unmodeled fields to survive, got %s", body)
		}
	})

	t.Run("drops an item left with no blocks", func(t *testing.T) {
		req := newCodexSubagentRequest()
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gpt-6.1-sol","input":[` +
			`{"type":"message","role":"user","content":"run the tests"},` + agentMessage(cipherBlock) +
			`],"store":false}`)

		if !stripResponsesEncryptedContent(rawCtx(), req) {
			t.Fatal("expected the raw strip to report a change")
		}
		if n := len(gjson.GetBytes(req.ResponsesRequest.RawRequestBody, "input").Array()); n != 1 {
			t.Errorf("expected the emptied agent_message to be dropped, got %d items: %s", n, req.ResponsesRequest.RawRequestBody)
		}
	})
}

// TestStripChatUnverifiableReasoning_AnthropicRawBody covers the raw-passthrough half of
// the chat shape. /v1/messages is the drop-in route a signature-replaying router most
// often arrives on, and it sets BifrostContextKeyUseRawRequestBody -- so the typed strip
// never sees the payload, the strip reported no change, and the client got the same 400
// the fail-soft exists to absorb.
func TestStripChatUnverifiableReasoning_AnthropicRawBody(t *testing.T) {
	anthropicCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
		return ctx
	}

	t.Run("removes the thinking block and leaves the rest of the body alone", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")
		req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"planning the run","signature":"ErUBCkYIBRgCKkD...","unmodeled_field":7},` +
			`{"type":"text","text":"On it."}` +
			`]},` +
			`{"role":"user","content":"now ship it"},` +
			`{"role":"assistant","content":[{"type":"text","text":"Shipped."}]},` +
			`{"role":"user","content":"thanks"}` +
			`],"max_tokens":1024}`)

		if !stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Fatal("expected the raw Anthropic body to be rewritten")
		}

		body := string(req.ChatRequest.RawRequestBody)
		// The whole block goes: signature, prose and the fields Bifrost does not model.
		// Anthropic refuses a thinking block whose signature it cannot verify, so there
		// is nothing in it left to keep.
		for _, gone := range []string{"ErUBCkYIBRgCKkD", `"planning the run"`, `"unmodeled_field":7`} {
			if strings.Contains(body, gone) {
				t.Errorf("expected %s to be gone with the block, got %s", gone, body)
			}
		}
		if !strings.Contains(body, `"On it."`) {
			t.Errorf("expected the turn's own reply to survive, got %s", body)
		}
		if !strings.Contains(body, `"max_tokens":1024`) || !strings.Contains(body, `"run the tests"`) {
			t.Errorf("expected the rest of the body to be untouched, got %s", body)
		}
	})

	t.Run("drops a redacted_thinking block whose data is the whole payload", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("sig")
		req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[` +
			`{"type":"redacted_thinking","data":"EroBCkYIBRgCKkDdeadbeef"},` +
			`{"type":"text","text":"On it."}` +
			`]},` +
			// A later turn follows, so the fixture covers a payload that is not in the
			// last assistant message either.
			`{"role":"user","content":"now ship it"},` +
			`{"role":"assistant","content":[{"type":"text","text":"Shipped."}]},` +
			`{"role":"user","content":"thanks"}` +
			`],"max_tokens":1024}`)

		if !stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Fatal("expected the redacted_thinking block to be removed")
		}

		body := string(req.ChatRequest.RawRequestBody)
		if strings.Contains(body, "redacted_thinking") || strings.Contains(body, "deadbeef") {
			t.Errorf("expected the redacted block and its data to be gone, got %s", body)
		}
		if !strings.Contains(body, `"On it."`) {
			t.Errorf("expected the assistant's own text to survive, got %s", body)
		}
	})

	t.Run("leaves a turn that would be emptied untouched", func(t *testing.T) {
		// A redacted-only assistant turn cannot be healed by removal: dropping the block
		// leaves an empty content array, which Anthropic rejects, and dropping the whole
		// message would break user/assistant alternation. Reporting no change is the
		// truthful answer -- the caller spends an upstream call on a true.
		req := newThinkingSignatureChatRequest("sig")
		raw := `{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[{"type":"redacted_thinking","data":"EroBdeadbeef"}]}` +
			`],"max_tokens":1024}`
		req.ChatRequest.RawRequestBody = []byte(raw)

		if stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Error("expected no change to be claimed when the turn cannot be rewritten")
		}
		if string(req.ChatRequest.RawRequestBody) != raw {
			t.Errorf("expected the body to be untouched, got %s", req.ChatRequest.RawRequestBody)
		}
	})

	t.Run("reports no change when nothing is unverifiable", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("sig")
		raw := `{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[{"type":"text","text":"On it."}]}` +
			`],"max_tokens":1024}`
		req.ChatRequest.RawRequestBody = []byte(raw)

		if stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Error("expected no change for a body carrying no thinking blocks")
		}
		if string(req.ChatRequest.RawRequestBody) != raw {
			t.Errorf("expected the body to be untouched, got %s", req.ChatRequest.RawRequestBody)
		}
	})

	t.Run("declines a dialect it cannot parse", func(t *testing.T) {
		// Gemini also enables raw chat passthrough, but its thought_signature rides inside
		// parts[*] on a generateContent body. Rewriting it with the Anthropic field paths
		// would corrupt the request, so the strip keeps returning false there.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "genai")

		req := newThinkingSignatureChatRequest("sig")
		raw := `{"contents":[{"role":"model","parts":[{"text":"planning","thoughtSignature":"abc"}]}]}`
		req.ChatRequest.RawRequestBody = []byte(raw)

		if stripUnverifiableReasoning(ctx, req) {
			t.Error("expected no change to be claimed for an unsupported raw dialect")
		}
		if string(req.ChatRequest.RawRequestBody) != raw {
			t.Errorf("expected the body to be untouched, got %s", req.ChatRequest.RawRequestBody)
		}
	})

	t.Run("declines large payload mode even on the anthropic dialect", func(t *testing.T) {
		ctx := anthropicCtx()
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)

		req := newThinkingSignatureChatRequest("sig")
		raw := `{"messages":[{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"x","signature":"sig"}]}]}`
		req.ChatRequest.RawRequestBody = []byte(raw)

		if stripUnverifiableReasoning(ctx, req) {
			t.Error("expected no change when the body streams past core unparsed")
		}
	})

	// A thinking block is deleted, never emptied. Anthropic verifies the signature on
	// every turn it appears in and refuses a blanked one with "messages.N.content.M:
	// Invalid `signature` in `thinking` block", so the rewrite that kept the prose spent
	// the retry turning an accepted request into a refused one. Removal is accepted on
	// every turn, the latest included.
	// https://platform.claude.com/docs/en/build-with-claude/thinking#preserving-thinking-blocks

	t.Run("removes the block rather than blanking its signature", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")
		req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"planning the run","signature":"ErUBCkYIBRgCKkD..."},` +
			`{"type":"text","text":"On it."}` +
			`]}` +
			`],"max_tokens":1024}`)

		if !stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Fatal("expected the latest assistant turn to be rewritten too")
		}
		body := string(req.ChatRequest.RawRequestBody)
		if strings.Contains(body, `"signature"`) || strings.Contains(body, `"type":"thinking"`) {
			t.Errorf("expected the thinking block to be gone entirely, got %s", body)
		}
		if !strings.Contains(body, `"On it."`) {
			t.Errorf("expected the turn's own text to survive, got %s", body)
		}
	})

	t.Run("removes redacted_thinking beside a tool call", func(t *testing.T) {
		// A tool-result round trip ends on a user message, so the assistant turn carrying
		// the payload sits at index 1 rather than at the end.
		req := newThinkingSignatureChatRequest("sig")
		req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"what is the weather in Paris?"},` +
			`{"role":"assistant","content":[` +
			`{"type":"redacted_thinking","data":"EroBCkYIBRgCKkDdeadbeef"},` +
			`{"type":"tool_use","id":"toolu_01","name":"get_weather","input":{"city":"Paris"}}` +
			`]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"20C, sunny"}]}` +
			`],"max_tokens":1024}`)

		if !stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Fatal("expected the redacted block to be removed")
		}
		body := string(req.ChatRequest.RawRequestBody)
		if strings.Contains(body, "deadbeef") {
			t.Errorf("expected the redacted payload to be gone, got %s", body)
		}
		// The tool call has to survive or the tool_result behind it is orphaned.
		if !strings.Contains(body, `"toolu_01"`) {
			t.Errorf("expected the tool_use block to survive, got %s", body)
		}
	})

	t.Run("rewrites every assistant turn, not just one", func(t *testing.T) {
		req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")
		req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"planning the run","signature":"ErUBCkYIBRgCKkD..."},` +
			`{"type":"redacted_thinking","data":"EroBCkYIBRgCKkDdeadbeef"},` +
			`{"type":"text","text":"On it."}` +
			`]},` +
			`{"role":"user","content":"now ship it"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"planning the ship","signature":"EskCCpsBCBEYlater"},` +
			`{"type":"text","text":"Shipped."}` +
			`]},` +
			`{"role":"user","content":"thanks"}` +
			`],"max_tokens":1024}`)

		if !stripUnverifiableReasoning(anthropicCtx(), req) {
			t.Fatal("expected the assistant turns to be rewritten")
		}

		body := string(req.ChatRequest.RawRequestBody)
		for _, payload := range []string{"ErUBCkYIBRgCKkD", "deadbeef", "EskCCpsBCBEYlater"} {
			if strings.Contains(body, payload) {
				t.Errorf("expected %q to be gone, got %s", payload, body)
			}
		}
		if !strings.Contains(body, `"On it."`) || !strings.Contains(body, `"Shipped."`) {
			t.Errorf("expected both turns' own text to survive, got %s", body)
		}
	})
}

// TestExecuteRequestWithRetries_HealsThinkingSignatureOnRawAnthropicChat is the
// consequence test for the raw path: the rewrite only matters if the retry it gates
// actually reaches the upstream with the signature blanked.
func TestExecuteRequestWithRetries_HealsThinkingSignatureOnRawAnthropicChat(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")
	req.ChatRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5","messages":[` +
		`{"role":"user","content":"run the tests"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"planning the run","signature":"ErUBCkYIBRgCKkD..."},` +
		// A turn always says something of its own beside the thinking. Removing the only
		// block would leave an empty content array, which Anthropic rejects, so the
		// rewrite declines on a thinking-only turn rather than corrupt the request.
		`{"type":"text","text":"On it."}` +
		`]},` +
		`{"role":"user","content":"now ship it"},` +
		`{"role":"assistant","content":[{"type":"text","text":"Shipped."}]},` +
		`{"role":"user","content":"thanks"}` +
		`],"max_tokens":1024}`)

	callCount := 0
	var secondAttemptBody string
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", thinkingSignatureError()
		}
		secondAttemptBody = string(req.ChatRequest.RawRequestBody)
		return "success", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ChatCompletionRequest, schemas.Anthropic, "claude-sonnet-5", req, logger)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
	}
	if strings.Contains(secondAttemptBody, "ErUBCkYIBRgCKkD") || strings.Contains(secondAttemptBody, `"planning the run"`) {
		t.Errorf("the retry still carried the refused thinking block: %s", secondAttemptBody)
	}
	if !strings.Contains(secondAttemptBody, `"On it."`) {
		t.Errorf("expected the turn's own reply to survive into the retry, got %s", secondAttemptBody)
	}
}

// TestExecuteRequestWithRetries_HealsRedactedThinkingOnRawAnthropicResponses pins the Claude
// Code passthrough route: /anthropic/v1/messages is typed as a Responses request but its raw
// body is an Anthropic messages array, which the Responses `input` stripper never finds.
func TestExecuteRequestWithRetries_HealsRedactedThinkingOnRawAnthropicResponses(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := &schemas.BifrostRequest{
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic,
			Model:    "claude-sonnet-5-5",
			Input: []schemas.ResponsesMessage{{
				Role:    new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: new("continue")},
			}},
		},
	}
	req.ResponsesRequest.RawRequestBody = []byte(`{"model":"claude-sonnet-5-5","messages":[` +
		`{"role":"user","content":"run the tests"},` +
		`{"role":"assistant","content":[` +
		`{"type":"redacted_thinking","data":"brid_rs_abc|gAAAAABforeign"},` +
		`{"type":"text","text":"On it."}` +
		`]},` +
		`{"role":"user","content":"continue"}` +
		`],"max_tokens":1024,"stream":true}`)

	status := 400
	callCount := 0
	var secondAttemptBody string
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", &schemas.BifrostError{
				StatusCode: &status,
				Error:      &schemas.ErrorField{Message: "messages.1.content.0: Invalid `data` in `redacted_thinking` block"},
			}
		}
		secondAttemptBody = string(req.ResponsesRequest.RawRequestBody)
		return "success", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesStreamRequest, schemas.Anthropic, "claude-sonnet-5-5", req, logger)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
	}
	if strings.Contains(secondAttemptBody, "redacted_thinking") || strings.Contains(secondAttemptBody, "gAAAAABforeign") {
		t.Errorf("the retry still carried the refused redacted_thinking block: %s", secondAttemptBody)
	}
	if !strings.Contains(secondAttemptBody, `"On it."`) || !strings.Contains(secondAttemptBody, `"stream":true`) {
		t.Errorf("expected the rest of the body to survive into the retry, got %s", secondAttemptBody)
	}
}

// TestExecuteRequestWithRetries_HealsThinkingSignatureOnChatShape is the consequence
// test: the predicate answering correctly only matters if the retry it gates actually
// reaches the upstream with the signature removed.
func TestExecuteRequestWithRetries_HealsThinkingSignatureOnChatShape(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newThinkingSignatureChatRequest("ErUBCkYIBRgCKkD...")

	callCount := 0
	var secondAttemptInput []schemas.ChatMessage
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", thinkingSignatureError()
		}
		secondAttemptInput = req.ChatRequest.Input
		return "success", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ChatCompletionRequest, schemas.Anthropic, "claude-sonnet-5", req, logger)

	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "success" {
		t.Fatalf("expected 'success', got %q", result)
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (original + stripped retry), got %d", callCount)
	}
	if len(secondAttemptInput) != 4 {
		t.Fatalf("expected every message to survive, got %d", len(secondAttemptInput))
	}
	// Every assistant turn is rewritten, the latest included: Anthropic refuses a
	// signature-less thinking block wherever it sits, so the only rewrite that reaches
	// a 200 is removing them all. The messages themselves keep their own content.
	for _, i := range []int{1, 3} {
		if got := len(secondAttemptInput[i].ChatAssistantMessage.ReasoningDetails); got != 0 {
			t.Errorf("message %d: expected the reasoning detail to be gone from the retry, got %d", i, got)
		}
		if secondAttemptInput[i].Content == nil || secondAttemptInput[i].Content.ContentStr == nil {
			t.Errorf("message %d: expected the assistant's own reply to survive", i)
		}
	}
}

// newAnthropicThinkingResponsesRequest is the shape an Anthropic-dialect client replays
// through the Responses path: /anthropic/v1/messages with a Bedrock-served Claude model
// takes no passthrough (isClaudeModel excludes Bedrock), so the turn arrives as
// Responses items and leaves through the Bedrock Converse converter.
//
// Two assistant turns, each a reasoning item plus a tool call, separated by the tool
// result that ends the first. Items 1-2 are the earlier turn and items 4-5 the latest;
// both reasoning items have to go, which is what the tests assert.
func newAnthropicThinkingResponsesRequest() *schemas.BifrostRequest {
	reasoning := func(id, text, signature string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			ID:   schemas.Ptr(id),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
					Text:      schemas.Ptr(text),
					Signature: schemas.Ptr(signature),
				}},
			},
		}
	}
	toolCall := func(callID string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    schemas.Ptr(callID),
				Name:      schemas.Ptr("bash"),
				Arguments: schemas.Ptr(`{}`),
			},
		}
	}

	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-opus-5",
			Input: []schemas.ResponsesMessage{
				{
					Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("refactor this")},
				},
				reasoning("rs_earlier", "planning the refactor", "SIG_EARLIER"),
				toolCall("toolu_earlier"),
				{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("toolu_earlier"),
						Output: &schemas.ResponsesToolMessageOutputStruct{
							ResponsesToolCallOutputStr: schemas.Ptr("done"),
						},
					},
				},
				reasoning("rs_latest", "planning the edit", "SIG_LATEST"),
				toolCall("toolu_latest"),
				{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("toolu_latest"),
						Output: &schemas.ResponsesToolMessageOutputStruct{
							ResponsesToolCallOutputStr: schemas.Ptr("done"),
						},
					},
				},
			},
		},
	}
}

// TestStripResponsesEncryptedContent_AnthropicDropsWholeReasoningBlocks is the
// regression test for the reported defect.
//
// The strip used to blank the signature and keep the thinking prose. Measured against
// the live Anthropic API, that is the one rewrite the upstream refuses: the same
// two-turn tool loop replays 200 untouched, 400 with signatures blanked
// ("messages.1.content.0: Invalid `signature` in `thinking` block") on the earlier turn
// as readily as the latest, and 200 again once the blocks are removed whole. So the
// fail-soft was spending its one retry to turn a request the API accepts into one it
// refuses.
func TestStripResponsesEncryptedContent_AnthropicDropsWholeReasoningBlocks(t *testing.T) {
	req := newAnthropicThinkingResponsesRequest()

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected the replayed reasoning to be strippable")
	}

	for i, item := range req.ResponsesRequest.Input {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning {
			t.Errorf("item %d: reasoning item survived; Anthropic refuses a signature-less thinking block", i)
		}
		if item.Content == nil {
			continue
		}
		for j, block := range item.Content.ContentBlocks {
			if block.Signature != nil {
				t.Errorf("item %d block %d: signature survived as %q", i, j, *block.Signature)
			}
		}
	}

	// Everything that is not reasoning still has to reach the retry: the turns either
	// side of a deleted thinking block are what keeps the conversation coherent.
	if got := len(req.ResponsesRequest.Input); got != 5 {
		t.Errorf("expected the 2 user turns, 2 tool calls and 1 tool result to survive, got %d items", got)
	}
}

// A redacted_thinking block replays as a reasoning item carrying only
// encrypted_content. It goes the same way as a signed thinking block: there is no
// verifiable half left to keep.
func TestStripResponsesEncryptedContent_AnthropicDropsRedactedThinking(t *testing.T) {
	req := newAnthropicThinkingResponsesRequest()
	req.ResponsesRequest.Input[4] = schemas.ResponsesMessage{
		ID:   schemas.Ptr("rs_latest"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary:          []schemas.ResponsesReasoningSummary{},
			EncryptedContent: schemas.Ptr("REDACTED_BLOB"),
		},
	}

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected the redacted item to be strippable")
	}
	for i, item := range req.ResponsesRequest.Input {
		if item.ResponsesReasoning != nil && item.ResponsesReasoning.EncryptedContent != nil {
			t.Errorf("item %d still carries the redacted payload", i)
		}
	}
}

// The summary is the visible half of the same block -- on Anthropic it replays as the
// thinking text the refused signature signed, so it cannot outlive the signature the
// way an OpenAI summary can.
func TestStripResponsesEncryptedContent_AnthropicDropsSummaryWithSignature(t *testing.T) {
	req := newAnthropicThinkingResponsesRequest()
	req.ResponsesRequest.Input[1] = schemas.ResponsesMessage{
		ID:   schemas.Ptr("rs_earlier"),
		Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
		ResponsesReasoning: &schemas.ResponsesReasoning{
			Summary: []schemas.ResponsesReasoningSummary{
				{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "planning"},
			},
			EncryptedContent: schemas.Ptr("SIG_EARLIER"),
		},
	}

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected the reasoning item to be strippable")
	}
	for i, item := range req.ResponsesRequest.Input {
		if item.ResponsesReasoning != nil && len(item.ResponsesReasoning.Summary) > 0 {
			t.Errorf("item %d kept a summary whose signature was refused", i)
		}
	}
}

// The removal is Anthropic's requirement, not a universal one. OpenAI accepts a
// reasoning summary with no encrypted_content, and the narrative is worth keeping, so
// that path still blanks the field instead of deleting the item.
func TestStripResponsesEncryptedContent_OpenAIStillKeepsTheSummary(t *testing.T) {
	req := newEncryptedReasoningRequest("ciphertext")

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected an OpenAI request's reasoning item to be stripped")
	}
	if got := len(req.ResponsesRequest.Input); got != 2 {
		t.Fatalf("expected the OpenAI reasoning item to survive, got %d items", got)
	}
	reasoning := req.ResponsesRequest.Input[1].ResponsesReasoning
	if reasoning == nil || len(reasoning.Summary) != 1 {
		t.Fatalf("expected the summary to survive for OpenAI, got %+v", reasoning)
	}
	if reasoning.EncryptedContent != nil {
		t.Errorf("expected encrypted_content to be cleared, got %q", *reasoning.EncryptedContent)
	}
}

// A message-typed item whose content was nothing but signed reasoning blocks is left
// with an empty content array once they are removed. Providers reject that outright, so
// the item has to go the same way an emptied reasoning item does -- the drop guard tests
// what survives, not what the item is called.
func TestStripResponsesEncryptedContent_DropsMessageItemEmptiedByRemoval(t *testing.T) {
	req := newAnthropicThinkingResponsesRequest()
	req.ResponsesRequest.Input[1] = schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{{
				Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
				Text:      schemas.Ptr("planning the refactor"),
				Signature: schemas.Ptr("SIG_EARLIER"),
			}},
		},
	}

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected the reasoning block to be strippable")
	}
	for i, item := range req.ResponsesRequest.Input {
		if item.Content != nil && len(item.Content.ContentBlocks) == 0 && item.Content.ContentStr == nil {
			t.Errorf("item %d was forwarded with an empty content array", i)
		}
	}
}

// The same guard must not throw away a message that merely carried a signature beside
// content of its own -- that content is the client's, and it still has something to say.
func TestStripResponsesEncryptedContent_KeepsMessageItemWithSurvivingContent(t *testing.T) {
	req := newAnthropicThinkingResponsesRequest()
	req.ResponsesRequest.Input[1] = schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
		Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{
					Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
					Text:      schemas.Ptr("planning the refactor"),
					Signature: schemas.Ptr("SIG_EARLIER"),
				},
				{Type: schemas.ResponsesOutputMessageContentTypeText, Text: schemas.Ptr("On it.")},
			},
		},
	}

	if !stripResponsesEncryptedContent(nil, req) {
		t.Fatal("expected the reasoning block to be strippable")
	}
	var kept *schemas.ResponsesMessage
	for i := range req.ResponsesRequest.Input {
		item := req.ResponsesRequest.Input[i]
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeMessage &&
			item.Role != nil && *item.Role == schemas.ResponsesInputMessageRoleAssistant {
			kept = &item
			break
		}
	}
	if kept == nil {
		t.Fatal("the assistant message was dropped even though its own text survived")
	}
	if len(kept.Content.ContentBlocks) != 1 || kept.Content.ContentBlocks[0].Text == nil ||
		*kept.Content.ContentBlocks[0].Text != "On it." {
		t.Errorf("expected only the text block to survive, got %+v", kept.Content.ContentBlocks)
	}
}

// TestStripRawAnthropicChatThinking_AllocationScaling pins the allocation shape of the
// raw Anthropic thinking strip.
//
// The loop writes messages.<i>.content through the whole request body, once per message
// it changes, and each sjson write reserialises the entire request. A long agentic
// conversation is exactly the shape that makes that expensive.
func TestStripRawAnthropicChatThinking_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(turns int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"claude-opus-4-8","messages":[`)
		for i := range turns {
			if i > 0 {
				b.WriteByte(',')
			}
			// A signed thinking block (stripped) alongside a text block that survives
			// and carries the bulk of the bytes, so both N and payload size scale.
			b.WriteString(`{"role":"assistant","content":[`)
			b.WriteString(`{"type":"thinking","thinking":"reasoning","signature":"sig"},`)
			b.WriteString(`{"type":"text","text":"`)
			b.WriteString(strings.Repeat("x", 400))
			b.WriteString(`"}]}`)
		}
		b.WriteString(`]}`)
		return b.Bytes()
	}, func(body []byte) {
		scratch := append([]byte(nil), body...)
		stripRawAnthropicChatThinking(&scratch)
	})
}

// TestStripRawResponsesEncryptedContent_AllocationScaling pins the allocation shape of
// the Responses encrypted-content strip.
//
// Its inner loop deletes content.<i>.<field> from the item being rewritten, once per
// content block per reasoning carrier field, and each delete reserialises that whole
// item. An item carrying many reasoning blocks pays that repeatedly.
func TestStripRawResponsesEncryptedContent_AllocationScaling(t *testing.T) {
	memtest.AssertAllocScaling(t, func(blocks int) []byte {
		var b bytes.Buffer
		b.WriteString(`{"model":"gpt-5","input":[{"type":"message","role":"assistant","content":[`)
		for i := range blocks {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"type":"reasoning_text","text":"`)
			b.WriteString(strings.Repeat("r", 400))
			b.WriteString(`","encrypted_content":"enc"}`)
		}
		b.WriteString(`]}]}`)
		return b.Bytes()
	}, func(body []byte) {
		scratch := append([]byte(nil), body...)
		stripRawResponsesEncryptedContent(&scratch, false, true)
	})
}

// Gemini and Vertex mint no encrypted_content: the thought signature rides on the function
// call, and Bifrost carries it inside the call id as "<id>_ts_<signature>" so it survives the
// Responses shape. A history minted on the other platform is refused with 400 "Corrupted
// thought signature.", and the strip used to find nothing to remove, report false, and let
// that 400 through unhealed (harness folder 120, pairs C1/C2). The suffix IS the token here.
const geminiSignedCallID = "call_154438_ts_AY89a18lvmxD_neXDqsyaZ8p8hQs5WEUcYCIXeXVnQlH"

func newGeminiSignedCallRequest() *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.7-flash",
			Input: []schemas.ResponsesMessage{
				{
					Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("What time is it in Tokyo?")},
				},
				{
					ID:   schemas.Ptr("fc_" + geminiSignedCallID),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    schemas.Ptr(geminiSignedCallID),
						Name:      schemas.Ptr("get_time"),
						Arguments: schemas.Ptr(`{"timezone":"Asia/Tokyo"}`),
					},
				},
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr(geminiSignedCallID),
						Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr(`{"time":"09:00 JST"}`)},
					},
				},
				{
					Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Now say OK.")},
				},
			},
		},
	}
}

func corruptedThoughtSignatureError() *schemas.BifrostError {
	return &schemas.BifrostError{
		StatusCode: schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Type:    schemas.Ptr("INVALID_ARGUMENT"),
			Code:    schemas.Ptr("400"),
			Message: "Corrupted thought signature.",
		},
	}
}

func TestStripResponsesEncryptedContent_GeminiCallIDSignature(t *testing.T) {
	t.Run("strips the _ts_ suffix from the call and its output and keeps both items", func(t *testing.T) {
		req := newGeminiSignedCallRequest()
		original := req.ResponsesRequest.Input

		if !stripResponsesEncryptedContent(nil, req) {
			t.Fatal("expected the strip to report a change: the call id carries the signature")
		}
		got := req.ResponsesRequest.Input
		if len(got) != 4 {
			t.Fatalf("expected all 4 items to survive (a tool item is never an emptied reasoning item), got %d", len(got))
		}
		for _, i := range []int{1, 2} {
			if got[i].ResponsesToolMessage == nil || got[i].ResponsesToolMessage.CallID == nil {
				t.Fatalf("item %d lost its tool message", i)
			}
			if *got[i].ResponsesToolMessage.CallID != "call_154438" {
				t.Errorf("item %d: expected the bare call id, got %q", i, *got[i].ResponsesToolMessage.CallID)
			}
		}
		if got[1].ID == nil || *got[1].ID != "fc_call_154438" {
			t.Errorf("expected the item id built from the call id to be stripped too, got %v", got[1].ID)
		}
		// The caller's structs are shared with plugins and the transport layer.
		if *original[1].ResponsesToolMessage.CallID != geminiSignedCallID || *original[1].ID != "fc_"+geminiSignedCallID {
			t.Error("the caller's input was mutated in place")
		}
	})

	t.Run("reports no change when no call id carries a signature", func(t *testing.T) {
		req := newGeminiSignedCallRequest()
		for i := range req.ResponsesRequest.Input {
			if tm := req.ResponsesRequest.Input[i].ResponsesToolMessage; tm != nil {
				tm.CallID = schemas.Ptr("call_154438")
			}
		}
		req.ResponsesRequest.Input[1].ID = schemas.Ptr("fc_call_154438")
		if stripResponsesEncryptedContent(nil, req) {
			t.Error("expected no change: a bare call id is not a token")
		}
	})

	t.Run("strips the suffix on the raw passthrough body", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		req := newGeminiSignedCallRequest()
		req.ResponsesRequest.RawRequestBody = []byte(`{"model":"gemini-3.7-flash","input":[` +
			`{"type":"message","role":"user","content":"What time is it in Tokyo?"},` +
			`{"type":"function_call","id":"fc_` + geminiSignedCallID + `","call_id":"` + geminiSignedCallID + `","name":"get_time","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"` + geminiSignedCallID + `","output":"{\"time\":\"09:00 JST\"}"},` +
			`{"type":"message","role":"user","content":"Now say OK."}` +
			`]}`)

		if !stripResponsesEncryptedContent(ctx, req) {
			t.Fatal("expected the raw strip to report a change")
		}
		body := string(req.ResponsesRequest.RawRequestBody)
		if strings.Contains(body, "_ts_") {
			t.Errorf("expected every _ts_ suffix to be gone, got %s", body)
		}
		if strings.Count(body, `"call_id":"call_154438"`) != 2 {
			t.Errorf("expected the call and its output to share the bare id, got %s", body)
		}
		if !strings.Contains(body, `"id":"fc_call_154438"`) {
			t.Errorf("expected the item id to be stripped too, got %s", body)
		}
		if !strings.Contains(body, `"output":"{\"time\":\"09:00 JST\"}"`) || !strings.Contains(body, `"name":"get_time"`) {
			t.Errorf("expected the tool items to survive with their fields, got %s", body)
		}
	})
}

// The consequence: the 400 names the token by family word, the strip now has something to
// remove, and the one fail-soft retry reaches the upstream with bare call ids.
func TestExecuteRequestWithRetries_HealsGeminiCorruptedThoughtSignature(t *testing.T) {
	config := createTestConfig(0, time.Millisecond, time.Millisecond)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
	logger := NewDefaultLogger(schemas.LogLevelError)

	req := newGeminiSignedCallRequest()
	callCount := 0
	var secondAttemptInput []schemas.ResponsesMessage
	handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
		callCount++
		if callCount == 1 {
			return "", corruptedThoughtSignatureError()
		}
		secondAttemptInput = req.ResponsesRequest.Input
		return "OK", nil
	}

	result, err := executeRequestWithRetries(ctx, config, handler, nil,
		schemas.ResponsesRequest, schemas.Gemini, "gemini-3.7-flash", req, logger)
	if err != nil {
		t.Fatalf("expected the stripped retry to succeed, got %v", err)
	}
	if result != "OK" || callCount != 2 {
		t.Fatalf("expected 2 attempts ending in OK, got %d attempts and %q", callCount, result)
	}
	for _, i := range []int{1, 2} {
		if id := *secondAttemptInput[i].ResponsesToolMessage.CallID; id != "call_154438" {
			t.Errorf("attempt 2 item %d still carries the signature: %q", i, id)
		}
	}
}

func TestStripUnverifiableReasoning_ChatShape_GeminiToolCallIDSignature(t *testing.T) {
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.7-flash",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What time is it in Tokyo?")}},
				{
					Role: schemas.ChatMessageRoleAssistant,
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ToolCalls: []schemas.ChatAssistantMessageToolCall{{
							ID:       schemas.Ptr(geminiSignedCallID),
							Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_time"), Arguments: `{"timezone":"Asia/Tokyo"}`},
						}},
					},
				},
				{
					Role:            schemas.ChatMessageRoleTool,
					ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr(geminiSignedCallID)},
					Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"time":"09:00 JST"}`)},
				},
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Now say OK.")}},
			},
		},
	}
	originalCalls := req.ChatRequest.Input[1].ChatAssistantMessage.ToolCalls
	originalTool := req.ChatRequest.Input[2].ChatToolMessage

	if !stripUnverifiableReasoning(nil, req) {
		t.Fatal("expected the strip to report a change: the tool call id carries the signature")
	}
	if id := *req.ChatRequest.Input[1].ChatAssistantMessage.ToolCalls[0].ID; id != "call_154438" {
		t.Errorf("expected the bare tool call id, got %q", id)
	}
	if id := *req.ChatRequest.Input[2].ChatToolMessage.ToolCallID; id != "call_154438" {
		t.Errorf("expected the tool result to share the bare id, got %q", id)
	}
	if *originalCalls[0].ID != geminiSignedCallID || *originalTool.ToolCallID != geminiSignedCallID {
		t.Error("the caller's messages were mutated in place")
	}

	// A second call finds nothing left and must not buy another upstream attempt.
	if stripUnverifiableReasoning(nil, req) {
		t.Error("expected no change once the ids are bare")
	}
}

// TestStripResponsesEncryptedContentKeepsToolSearchItems pins that the fail-soft strip takes the signature
// off a Google tool search item and keeps the item: the search and the definitions it loaded are history
// the next turn needs, not reasoning.
func TestStripResponsesEncryptedContentKeepsToolSearchItems(t *testing.T) {
	var input []schemas.ResponsesMessage
	for _, itemJSON := range []string{
		`{"type":"message","role":"user","content":"convert"}`,
		`{"type":"tool_search_call","call_id":"ts_1","execution":"server","status":"completed","arguments":{"function_names":["f"]},"encrypted_content":"c2ln"}`,
		`{"type":"tool_search_output","call_id":"ts_1","execution":"server","status":"completed","tools":[{"type":"function","name":"f"}],"encrypted_content":"c2ln"}`,
		`{"type":"reasoning","summary":[],"encrypted_content":"c2ln"}`,
		`{"type":"function_call","call_id":"fc_1","name":"f","arguments":"{}"}`,
	} {
		var item schemas.ResponsesMessage
		if err := schemas.Unmarshal([]byte(itemJSON), &item); err != nil {
			t.Fatal(err)
		}
		input = append(input, item)
	}
	req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-6-sol", Input: input}}
	if !stripResponsesEncryptedContent(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req) {
		t.Fatal("nothing was stripped")
	}
	var types []string
	for _, m := range req.ResponsesRequest.Input {
		types = append(types, string(*m.Type))
		raw, err := schemas.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "c2ln") {
			t.Errorf("a signature survived: %s", raw)
		}
		if m.IsVerbatimItem() {
			t.Errorf("%s is still held as the caller's bytes, so no converter can rebuild it", *m.Type)
		}
	}
	if want := []string{"message", "tool_search_call", "tool_search_output", "function_call"}; !slices.Equal(types, want) {
		t.Errorf("items = %v, want %v", types, want)
	}
	if tools := string(req.ResponsesRequest.Input[2].ToolSearchOutputTools); !strings.Contains(tools, `"f"`) {
		t.Errorf("the loaded definitions are kept, got %s", tools)
	}
}

// TestExecuteRequestWithRetries_PrefixBindingMismatchRetriesWithDropBlock pins that a thinking
// block bound to a different conversation earns one retry of the unchanged body with the
// drop-block flag set, so the builders send thinking.block_binding "drop_block" and the host
// drops only the bad block. Stripping every thinking block instead would get a 200 whose new
// block is bound to a prefix with no thinking, failing every later turn the same way. A caller
// that set its own binding, a host without the binding beta, and token counting get the 400.
func TestExecuteRequestWithRetries_PrefixBindingMismatchRetriesWithDropBlock(t *testing.T) {
	const bindingMessage = "messages.3.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set `thinking.block_binding.prefix_mismatch_behavior` to \"drop_block\". That setting requires the `thinking-binding-controls-2026-08-01` value in the `anthropic-beta` header. This block was created as the first `thinking` block after its prompt, but another one now precedes it."
	rawBody := func(thinking string) string {
		return `{"model":"claude-sonnet-5-5","messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EsgBsig1"},{"type":"text","text":"On it."}]},` +
			`{"role":"user","content":"continue"},` +
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EsgBsig2"},{"type":"text","text":"Done."}]},` +
			`{"role":"user","content":"next"}` +
			`],"max_tokens":1024,"thinking":` + thinking + `}`
	}
	input := []schemas.ResponsesMessage{{
		Role:    new(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: new("next")},
	}}
	cases := []struct {
		name         string
		provider     schemas.ModelProvider
		requestType  schemas.RequestType
		req          func() *schemas.BifrostRequest
		bothFail     bool
		wantAttempts int
	}{
		{"azure claude code raw body retries once", schemas.Azure, schemas.ResponsesStreamRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Azure, Model: "claude-sonnet-5-5", Input: input, RawRequestBody: []byte(rawBody(`{"type":"adaptive"}`))}}
		}, false, 2},
		{"bedrock typed responses retries once", schemas.Bedrock, schemas.ResponsesRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-5-5", Input: input}}
		}, false, 2},
		{"anthropic chat retries once", schemas.Anthropic, schemas.ChatCompletionRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("next")}}}}}
		}, false, 2},
		{"a retry refused again returns the 400 without a third attempt", schemas.Azure, schemas.ResponsesRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Azure, Model: "claude-sonnet-5-5", Input: input, RawRequestBody: []byte(rawBody(`{"type":"adaptive"}`))}}
		}, true, 2},
		{"caller binding in the raw body gets the 400", schemas.Azure, schemas.ResponsesStreamRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Azure, Model: "claude-sonnet-5-5", Input: input, RawRequestBody: []byte(rawBody(`{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`))}}
		}, false, 1},
		{"caller binding in a responses extra param gets the 400", schemas.Anthropic, schemas.ResponsesRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: input, Params: &schemas.ResponsesParameters{ExtraParams: map[string]interface{}{
				"thinking": map[string]interface{}{"type": "adaptive", "block_binding": map[string]interface{}{"prefix_mismatch_behavior": "error"}},
			}}}}
		}, false, 1},
		{"caller binding in a chat extra param gets the 400", schemas.Vertex, schemas.ChatCompletionStreamRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Vertex, Model: "claude-sonnet-5-5", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("next")}}}, Params: &schemas.ChatParameters{ExtraParams: map[string]interface{}{
				"thinking": map[string]interface{}{"type": "adaptive", "block_binding": map[string]interface{}{"prefix_mismatch_behavior": "error"}},
			}}}}
		}, false, 1},
		{"host without the binding beta gets the 400", schemas.OpenRouter, schemas.ResponsesRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.OpenRouter, Model: "anthropic/claude-sonnet-5-5", Input: input}}
		}, false, 1},
		{"token counting gets the 400", schemas.Anthropic, schemas.CountTokensRequest, func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{CountTokensRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-sonnet-5-5", Input: input}}
		}, false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			config := createTestConfig(0, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			if c.provider == schemas.Azure {
				ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			}
			req := c.req()
			var before string
			if req.ResponsesRequest != nil {
				before = string(req.ResponsesRequest.RawRequestBody)
			}
			attempts := 0
			var flags []bool
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				attempts++
				flag, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockRetry).(bool)
				flags = append(flags, flag)
				if attempts == 1 || c.bothFail {
					return "", &schemas.BifrostError{StatusCode: schemas.Ptr(400), Error: &schemas.ErrorField{Type: schemas.Ptr("invalid_request_error"), Message: bindingMessage}}
				}
				return "ok", nil
			}
			_, err := executeRequestWithRetries(ctx, config, handler, nil, c.requestType, c.provider, "claude-sonnet-5-5", req, NewDefaultLogger(schemas.LogLevelError))
			if attempts != c.wantAttempts {
				t.Fatalf("attempts = %d, want %d", attempts, c.wantAttempts)
			}
			if flags[0] {
				t.Errorf("the first attempt carried the drop-block flag")
			}
			if c.wantAttempts == 2 && !flags[1] {
				t.Errorf("the retry went out without the drop-block flag")
			}
			if (err == nil) != (c.wantAttempts == 2 && !c.bothFail) {
				t.Errorf("err = %v, want success only when the retry succeeds", err)
			}
			if req.ResponsesRequest != nil && string(req.ResponsesRequest.RawRequestBody) != before {
				t.Errorf("the request body was rewritten; the retry must only add the binding:\n got %s\nwant %s", req.ResponsesRequest.RawRequestBody, before)
			}
			if flag, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockRetry).(bool); flag {
				t.Errorf("the drop-block flag outlived the request; a fallback or a reused context would send drop_block on its first attempt")
			}
		})
	}
}

// TestExecuteRequestWithRetries_DropBlockRetrySkippedWhenItWouldResendUnchanged pins that the
// binding 400 earns no drop_block retry when the request's thinking config takes no binding
// (thinking.type disabled or between_tools): the retry would resend the same bytes, fail the
// same way and log a retry that never happened. The verdict follows the body actually sent: a
// typed builder records it, and a raw body is judged through the raw strip the builder ran, so a
// raw disabled that Sonnet 5.5 is sent as adaptive still retries.
func TestExecuteRequestWithRetries_DropBlockRetrySkippedWhenItWouldResendUnchanged(t *testing.T) {
	const bindingMessage = "messages.3.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."
	rawBody := func(model, thinking string) []byte {
		return []byte(`{"model":"` + model + `","max_tokens":1024,"thinking":` + thinking + `,"messages":[` +
			`{"role":"user","content":"run the tests"},` +
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EsgBsig1"},{"type":"text","text":"On it."}]},` +
			`{"role":"user","content":"next"}]}`)
	}
	input := []schemas.ResponsesMessage{{
		Role:    new(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: new("next")},
	}}
	const sonnet55, sonnet45 = "claude-sonnet-5-5", "claude-sonnet-4-5"
	for _, c := range []struct {
		name         string
		model        string
		raw          []byte
		builderNoop  bool
		wantAttempts int
	}{
		{"raw body sending between_tools", sonnet55, rawBody(sonnet55, `{"type":"between_tools"}`), false, 1},
		{"raw body sending disabled", sonnet45, rawBody(sonnet45, `{"type":"disabled"}`), false, 1},
		{"typed request its builder sent with no binding slot", sonnet55, nil, true, 1},
		{"raw disabled sent as adaptive on a model that rejects disabled still retries", sonnet55, rawBody(sonnet55, `{"type":"disabled"}`), false, 2},
		{"raw body with adaptive thinking still retries", sonnet55, rawBody(sonnet55, `{"type":"adaptive"}`), false, 2},
		{"typed request with a binding slot still retries", sonnet55, nil, false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := createTestConfig(0, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			provider := schemas.Anthropic
			req := &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: provider, Model: c.model, Input: input}}
			if c.raw != nil {
				provider = schemas.Azure
				req.ResponsesRequest.Provider = provider
				req.ResponsesRequest.RawRequestBody = c.raw
				ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
				ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			}
			attempts := 0
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				attempts++
				if attempts == 1 && c.builderNoop {
					// What the typed builder records for a sent thinking config with no binding slot.
					ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockNoop, true)
				}
				return "", &schemas.BifrostError{StatusCode: schemas.Ptr(400), Error: &schemas.ErrorField{Type: schemas.Ptr("invalid_request_error"), Message: bindingMessage}}
			}
			_, err := executeRequestWithRetries(ctx, config, handler, nil, schemas.ResponsesRequest, provider, c.model, req, NewDefaultLogger(schemas.LogLevelError))
			if attempts != c.wantAttempts {
				t.Fatalf("attempts = %d, want %d", attempts, c.wantAttempts)
			}
			if err == nil || err.Error == nil || err.Error.Message != bindingMessage {
				t.Fatalf("err = %v, want the binding 400", err)
			}
		})
	}
}

// TestExecuteRequestWithRetries_DropBlockRetryRefusedReturnsTheBindingError pins that when the
// drop_block retry is itself refused with a 400 (a host that rejects the field or its beta), the
// caller gets the original "bound to a different conversation" 400, which clients that heal act
// on, not the retry's error. A retry that fails transiently keeps its own error.
func TestExecuteRequestWithRetries_DropBlockRetryRefusedReturnsTheBindingError(t *testing.T) {
	const bindingMessage = "messages.3.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."
	for _, c := range []struct {
		name       string
		retryErr   *schemas.BifrostError
		wantStatus int
		wantMsg    string
	}{
		{"retry refused with a 400 naming thinking", &schemas.BifrostError{StatusCode: schemas.Ptr(400), Error: &schemas.ErrorField{Message: "thinking.block_binding: Extra inputs are not permitted"}}, 400, bindingMessage},
		{"retry failed upstream", &schemas.BifrostError{StatusCode: schemas.Ptr(529), Error: &schemas.ErrorField{Message: "Overloaded"}}, 529, "Overloaded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := createTestConfig(0, time.Millisecond, time.Millisecond)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyTracer, &schemas.NoOpTracer{})
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			ctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")
			body := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EsgBsig1"},{"type":"text","text":"b"}]},{"role":"user","content":"next"}],"max_tokens":1024,"thinking":{"type":"adaptive"}}`
			req := &schemas.BifrostRequest{ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Azure, Model: "claude-sonnet-5-5", Input: []schemas.ResponsesMessage{{
				Role:    new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: new("next")},
			}}, RawRequestBody: []byte(body)}}
			attempts := 0
			handler := func(_ schemas.Key) (string, *schemas.BifrostError) {
				attempts++
				if attempts == 1 {
					return "", &schemas.BifrostError{StatusCode: schemas.Ptr(400), Error: &schemas.ErrorField{Message: bindingMessage}}
				}
				return "", c.retryErr
			}
			_, err := executeRequestWithRetries(ctx, config, handler, nil, schemas.ResponsesRequest, schemas.Azure, "claude-sonnet-5-5", req, NewDefaultLogger(schemas.LogLevelError))
			if attempts != 2 {
				t.Fatalf("attempts = %d, want 2", attempts)
			}
			if err == nil || err.StatusCode == nil || *err.StatusCode != c.wantStatus || err.Error == nil || err.Error.Message != c.wantMsg {
				t.Fatalf("err = %+v, want status %d with message %q", err, c.wantStatus, c.wantMsg)
			}
			if got := string(req.ResponsesRequest.RawRequestBody); got != body {
				t.Errorf("the refused retry stripped the history; the strip-and-retry must stay off once drop_block is in play:\n got %s\nwant %s", got, body)
			}
		})
	}
}
