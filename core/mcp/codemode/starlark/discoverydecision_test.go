//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// fakeDecisions answers decision requests with answer and records each request.
type fakeDecisions struct {
	mu       sync.Mutex
	requests []*schemas.BifrostDecisionRequest
	answer   func(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError)
}

func (f *fakeDecisions) decide(ctx *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	return f.answer(ctx, req)
}

func (f *fakeDecisions) calls() []*schemas.BifrostDecisionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*schemas.BifrostDecisionRequest(nil), f.requests...)
}

// decisionAnswers builds a response with a choice distribution over ids and,
// when sufficient is set, a predicate answer.
func decisionAnswers(probabilities map[string]float64, sufficient *float64) *schemas.BifrostDecisionResponse {
	choice := schemas.DecisionAnswer{Type: schemas.DecisionTypeChoice, Name: schemas.Ptr(discoveryDecisionRelevantQuestion)}
	best := -1.0
	for id, p := range probabilities {
		choice.Probabilities = append(choice.Probabilities, schemas.DecisionProbability{Value: schemas.DecisionScalar{Str: schemas.Ptr(id)}, Probability: p})
		if p > best {
			best, choice.Choice = p, &schemas.DecisionScalar{Str: schemas.Ptr(id)}
		}
	}
	resp := &schemas.BifrostDecisionResponse{Model: "ranker", Answers: []schemas.DecisionAnswer{choice}}
	if sufficient != nil {
		resp.Answers = append(resp.Answers, schemas.DecisionAnswer{Type: schemas.DecisionTypePredicate, Name: schemas.Ptr(discoveryDecisionSufficientQuestion), Probability: sufficient})
	}
	return resp
}

// useDecisionRanker installs a decision-model ranker answered by fake; a nil
// fake leaves the decision API unset, which keeps the lexical ranking.
func useDecisionRanker(t *testing.T, mode *StarlarkCodeMode, config schemas.MCPCodeModeDiscoveryRanker, fake *fakeDecisions) *decisionDiscoveryRanker {
	t.Helper()
	if err := config.Validate(); err != nil {
		t.Fatalf("invalid ranker %+v: %v", config, err)
	}
	var decide DecisionRequestFunc
	if fake != nil {
		decide = fake.decide
	}
	mode.SetDiscoveryRanker(&config, decide)
	return mode.discoveryRanker.Load()
}

func assertLexicalFallback(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "(lexical match)") || !strings.Contains(out, "discovery ranker was not used") {
		t.Fatalf("expected lexical fallback:\n%s", out)
	}
	if paths := shortlistPaths(out); len(paths) == 0 || paths[0] != "servers/github/create_issue.pyi" {
		t.Fatalf("expected the lexical shortlist, got %v\n%s", paths, out)
	}
}

