package handlers

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// --- HTTP Handler ---

// AsyncHandler handles async job HTTP endpoints.
type AsyncHandler struct {
	client       *bifrost.Bifrost
	executor     *logstore.AsyncJobExecutor
	handlerStore lib.HandlerStore
	config       *lib.Config
}

// AsyncPathToTypeMapping maps exact paths to request types (only for non-parameterized paths)
// Parameterized paths are set per-route in RegisterRoutes
var AsyncPathToTypeMapping = map[string]schemas.RequestType{
	"/v1/async/completions":          schemas.TextCompletionRequest,
	"/v1/async/chat/completions":     schemas.ChatCompletionRequest,
	"/v1/async/responses":            schemas.ResponsesRequest,
	"/v1/async/embeddings":           schemas.EmbeddingRequest,
	"/v1/async/audio/speech":         schemas.SpeechRequest,
	"/v1/async/audio/transcriptions": schemas.TranscriptionRequest,
	"/v1/async/images/generations":   schemas.ImageGenerationRequest,
	"/v1/async/images/edits":         schemas.ImageEditRequest,
	"/v1/async/images/variations":    schemas.ImageVariationRequest,
	"/v1/async/rerank":               schemas.RerankRequest,
	"/v1/async/ocr":                  schemas.OCRRequest,
}

// RegisterAsyncRequestTypeMiddleware handles exact path matching for non-parameterized routes
func RegisterAsyncRequestTypeMiddleware(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		path := string(ctx.Path())
		if requestType, ok := AsyncPathToTypeMapping[path]; ok {
			ctx.SetUserValue(schemas.BifrostContextKeyHTTPRequestType, requestType)
		}
		next(ctx)
	}
}

// NewAsyncHandler creates a new AsyncHandler. client and config are required.
// If the async job executor is not available (e.g., LogsStore or governance plugin not configured),
// the handler is created with a nil executor and RegisterRoutes will skip async route registration.
func NewAsyncHandler(client *bifrost.Bifrost, config *lib.Config) (*AsyncHandler, error) {
	if client == nil {
		return nil, MissingDependency("async", "client")
	}
	if config == nil {
		return nil, MissingDependency("async", "config")
	}
	return &AsyncHandler{
		client:       client,
		executor:     config.GetAsyncJobExecutor(),
		handlerStore: config,
		config:       config,
	}, nil
}

