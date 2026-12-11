package governance

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
)

// Every Decision that refuses a request. Hand-kept: Go cannot enumerate constants.
// A missed entry surfaces at runtime as schemas.ErrorTypeOther, which is alarmed on.
var allRefusalDecisions = []Decision{
	DecisionAccessNotFound,
	DecisionAccessBlocked,
	DecisionAccessUnresolved,
	DecisionModelBlocked,
	DecisionProviderBlocked,
	DecisionRateLimited,
	DecisionTokenLimited,
	DecisionRequestLimited,
	DecisionBudgetExceeded,
	DecisionMCPToolBlocked,
}

// The status code cannot tell these apart: three decisions answer 403, and our 429
// differs from an upstream's.
func TestEveryRefusalDeclaresAnErrorType(t *testing.T) {
	for _, decision := range allRefusalDecisions {
		t.Run(string(decision), func(t *testing.T) {
			// decide is nil-safe on ctx and touches no plugin state when refusing.
			_, bifrostErr := (&GovernancePlugin{}).decide(nil, &EvaluationResult{
				Decision: decision,
				Reason:   "refused for test",
			})
			if bifrostErr == nil {
				t.Fatalf("decision %q must refuse the request with an error", decision)
			}
			if bifrostErr.ExtraFields.ErrorType == "" {
				t.Fatalf("decision %q declared no ErrorType; it will be counted as %q",
					decision, schemas.ErrorTypeOther)
			}
			got := schemas.ClassifyErrorType(bifrostErr, schemas.ChatCompletionRequest)
			if got == schemas.ErrorTypeOther {
				t.Errorf("decision %q classified as %q", decision, schemas.ErrorTypeOther)
			}
			if got != bifrostErr.ExtraFields.ErrorType {
				t.Errorf("declared %q but classified as %q; the declaration must win",
					bifrostErr.ExtraFields.ErrorType, got)
			}
		})
	}
}

// The refusal above is not a Decision: Evaluate builds it before deciding anything, when
// no credential was presented and one is required, so the loop over decisions above
// cannot reach it. Left undeclared, its 401 was inferred as provider_auth_failed,
// blaming the provider for a caller that sent no key. Driven through Evaluate, since
// that is the only place it is built.
func TestCredentialRequiredRefusalDeclaresAnErrorType(t *testing.T) {
	plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
	saveClientSettings(t, plugin.live, configstore.ClientConfig{EnforceAuthOnInference: true})

	_, bifrostErr := plugin.Evaluate(emptyCtx(), &EvaluationRequest{
		RequestType: schemas.ChatCompletionRequest,
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
	})
	if bifrostErr == nil || bifrostErr.Type == nil {
		t.Fatalf("a request presenting nothing where a credential is required must be refused")
	}
	if *bifrostErr.Type != "virtual_key_required" {
		t.Fatalf("refused as %q, want virtual_key_required", *bifrostErr.Type)
	}
	if got := bifrostErr.ExtraFields.ErrorType; got != schemas.ErrorTypePolicyAccessDenied {
		t.Errorf("declared %q, want %q", got, schemas.ErrorTypePolicyAccessDenied)
	}
	if got := schemas.ClassifyErrorType(bifrostErr, schemas.ChatCompletionRequest); got != schemas.ErrorTypePolicyAccessDenied {
		t.Errorf("classified as %q, want %q", got, schemas.ErrorTypePolicyAccessDenied)
	}
}

// Not merely non-empty: a copy-paste declaring everything policy_access_denied would
// pass the test above while making the metric useless.
func TestRefusalsDeclareTheIntendedErrorType(t *testing.T) {
	for decision, want := range map[Decision]schemas.ErrorType{
		DecisionModelBlocked:    schemas.ErrorTypePolicyModelBlocked,
		DecisionProviderBlocked: schemas.ErrorTypePolicyProviderBlocked,
		DecisionAccessNotFound:  schemas.ErrorTypePolicyAccessDenied,
		DecisionAccessBlocked:   schemas.ErrorTypePolicyAccessDenied,
		DecisionBudgetExceeded:  schemas.ErrorTypePolicyBudgetExceeded,
		DecisionRateLimited:     schemas.ErrorTypePolicyRateLimited,
		DecisionTokenLimited:    schemas.ErrorTypePolicyRateLimited,
		DecisionRequestLimited:  schemas.ErrorTypePolicyRateLimited,
		DecisionMCPToolBlocked:  schemas.ErrorTypePolicyToolBlocked,
		// Not a policy refusal: the deployment is misassembled, not the caller.
		DecisionAccessUnresolved: schemas.ErrorTypeBifrostInternal,
	} {
		_, bifrostErr := (&GovernancePlugin{}).decide(nil, &EvaluationResult{Decision: decision})
		if bifrostErr == nil {
			t.Fatalf("decision %q must refuse the request with an error", decision)
		}
		if got := bifrostErr.ExtraFields.ErrorType; got != want {
			t.Errorf("decision %q declared %q, want %q", decision, got, want)
		}
	}
}

// Logging reads a 401 declared policy_access_denied as "no caller was accepted" and stores that
// request's row without its content (refusedUnauthenticated in plugins/logging). So the pair must
// mark exactly the two identity refusals: the credential-required one built in Evaluate and
// DecisionAccessNotFound. Another decision answering with the same pair would lose an accepted
// caller's content; either of these two changing its status would store content nobody was
// accepted for.
func TestOnlyIdentityRefusalsAnswer401AccessDenied(t *testing.T) {
	unauthenticated := func(bifrostErr *schemas.BifrostError) bool {
		return bifrostErr.StatusCode != nil && *bifrostErr.StatusCode == 401 &&
			bifrostErr.ExtraFields.ErrorType == schemas.ErrorTypePolicyAccessDenied
	}
	for _, decision := range allRefusalDecisions {
		_, bifrostErr := (&GovernancePlugin{}).decide(nil, &EvaluationResult{Decision: decision})
		if bifrostErr == nil {
			t.Fatalf("decision %q must refuse the request with an error", decision)
		}
		if got, want := unauthenticated(bifrostErr), decision == DecisionAccessNotFound; got != want {
			t.Errorf("decision %q answers 401 policy_access_denied = %v, want %v", decision, got, want)
		}
	}

	plugin := newAccessTestPlugin(t, buildVKForMCPStamping([]string{"read_file"}), nil)
	saveClientSettings(t, plugin.live, configstore.ClientConfig{EnforceAuthOnInference: true})
	_, bifrostErr := plugin.Evaluate(emptyCtx(), &EvaluationRequest{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, Model: "gpt-4o"})
	if bifrostErr == nil || !unauthenticated(bifrostErr) {
		t.Fatalf("the credential-required refusal must answer 401 policy_access_denied, got %#v", bifrostErr)
	}
}

// Type still carries the raw decision, so clients matching on it keep working.
func TestRefusalStillCarriesRawDecisionInType(t *testing.T) {
	for _, decision := range allRefusalDecisions {
		_, bifrostErr := (&GovernancePlugin{}).decide(nil, &EvaluationResult{Decision: decision})
		if bifrostErr == nil || bifrostErr.Type == nil {
			t.Fatalf("decision %q lost its wire-level Type", decision)
		}
		if *bifrostErr.Type != string(decision) {
			t.Errorf("decision %q surfaced as Type %q", decision, *bifrostErr.Type)
		}
	}
}