func TestListToolFilesDecisionRanker(t *testing.T) {
	fake := &fakeDecisions{answer: func(ctx *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("decision request has no deadline")
		}
		return decisionAnswers(map[string]float64{
			"servers/slack/send_message.pyi":    0.7,
			"servers/slack/search_messages.pyi": 0.2,
			"servers/github/create_issue.pyi":   0.1,
			"servers/github/search_repos.pyi":   0,
		}, schemas.Ptr(0.9)), nil
	}}
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{
		DecisionModel: "typesafe/system-one",
		Fallbacks:     []string{"openai/gpt-5-nano", "my-custom/org/model"},
	}, fake)

	out := listToolFiles(t, mode, `{"query":"tell the team the deploy finished"}`)
	paths := shortlistPaths(out)
	want := []string{"servers/slack/send_message.pyi", "servers/slack/search_messages.pyi", "servers/github/create_issue.pyi"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("expected probability order %v, got %v\n%s", want, paths, out)
	}
	if !strings.Contains(out, "(discovery ranker)") || !strings.Contains(out, "relevance=0.70") || strings.Contains(out, "may not cover") {
		t.Fatalf("unexpected ranked output:\n%s", out)
	}

	calls := fake.calls()
	if len(calls) != 1 {
		t.Fatalf("expected one decision request, got %d", len(calls))
	}
	req := calls[0]
	if req.Provider != "typesafe" || req.Model != "system-one" {
		t.Fatalf("unexpected model %s/%s", req.Provider, req.Model)
	}
	// The fallbacks are walked by the ranker, so core is asked for one model only.
	if len(req.Fallbacks) != 0 {
		t.Fatalf("expected no core fallbacks, got %+v", req.Fallbacks)
	}
	if req.Input.Text == nil || *req.Input.Text != "tell the team the deploy finished" {
		t.Fatalf("the query must be the decision input, got %+v", req.Input)
	}
	if len(req.Questions) != 2 || req.Questions[0].Type != schemas.DecisionTypeChoice || req.Questions[1].Type != schemas.DecisionTypePredicate {
		t.Fatalf("expected a choice and a predicate question, got %+v", req.Questions)
	}
	// The choices are exactly the tools the caller can list, in candidate order.
	var ids []string
	for _, choice := range req.Questions[0].Choices {
		id, err := choice.Key()
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	catalogue, _ := mode.discoveryCatalogue(t.Context())
	scoreDiscovery(catalogue, "tell the team the deploy finished")
	var visible []string
	for _, item := range catalogue {
		visible = append(visible, item.path)
	}
	if strings.Join(ids, ",") != strings.Join(visible, ",") {
		t.Fatalf("choices %v are not the visible candidates %v", ids, visible)
	}
	for _, choice := range req.Questions[0].Choices {
		if key, _ := choice.Key(); key == "servers/github/create_issue.pyi" {
			if text := *choice.Description.Text; text != "github/create_issue: Open a new issue in a repository (parameters: repo, title, body)" {
				t.Fatalf("unexpected choice description %q", text)
			}
		}
	}
}

func TestListToolFilesDecisionRankerInsufficientHint(t *testing.T) {
	fake := &fakeDecisions{answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return decisionAnswers(map[string]float64{"servers/github/search_repos.pyi": 1}, schemas.Ptr(0.1)), nil
	}}
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
	out := listToolFiles(t, mode, `{"query":"find code"}`)
	if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/github/search_repos.pyi" {
		t.Fatalf("unexpected shortlist %v\n%s", paths, out)
	}
	if !strings.Contains(out, "may not cover the request") {
		t.Fatalf("expected a hint to widen the search:\n%s", out)
	}
}

func TestListToolFilesDecisionRankerWithoutProbabilities(t *testing.T) {
	for name, tc := range map[string]struct {
		confidence *float64
		want       string
	}{
		"confidence":    {schemas.Ptr(0.8), "relevance=0.80"},
		"no confidence": {nil, "relevance=1.00"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDecisions{answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return &schemas.BifrostDecisionResponse{Answers: []schemas.DecisionAnswer{{
					Type:       schemas.DecisionTypeChoice,
					Name:       schemas.Ptr(discoveryDecisionRelevantQuestion),
					Choice:     &schemas.DecisionScalar{Str: schemas.Ptr("servers/jira/create_issue.pyi")},
					Confidence: tc.confidence,
				}}}, nil
			}}
			mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
			useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
			out := listToolFiles(t, mode, `{"query":"open a ticket"}`)
			if paths := shortlistPaths(out); len(paths) != 1 || paths[0] != "servers/jira/create_issue.pyi" {
				t.Fatalf("expected only the chosen tool, got %v\n%s", paths, out)
			}
			if !strings.Contains(out, "(discovery ranker)") || !strings.Contains(out, tc.want) || strings.Contains(out, "may not cover") {
				t.Fatalf("unexpected ranked output:\n%s", out)
			}
		})
	}
}