// RegisterRoutes registers async job endpoints.
func (h *AsyncHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	if h.executor == nil {
		return // LogStore not configured, skip async routes
	}

	baseMiddlewares := append([]schemas.BifrostHTTPMiddleware{RegisterAsyncRequestTypeMiddleware}, middlewares...)

	// Async submission endpoints (non-parameterized, request type set via AsyncPathToTypeMapping)
	r.POST("/v1/async/completions", lib.ChainMiddlewares(h.asyncTextCompletion, baseMiddlewares...))
	r.POST("/v1/async/chat/completions", lib.ChainMiddlewares(h.asyncChatCompletion, baseMiddlewares...))
	r.POST("/v1/async/responses", lib.ChainMiddlewares(h.asyncResponses, baseMiddlewares...))
	r.POST("/v1/async/embeddings", lib.ChainMiddlewares(h.asyncEmbeddings, baseMiddlewares...))
	r.POST("/v1/async/audio/speech", lib.ChainMiddlewares(h.asyncSpeech, baseMiddlewares...))
	r.POST("/v1/async/audio/transcriptions", lib.ChainMiddlewares(h.asyncTranscription, baseMiddlewares...))
	r.POST("/v1/async/images/generations", lib.ChainMiddlewares(h.asyncImageGeneration, baseMiddlewares...))
	r.POST("/v1/async/images/edits", lib.ChainMiddlewares(h.asyncImageEdit, baseMiddlewares...))
	r.POST("/v1/async/images/variations", lib.ChainMiddlewares(h.asyncImageVariation, baseMiddlewares...))
	r.POST("/v1/async/rerank", lib.ChainMiddlewares(h.asyncRerank, baseMiddlewares...))
	r.POST("/v1/async/ocr", lib.ChainMiddlewares(h.asyncOCR, baseMiddlewares...))

	// Async job retrieval endpoints
	r.GET("/v1/async/completions/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.TextCompletionRequest), middlewares...))
	r.GET("/v1/async/chat/completions/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.ChatCompletionRequest), middlewares...))
	r.GET("/v1/async/responses/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.ResponsesRequest), middlewares...))
	r.GET("/v1/async/embeddings/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.EmbeddingRequest), middlewares...))
	r.GET("/v1/async/audio/speech/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.SpeechRequest), middlewares...))
	r.GET("/v1/async/audio/transcriptions/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.TranscriptionRequest), middlewares...))
	r.GET("/v1/async/images/generations/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.ImageGenerationRequest), middlewares...))
	r.GET("/v1/async/images/edits/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.ImageEditRequest), middlewares...))
	r.GET("/v1/async/images/variations/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.ImageVariationRequest), middlewares...))
	r.GET("/v1/async/rerank/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.RerankRequest), middlewares...))
	r.GET("/v1/async/ocr/{job_id}", lib.ChainMiddlewares(h.getJob(schemas.OCRRequest), middlewares...))
}

// --- Async submission handlers ---

// asyncTextCompletion handles POST /v1/async/completions
func (h *AsyncHandler) asyncTextCompletion(ctx *fasthttp.RequestCtx) {
	req, bifrostTextReq, err := prepareTextCompletionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.Stream != nil && *req.Stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async text completions")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.TextCompletionRequest(bgCtx, bifrostTextReq)
		},
		schemas.TextCompletionRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncChatCompletion handles POST /v1/async/chat/completions
func (h *AsyncHandler) asyncChatCompletion(ctx *fasthttp.RequestCtx) {
	req, bifrostChatReq, err := prepareChatCompletionRequest(ctx, h.config)
	if err != nil {
		sendChatPreparationError(ctx, err)
		return
	}

	if req.Stream != nil && *req.Stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async chat completions")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.ChatCompletionRequest(bgCtx, bifrostChatReq)
		},
		schemas.ChatCompletionRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncResponses handles POST /v1/async/responses
func (h *AsyncHandler) asyncResponses(ctx *fasthttp.RequestCtx) {
	req, bifrostResponsesReq, err := prepareResponsesRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.Stream != nil && *req.Stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async responses")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.ResponsesRequest(bgCtx, bifrostResponsesReq)
		},
		schemas.ResponsesRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}

	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncEmbeddings handles POST /v1/async/embeddings
func (h *AsyncHandler) asyncEmbeddings(ctx *fasthttp.RequestCtx) {
	_, bifrostEmbeddingReq, err := prepareEmbeddingRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.EmbeddingRequest(bgCtx, bifrostEmbeddingReq)
		},
		schemas.EmbeddingRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncSpeech handles POST /v1/async/audio/speech
func (h *AsyncHandler) asyncSpeech(ctx *fasthttp.RequestCtx) {
	req, bifrostSpeechReq, err := prepareSpeechRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.StreamFormat != nil && *req.StreamFormat == "sse" {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async speech")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.SpeechRequest(bgCtx, bifrostSpeechReq)
		},
		schemas.SpeechRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncTranscription handles POST /v1/async/audio/transcriptions
func (h *AsyncHandler) asyncTranscription(ctx *fasthttp.RequestCtx) {
	bifrostTranscriptionReq, stream, err := prepareTranscriptionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async transcriptions")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.TranscriptionRequest(bgCtx, bifrostTranscriptionReq)
		},
		schemas.TranscriptionRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncImageGeneration handles POST /v1/async/images/generations
func (h *AsyncHandler) asyncImageGeneration(ctx *fasthttp.RequestCtx) {
	req, bifrostReq, err := prepareImageGenerationRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.BifrostParams.Stream != nil && *req.BifrostParams.Stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async image generations")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.ImageGenerationRequest(bgCtx, bifrostReq)
		},
		schemas.ImageGenerationRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncImageEdit handles POST /v1/async/images/edits
func (h *AsyncHandler) asyncImageEdit(ctx *fasthttp.RequestCtx) {
	req, bifrostReq, err := prepareImageEditRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.Stream != nil && *req.Stream {
		SendError(ctx, fasthttp.StatusBadRequest, "stream is not supported for async image edits")
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.ImageEditRequest(bgCtx, bifrostReq)
		},
		schemas.ImageEditRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncImageVariation handles POST /v1/async/images/variations
func (h *AsyncHandler) asyncImageVariation(ctx *fasthttp.RequestCtx) {
	bifrostReq, err := prepareImageVariationRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// RawRequestBody may alias fasthttp's pooled body buffer, which the next request
	// on this connection reuses; the job runs after the 202 is sent, so detach it.
	bifrostReq.RawRequestBody = bytes.Clone(bifrostReq.RawRequestBody)

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.ImageVariationRequest(bgCtx, bifrostReq)
		},
		schemas.ImageVariationRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncRerank handles POST /v1/async/rerank
func (h *AsyncHandler) asyncRerank(ctx *fasthttp.RequestCtx) {
	_, bifrostReq, err := prepareRerankRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.RerankRequest(bgCtx, bifrostReq)
		},
		schemas.RerankRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// asyncOCR handles POST /v1/async/ocr
func (h *AsyncHandler) asyncOCR(ctx *fasthttp.RequestCtx) {
	_, bifrostReq, err := prepareOCRRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusInternalServerError, "Failed to convert context")
		return
	}
	defer cancel()

	resultTTL := getResultTTLFromHeaderWithDefault(ctx, h.config.ClientSettings().AsyncJobResultTTL)

	job, err := h.executor.SubmitJob(
		bifrostCtx,
		resultTTL,
		func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
			return h.client.OCRRequest(bgCtx, bifrostReq)
		},
		schemas.OCRRequest,
	)
	if err != nil {
		sendSubmitJobError(ctx, err)
		return
	}
	SendJSONWithStatus(ctx, job.ToResponse(), fasthttp.StatusAccepted)
}

// --- Job retrieval handler ---

// getJob handles GET /v1/async/{type}/{job_id}
func (h *AsyncHandler) getJob(operationType schemas.RequestType) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		jobID, ok := ctx.UserValue("job_id").(string)
		if !ok || jobID == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "job_id is required")
			return
		}

		// Get the requesting user's VK for auth check
		bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.handlerStore)
		if bifrostCtx == nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
			return
		}
		defer cancel()

		job, err := h.executor.RetrieveJob(bifrostCtx, jobID, getVirtualKeyFromContext(bifrostCtx), operationType)
		if err != nil {
			SendError(ctx, fasthttp.StatusNotFound, err.Error())
			return
		}

		resp := job.ToResponse()

		// Return 202 for pending/processing, 200 for completed/failed
		switch job.Status {
		case schemas.AsyncJobStatusPending, schemas.AsyncJobStatusProcessing:
			SendJSONWithStatus(ctx, resp, fasthttp.StatusAccepted)
		default:
			SendJSON(ctx, resp)
		}
	}
}

// --- Helper functions ---

// getVirtualKeyFromContext extracts the virtual key value from context.
// Returns nil if no VK is present (e.g., direct key mode or no governance).
func getVirtualKeyFromContext(ctx *schemas.BifrostContext) *string {
	vkValue := bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyVirtualKey)
	if vkValue == "" {
		return nil
	}
	return &vkValue
}

func getResultTTLFromHeaderWithDefault(ctx *fasthttp.RequestCtx, defaultTTL int) int {
	return logstore.ResolveAsyncJobResultTTL(string(ctx.Request.Header.Peek(schemas.AsyncHeaderResultTTL)), defaultTTL)
}

// asyncJobCredentialRequiredMessage is what a caller who submitted a job without
// a credential is told, the same wording the request pipeline uses.
const asyncJobCredentialRequiredMessage = "virtual key is required. Provide a virtual key via the x-bf-vk header."

// AsyncJobAdmission returns the admission check for async job submits: when the
// deployment requires authentication on inference, a submit must carry a
// credential. The request pipeline asks the same question, but for an async job
// it runs in the background, after the submit call has already answered 202 and
// stored the job. Asking here, through governance's own predicate, refuses the
// submit before anything is written. Access and limits stay with the pipeline.
func AsyncJobAdmission(config *lib.Config) logstore.AsyncJobAdmission {
	return func(ctx *schemas.BifrostContext) error {
		if config == nil {
			return nil
		}
		// The client settings record is read on every submit, so a saved change
		// applies to the next job without a restart.
		if !config.ClientSettings().EnforceAuthOnInference {
			return nil
		}
		if governance.PresentedAnyCredential(ctx) {
			return nil
		}
		return errors.New(asyncJobCredentialRequiredMessage)
	}
}

// sendSubmitJobError maps a submit failure to HTTP: an unusable webhook
// reference is the caller's mistake, everything else is server-side.
func sendSubmitJobError(ctx *fasthttp.RequestCtx, err error) {
	if errors.Is(err, logstore.ErrAsyncJobNotAdmitted) {
		SendError(ctx, fasthttp.StatusUnauthorized, asyncJobCredentialRequiredMessage)
		return
	}
	// The virtual key is unknown, inactive or expired: a credential problem, not a server one.
	if errors.Is(err, logstore.ErrAsyncJobVirtualKeyNotUsable) {
		SendError(ctx, fasthttp.StatusUnauthorized, "Failed to create async job: "+err.Error())
		return
	}
	if errors.Is(err, logstore.ErrInvalidWebhookReference) {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to create async job: %v", err))
}
