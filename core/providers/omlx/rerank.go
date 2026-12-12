// Package providers implements various LLM providers and their utility functions.
// This file contains oMLX's native rerank support: its /v1/rerank route is
// Cohere/Jina-shaped with oMLX-specific fields, so it is spoken natively here
// rather than proxied through the OpenAI-compatible helpers.
package omlx

import (
	"net/http"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/providers/vllm"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// omlxRerankPath is where oMLX serves its reranker route.
const omlxRerankPath = "/v1/rerank"

// omlxRerankRequest is oMLX's native /v1/rerank body. It mirrors
// vllm.ToVLLMRerankRequest but spells oMLX's wire names: per-document
// truncation is max_length (not max_tokens_per_doc), return_documents is
// understood on the wire (and defaults to true server-side), and there is no
// priority. oMLX extras with no Bifrost model field (instruction,
// max_chunks_per_doc) ride out through ExtraParams when extra-param
// passthrough is enabled.
type omlxRerankRequest struct {
	Model           string                 `json:"model"`
	Query           string                 `json:"query"`
	Documents       []string               `json:"documents"`
	TopN            *int                   `json:"top_n,omitempty"`
	MaxLength       *int                   `json:"max_length,omitempty"`
	ReturnDocuments *bool                  `json:"return_documents,omitempty"`
	ExtraParams     map[string]interface{} `json:"-"`
}

// GetExtraParams returns passthrough parameters for providerUtils.CheckContextAndGetRequestBody.
func (r *omlxRerankRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// ToOmlxRerankRequest converts a Bifrost rerank request to oMLX's native
// /v1/rerank format. vllm.ToVLLMRerankRequest cannot be reused here: it
// returns an unexported type and its body carries vLLM's field names.
func ToOmlxRerankRequest(bifrostReq *schemas.BifrostRerankRequest) *omlxRerankRequest {
	if bifrostReq == nil {
		return nil
	}

	omlxReq := &omlxRerankRequest{
		Model:     bifrostReq.Model,
		Query:     bifrostReq.Query,
		Documents: make([]string, len(bifrostReq.Documents)),
	}

	for i, doc := range bifrostReq.Documents {
		omlxReq.Documents[i] = doc.Text
	}

	if bifrostReq.Params != nil {
		omlxReq.TopN = bifrostReq.Params.TopN
		// Bifrost's max_tokens_per_doc and oMLX's max_length are the same
		// knob under different names: the per-document truncation limit.
		omlxReq.MaxLength = bifrostReq.Params.MaxTokensPerDoc
		omlxReq.ReturnDocuments = bifrostReq.Params.ReturnDocuments
		omlxReq.ExtraParams = bifrostReq.Params.ExtraParams
	}

	return omlxReq
}

// Rerank performs a rerank request to oMLX's native /v1/rerank endpoint.
// oMLX's response (id, results, model, usage with total_tokens) is
// Cohere/Jina-compatible, so the payload converts through the shared
// vllm.ToBifrostRerankResponse; vLLM's legacy /rerank fallback is not needed
// because oMLX serves only /v1/rerank.
func (provider *OmlxProvider) Rerank(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	baseURL, bifrostErr := provider.baseURLOrError(key)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*omlxRerankRequest, error) {
			return ToOmlxRerankRequest(request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(baseURL + providerUtils.GetPathFromContext(ctx, omlxRerankPath))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for name, value := range openai.BearerAuthHeader(key) {
		req.Header.Set(name, value)
	}
	if !providerUtils.ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, schemas.Omlx) {
		req.SetBody(jsonData)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		// parseOmlxDecisionError is endpoint-agnostic: it decodes both of
		// oMLX's error shapes (OpenAI-shaped and native string).
		return nil, providerUtils.EnrichError(ctx, parseOmlxDecisionError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	respBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		rawErrBody := append([]byte(nil), resp.Body()...)
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, rawErrBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	responsePayload := make(map[string]interface{})
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, respBody, &responsePayload, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	returnDocuments := request.Params != nil && request.Params.ReturnDocuments != nil && *request.Params.ReturnDocuments
	bifrostResponse, convertErr := vllm.ToBifrostRerankResponse(responsePayload, request.Documents, returnDocuments)
	if convertErr != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError("error converting rerank response", convertErr), jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// The shared converter maps each result back to its document by position and
	// carries no IDs, so the caller's identifiers are restored from the request.
	// ID is identity rather than content: it is set whether or not documents were
	// returned.
	for i := range bifrostResponse.Results {
		result := &bifrostResponse.Results[i]
		if result.Index < 0 || result.Index >= len(request.Documents) {
			continue
		}
		if id := request.Documents[result.Index].ID; id != nil && *id != "" {
			result.ID = id
		}
	}

	// Keep requested model as the canonical model in Bifrost response.
	bifrostResponse.Model = request.Model
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	if sendBackRawRequest {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}

	return bifrostResponse, nil
}