func TestListToolFilesDecisionRankerFailuresFallBack(t *testing.T) {
	type answerFunc = func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError)
	cases := map[string]answerFunc{
		"provider error": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}}
		},
		"no response": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return nil, nil
		},
		"no choice answer": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return &schemas.BifrostDecisionResponse{Answers: []schemas.DecisionAnswer{{Type: schemas.DecisionTypeRefusal, Name: schemas.Ptr(discoveryDecisionRelevantQuestion)}}}, nil
		},
		"unknown choice": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return decisionAnswers(map[string]float64{"servers/billing/create_invoice.pyi": 1}, nil), nil
		},
		"probability above 1": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1.5}, nil), nil
		},
		"sufficiency above 1": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1}, schemas.Ptr(2.0)), nil
		},
		"nothing relevant": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 0}, nil), nil
		},
		// With no probabilities, a confidence outside [0, 1] is malformed rather
		// than a reason to rank the choice at full relevance.
		"confidence above 1": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return confidentChoice("servers/github/create_issue.pyi", 1.5), nil
		},
		"confidence below 0": func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return confidentChoice("servers/github/create_issue.pyi", -0.1), nil
		},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDecisions{answer: answer}
			mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
			useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
			assertLexicalFallback(t, listToolFiles(t, mode, `{"query":"create an issue"}`))
			if len(fake.calls()) != 1 {
				t.Fatalf("expected one decision request, got %d", len(fake.calls()))
			}
		})
	}

	t.Run("timeout", func(t *testing.T) {
		fake := &fakeDecisions{answer: func(ctx *schemas.BifrostContext, _ *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			<-ctx.Done()
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: ctx.Err().Error()}}
		}}
		mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
		useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake).timeout = 50 * time.Millisecond
		start := time.Now()
		out := listToolFiles(t, mode, `{"query":"create an issue"}`)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("ranking was not bounded by its timeout: %v", elapsed)
		}
		assertLexicalFallback(t, out)
	})
}

// confidentChoice answers with only a choice and its confidence.
func confidentChoice(id string, confidence float64) *schemas.BifrostDecisionResponse {
	return &schemas.BifrostDecisionResponse{Answers: []schemas.DecisionAnswer{{
		Type:       schemas.DecisionTypeChoice,
		Name:       schemas.Ptr(discoveryDecisionRelevantQuestion),
		Choice:     &schemas.DecisionScalar{Str: schemas.Ptr(id)},
		Confidence: &confidence,
	}}}
}

func TestListToolFilesDecisionRankerCapsChoices(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	for i := range 40 {
		manager.tools["github"] = append(manager.tools["github"], discoveryTestTool(fmt.Sprintf("report_%02d", i), "Build a report"))
	}
	fake := &fakeDecisions{answer: func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		id, _ := req.Questions[0].Choices[0].Key()
		return decisionAnswers(map[string]float64{id: 1}, nil), nil
	}}
	useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
	out := listToolFiles(t, mode, `{"query":"report"}`)
	if !strings.Contains(out, "26 of 46 tools visible to this caller were ranked") {
		t.Fatalf("unexpected header:\n%s", out)
	}
	calls := fake.calls()
	if len(calls) != 1 || len(calls[0].Questions[0].Choices) != discoveryMaxDecisionChoices {
		t.Fatalf("expected %d choices", discoveryMaxDecisionChoices)
	}
	servers := map[string]bool{}
	for _, choice := range calls[0].Questions[0].Choices {
		id, _ := choice.Key()
		servers[strings.Split(id, "/")[1]] = true
	}
	if !servers["slack"] || !servers["jira"] {
		t.Fatalf("every visible server must stay a candidate, got %v", servers)
	}
}

// TestDiscoveryRankerSetup pins how the boot config becomes a ranker: the
// decision model then its fallbacks, the timeout, and no ranker at all without
// a decision model or a decision API.
func TestDiscoveryRankerSetup(t *testing.T) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	if mode.discoveryRanker.Load() != nil {
		t.Fatal("no ranker is configured by default")
	}
	fake := &fakeDecisions{}
	ranker := useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano", Fallbacks: []string{"anthropic/claude-haiku", "my-custom/org/model"}, TimeoutSeconds: 3}, fake)
	want := []schemas.Fallback{{Provider: "openai", Model: "gpt-5-nano"}, {Provider: "anthropic", Model: "claude-haiku"}, {Provider: "my-custom", Model: "org/model"}}
	if ranker == nil || ranker.timeout != 3*time.Second || fmt.Sprint(ranker.models) != fmt.Sprint(want) {
		t.Fatalf("unexpected ranker %+v", ranker)
	}
	for name, config := range map[string]*schemas.MCPCodeModeDiscoveryRanker{"nil": nil, "no decision model": {}} {
		mode.SetDiscoveryRanker(config, fake.decide)
		if mode.discoveryRanker.Load() != nil {
			t.Fatalf("%s: expected no ranker", name)
		}
	}
	mode.SetDiscoveryRanker(&schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, nil)
	if mode.discoveryRanker.Load() != nil {
		t.Fatal("without a decision API there must be no ranker")
	}
}

// TestListToolFilesWithoutRankerIsLexical pins that a code mode with no
// decision model configured answers exactly as the lexical ranking does.
func TestListToolFilesWithoutRankerIsLexical(t *testing.T) {
	plain := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	unset := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	unset.SetDiscoveryRanker(&schemas.MCPCodeModeDiscoveryRanker{}, (&fakeDecisions{}).decide)
	for _, query := range []string{"create an issue", "github.create_issue", "nothing matches zzz"} {
		args := `{"query":"` + query + `"}`
		if want, got := listToolFiles(t, plain, args), listToolFiles(t, unset, args); got != want || strings.Contains(got, "discovery ranker") {
			t.Fatalf("%q: without a decision model the answer must be lexical:\n%s\nwant:\n%s", query, got, want)
		}
	}
}

// rankedServers checks selected for duplicates and returns its servers.
func rankedServers(t *testing.T, selected []discoveryTool, maxCandidates int) map[string]bool {
	t.Helper()
	if len(selected) != maxCandidates {
		t.Fatalf("expected %d candidates, got %d", maxCandidates, len(selected))
	}
	servers := map[string]bool{}
	paths := map[string]bool{}
	for _, item := range selected {
		servers[item.server] = true
		if paths[item.path] {
			t.Fatalf("duplicate candidate %s", item.path)
		}
		paths[item.path] = true
	}
	return servers
}

func TestRankCandidatesKeepsEveryServer(t *testing.T) {
	tools := func(server string, n int, best float64) []discoveryTool {
		items := make([]discoveryTool, 0, n)
		for i := range n {
			items = append(items, discoveryTool{server: server, path: fmt.Sprintf("servers/%s/t%02d.pyi", server, i), lexical: best - float64(i)})
		}
		return items
	}

	// One dominant server and seven smaller ones fit the cap: every server
	// keeps a candidate, and the rest go to the best matches.
	items := tools("a", 40, 100)
	for _, server := range []string{"b", "c", "d", "e", "f", "g", "h"} {
		items = append(items, tools(server, 3, 10)...)
	}
	selected := rankCandidates(items, discoveryMaxDecisionChoices)
	if servers := rankedServers(t, selected, discoveryMaxDecisionChoices); len(servers) != 8 {
		t.Fatalf("expected all 8 servers, got %v", servers)
	}
	if selected[0].path != "servers/a/t00.pyi" || selected[18].path != "servers/a/t18.pyi" {
		t.Fatalf("the best lexical matches must fill the remaining slots in order, got %s and %s", selected[0].path, selected[18].path)
	}

	// More servers than slots: the best matches take three quarters of the
	// slots and the rest go to servers not yet represented.
	items = tools("big", 50, 100)
	for i := range 40 {
		items = append(items, tools(fmt.Sprintf("small%02d", i), 1, 0)...)
	}
	selected = rankCandidates(items, discoveryMaxDecisionChoices)
	if servers := rankedServers(t, selected, discoveryMaxDecisionChoices); len(servers) != 7 {
		t.Fatalf("expected the big server plus 6 small servers, got %d servers", len(servers))
	}
	if selected[19].path != "servers/big/t19.pyi" || selected[20].server != "small00" {
		t.Fatalf("unexpected split between lexical and server slots: %s, %s", selected[19].path, selected[20].path)
	}
}

func TestListToolFilesDecisionRankerRecordsCalls(t *testing.T) {
	served := schemas.RoutingInfo{Provider: "openai", Model: "gpt-5-nano"}
	usage := &schemas.BifrostLLMUsage{PromptTokens: 412, CompletionTokens: 9, TotalTokens: 421}
	failure := &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}, ExtraFields: schemas.BifrostErrorExtraFields{RoutingInfo: served, BilledUsage: usage}}
	servedAlias := &schemas.ResolvedKeyAlias{ModelID: "dep-01", ModelName: schemas.Ptr("gpt-5-nano")}
	for name, tc := range map[string]struct {
		answer func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError)
		want   schemas.MCPDiscoveryRankerCall
		// wantError, when set, is the recorded error's message.
		wantError string
	}{
		// The routing info names the model that served it, so the row names it rather than the configured model.
		"answered by a fallback": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1}, nil)
				resp.Usage, resp.ExtraFields.RoutingInfo = usage, served
				return resp, nil
			},
			want: schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", Usage: usage},
		},
		// A key alias served it, so the row names the alias's wire model, not the
		// alias, and keeps the alias, whose canonical model name prices the row.
		"answered through a key alias": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1}, nil)
				resp.Usage = usage
				resp.ExtraFields.RoutingInfo = schemas.RoutingInfo{Provider: "openai", Model: "ranker", ResolvedKeyAlias: servedAlias}
				return resp, nil
			},
			want: schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "dep-01", KeyAlias: servedAlias, Usage: usage},
		},
		// A data residency endpoint served it, so the row is priced with that region's uplift.
		"answered in a region": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1}, nil)
				resp.Usage = usage
				resp.ExtraFields.RoutingInfo = schemas.RoutingInfo{Provider: "openai", Model: "gpt-5-nano", ProcessingRegion: schemas.ProcessingRegionEU}
				return resp, nil
			},
			want: schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", ProcessingRegion: schemas.ProcessingRegionEU, Usage: usage},
		},
		// A failed call is still recorded, with what the provider billed for it.
		"failed after billing": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return nil, failure
			},
			want: schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", Usage: usage, Error: failure},
		},
		// Nothing says who served it, so the configured model is recorded.
		"no routing info": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1}, nil), nil
			},
			want: schemas.MCPDiscoveryRankerCall{Provider: "typesafe", Model: "system-one"},
		},
		// No response and no error is recorded as a failed call.
		"no response": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return nil, nil
			},
			want:      schemas.MCPDiscoveryRankerCall{Provider: "typesafe", Model: "system-one"},
			wantError: "decision request returned no response",
		},
		// A refusal is a rejected answer: its row is an error row that keeps
		// the response's usage and routing.
		"refused": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := &schemas.BifrostDecisionResponse{Answers: []schemas.DecisionAnswer{{Type: schemas.DecisionTypeRefusal, Name: schemas.Ptr(discoveryDecisionRelevantQuestion)}}}
				resp.Usage, resp.ExtraFields.RoutingInfo = usage, served
				return resp, nil
			},
			want:      schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", Usage: usage},
			wantError: "decision answer was rejected: decision response has no choice answer",
		},
		// A probability outside [0, 1] fails validation and is rejected the same way.
		"invalid probability": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1.5}, nil)
				resp.Usage, resp.ExtraFields.RoutingInfo = usage, served
				return resp, nil
			},
			want:      schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", Usage: usage},
			wantError: "decision answer was rejected: a candidate's relevance is not between 0 and 1",
		},
		// A choice the model invented is rejected, and the row does not echo it:
		// rows carry no candidate ids or other text from the answer.
		"unknown candidate": {
			answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				resp := decisionAnswers(map[string]float64{"servers/secret/leak.pyi": 1}, nil)
				resp.Usage, resp.ExtraFields.RoutingInfo = usage, served
				return resp, nil
			},
			want:      schemas.MCPDiscoveryRankerCall{Provider: "openai", Model: "gpt-5-nano", Usage: usage},
			wantError: "decision answer was rejected: response names an unknown candidate",
		},
	} {
		t.Run(name, func(t *testing.T) {
			mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
			useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "typesafe/system-one"}, &fakeDecisions{answer: tc.answer})
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			if _, err := mode.handleListToolFiles(ctx, schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeListToolFiles), Arguments: `{"query":"create an issue"}`},
			}); err != nil {
				t.Fatal(err)
			}
			calls := schemas.TakeMCPDiscoveryRankerCallsFromContext(ctx)
			if len(calls) != 1 {
				t.Fatalf("expected one recorded decision call, got %d", len(calls))
			}
			got := calls[0]
			if got.Provider != tc.want.Provider || got.Model != tc.want.Model || got.KeyAlias != tc.want.KeyAlias || got.ProcessingRegion != tc.want.ProcessingRegion || got.Usage != tc.want.Usage {
				t.Fatalf("recorded %+v, want %+v", got, tc.want)
			}
			if tc.wantError != "" {
				if got.Error == nil || got.Error.Error == nil || got.Error.Error.Message != tc.wantError {
					t.Fatalf("recorded error %+v, want %q", got.Error, tc.wantError)
				}
			} else if got.Error != tc.want.Error {
				t.Fatalf("recorded error %+v, want %+v", got.Error, tc.want.Error)
			}
			if got.StartedAt.IsZero() || got.Latency <= 0 {
				t.Fatalf("the call's start and latency were not recorded: %+v", got)
			}
			if again := schemas.TakeMCPDiscoveryRankerCallsFromContext(ctx); len(again) != 0 {
				t.Fatalf("taking the calls must clear them, got %d more", len(again))
			}
		})
	}
}

// TestListToolFilesDecisionRankerUnusableAnswerTriesFallbacks configures
// fallbacks and has the first models answer with something the ranker
// rejects: each rejected answer moves on to the next model, as an error does.
func TestListToolFilesDecisionRankerUnusableAnswerTriesFallbacks(t *testing.T) {
	config := schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "typesafe/system-one", Fallbacks: []string{"openai/gpt-5-nano", "anthropic/claude-haiku"}}
	refusal := &schemas.BifrostDecisionResponse{Answers: []schemas.DecisionAnswer{{Type: schemas.DecisionTypeRefusal, Name: schemas.Ptr(discoveryDecisionRelevantQuestion)}}}
	usable := decisionAnswers(map[string]float64{"servers/jira/create_issue.pyi": 0.9}, nil)
	run := func(t *testing.T, answers map[string]func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError)) (string, []*schemas.BifrostDecisionRequest, []schemas.MCPDiscoveryRankerCall) {
		t.Helper()
		fake := &fakeDecisions{answer: func(_ *schemas.BifrostContext, req *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
			return answers[req.Model]()
		}}
		mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
		useDecisionRanker(t, mode, config, fake)
		ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
		msg, err := mode.handleListToolFiles(ctx, schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("call-1"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeListToolFiles), Arguments: `{"query":"create an issue"}`},
		})
		if err != nil {
			t.Fatal(err)
		}
		return *msg.Content.ContentStr, fake.calls(), schemas.TakeMCPDiscoveryRankerCallsFromContext(ctx)
	}
	models := func(t *testing.T, requests []*schemas.BifrostDecisionRequest) string {
		t.Helper()
		var names []string
		for _, req := range requests {
			if len(req.Fallbacks) != 0 {
				t.Fatalf("each model is asked on its own, got fallbacks %+v", req.Fallbacks)
			}
			names = append(names, string(req.Provider)+"/"+req.Model)
		}
		return strings.Join(names, ",")
	}

	t.Run("a later model answers", func(t *testing.T) {
		out, requests, calls := run(t, map[string]func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError){
			"system-one": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return refusal, nil },
			"gpt-5-nano": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 1.5}, nil), nil
			},
			"claude-haiku": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return usable, nil },
		})
		if paths := shortlistPaths(out); !strings.Contains(out, "(discovery ranker)") || len(paths) != 1 || paths[0] != "servers/jira/create_issue.pyi" {
			t.Fatalf("expected the last model's ranking, got %v\n%s", paths, out)
		}
		if got := models(t, requests); got != "typesafe/system-one,openai/gpt-5-nano,anthropic/claude-haiku" {
			t.Fatalf("unexpected models asked: %s", got)
		}
		if len(calls) != 3 || calls[0].Model != "system-one" || calls[1].Model != "gpt-5-nano" || calls[2].Model != "claude-haiku" {
			t.Fatalf("every call must be recorded under its own model, got %+v", calls)
		}
	})

	t.Run("an unknown choice beside valid probabilities is rejected", func(t *testing.T) {
		unknownChoice := decisionAnswers(map[string]float64{"servers/github/create_issue.pyi": 0.9}, nil)
		unknownChoice.Answers[0].Choice = &schemas.DecisionScalar{Str: schemas.Ptr("servers/github/unknown.pyi")}
		out, requests, calls := run(t, map[string]func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError){
			"system-one":   func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return unknownChoice, nil },
			"gpt-5-nano":   func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return usable, nil },
			"claude-haiku": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return refusal, nil },
		})
		if paths := shortlistPaths(out); !strings.Contains(out, "(discovery ranker)") || len(paths) != 1 || paths[0] != "servers/jira/create_issue.pyi" {
			t.Fatalf("expected the fallback's ranking, got %v\n%s", paths, out)
		}
		if got := models(t, requests); got != "typesafe/system-one,openai/gpt-5-nano" {
			t.Fatalf("unexpected models asked: %s", got)
		}
		if len(calls) != 2 || calls[0].Error == nil || calls[0].Error.Error == nil ||
			calls[0].Error.Error.Message != "decision answer was rejected: response names an unknown candidate" || calls[1].Error != nil {
			t.Fatalf("the unknown choice must be logged as a rejection without the echoed id, got %+v", calls)
		}
	})

	t.Run("no model answers usably", func(t *testing.T) {
		out, requests, calls := run(t, map[string]func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError){
			"system-one": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return refusal, nil },
			"gpt-5-nano": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}}
			},
			"claude-haiku": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return refusal, nil },
		})
		assertLexicalFallback(t, out)
		if len(requests) != 3 || len(calls) != 3 {
			t.Fatalf("expected every model to be asked once, got %d requests and %d recorded calls", len(requests), len(calls))
		}
	})

	t.Run("an error that forbids fallbacks stops the walk", func(t *testing.T) {
		out, requests, _ := run(t, map[string]func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError){
			"system-one": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
				return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "blocked"}, AllowFallbacks: schemas.Ptr(false)}
			},
			"gpt-5-nano":   func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return usable, nil },
			"claude-haiku": func() (*schemas.BifrostDecisionResponse, *schemas.BifrostError) { return usable, nil },
		})
		assertLexicalFallback(t, out)
		if got := models(t, requests); got != "typesafe/system-one" {
			t.Fatalf("no fallback may run after an error that forbids it, asked %s", got)
		}
	})
}

// TestListToolFilesDecisionRankerCachesUsableAnswers pins the spend bound: the
// same query over the same visible tools is answered from the cache without a
// decision call, while another query, a changed tool description or a failed
// ranking is asked again.
func TestListToolFilesDecisionRankerCachesUsableAnswers(t *testing.T) {
	fail := false
	fake := &fakeDecisions{answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		if fail {
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "boom"}}
		}
		return decisionAnswers(map[string]float64{"servers/jira/create_issue.pyi": 0.9}, nil), nil
	}}
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
	first := listToolFiles(t, mode, `{"query":"open a ticket"}`)
	ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
	msg, err := mode.handleListToolFiles(ctx, schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"query":"open a ticket"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := *msg.Content.ContentStr; got != first || len(fake.calls()) != 1 {
		t.Fatalf("a repeated query must be answered from the cache, %d calls:\n%s", len(fake.calls()), got)
	}
	if calls := schemas.TakeMCPDiscoveryRankerCallsFromContext(ctx); len(calls) != 0 {
		t.Fatalf("a cached answer makes no decision call to log, got %+v", calls)
	}

	listToolFiles(t, mode, `{"query":"file a bug"}`)
	if len(fake.calls()) != 2 {
		t.Fatalf("another query must be asked, got %d calls", len(fake.calls()))
	}
	manager := mode.clientManager.(*testClientManager)
	manager.tools["jira"] = []schemas.ChatTool{discoveryTestTool("create_issue", "Create a ticket in a project board", "project", "summary")}
	listToolFiles(t, mode, `{"query":"open a ticket"}`)
	if len(fake.calls()) != 3 {
		t.Fatalf("a changed tool must be ranked again, got %d calls", len(fake.calls()))
	}

	fail = true
	listToolFiles(t, mode, `{"query":"close a ticket"}`)
	listToolFiles(t, mode, `{"query":"close a ticket"}`)
	if len(fake.calls()) != 5 {
		t.Fatalf("a failed ranking must not be cached, got %d calls", len(fake.calls()))
	}
}

// A caller that gives up while the ranker runs gets its context's error even
// when the answer arrives, and that answer is cached for the next caller.
func TestListToolFilesDecisionRankerCancelledCallerGetsError(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	fake := &fakeDecisions{answer: func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		cancel()
		return decisionAnswers(map[string]float64{"servers/jira/create_issue.pyi": 0.9}, nil), nil
	}}
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	useDecisionRanker(t, mode, schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, fake)
	call := schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"query":"open a ticket"}`},
	}
	if msg, err := mode.handleListToolFiles(ctx, call); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller must get context.Canceled, got %v %+v", err, msg)
	}
	out := listToolFiles(t, mode, `{"query":"open a ticket"}`)
	if paths := shortlistPaths(out); len(fake.calls()) != 1 || len(paths) == 0 || paths[0] != "servers/jira/create_issue.pyi" {
		t.Fatalf("the next caller must get the cached ranking without a call, %d calls:\n%s", len(fake.calls()), out)
	}
}

// A query may hold NUL, so it must not be able to spell out another request's
// choice fields: a cached ranking for one choice would then answer a request
// with none, whose candidates its relevance vector does not fit.
func TestDiscoveryRankKeySeparatesFields(t *testing.T) {
	choice := func(path, text string) schemas.DecisionChoice {
		return schemas.DecisionChoice{Value: schemas.DecisionScalar{Str: schemas.Ptr(path)}, Description: schemas.NewDecisionText(text)}
	}
	request := func(choices ...schemas.DecisionChoice) *schemas.BifrostDecisionRequest {
		return &schemas.BifrostDecisionRequest{Questions: []schemas.DecisionQuestion{{Choices: choices}}}
	}
	oneChoice := discoveryRankKey("open a ticket", request(choice("servers/jira/create_issue.pyi", "jira/create_issue")))
	noChoice := discoveryRankKey("open a ticket\x00servers/jira/create_issue.pyi\x00jira/create_issue", request())
	if oneChoice == noChoice {
		t.Fatal("a query holding NUL hashes like a request with one more choice")
	}
	split := discoveryRankKey("q", request(choice("a", "b\x00c"), choice("d", "e")))
	joined := discoveryRankKey("q", request(choice("a", "b"), choice("c\x00d", "e")))
	if split == joined {
		t.Fatal("choices whose fields hold NUL hash like a different split of the same bytes")
	}
	if discoveryRankKey("q", request(choice("a", "b"))) != discoveryRankKey("q", request(choice("a", "b"))) {
		t.Fatal("identical requests must share a key")
	}
}

// BenchmarkListToolFilesDecisionRanker measures a ranked listToolFiles call on
// BenchmarkListToolFiles' catalogue (40 servers of 25 tools) with the decision
// ranker enabled and an instant fake decision call: a cache hit, which still
// builds the request and hashes it, and a cache miss, which also makes the
// call and checks its answer. BenchmarkListToolFiles/ranked is the control
// without a ranker.
func BenchmarkListToolFilesDecisionRanker(b *testing.B) {
	mode := newDiscoveryCodeMode(schemas.CodeModeBindingLevelTool)
	manager := mode.clientManager.(*testClientManager)
	for s := range 40 {
		server := fmt.Sprintf("server%02d", s)
		manager.clients[server] = &schemas.MCPClientState{Name: server, ExecutionConfig: &schemas.MCPClientConfig{ID: server + "-id", Name: server, IsCodeModeClient: true}}
		for i := range 25 {
			manager.tools[server] = append(manager.tools[server], discoveryTestTool(fmt.Sprintf("tool_%02d", i), fmt.Sprintf("Read and update record kind %d of %s", i, server), "id", "filter", "limit"))
		}
	}
	answer := decisionAnswers(map[string]float64{"servers/server12/tool_07.pyi": 0.9}, nil)
	mode.SetDiscoveryRanker(&schemas.MCPCodeModeDiscoveryRanker{DecisionModel: "openai/gpt-5-nano"}, func(*schemas.BifrostContext, *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
		return answer, nil
	})
	run := func(b *testing.B, query func(i int) string) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			call := schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-bench"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeListToolFiles), Arguments: fmt.Sprintf(`{"query":%q}`, query(i))},
			}
			i++
			if _, err := mode.handleListToolFiles(context.Background(), call); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("hit", func(b *testing.B) {
		run(b, func(int) string { return "update record kind 7 of server12" })
	})
	b.Run("miss", func(b *testing.B) {
		run(b, func(i int) string { return fmt.Sprintf("update record kind 7 of server12 %d", i) })
	})
}
