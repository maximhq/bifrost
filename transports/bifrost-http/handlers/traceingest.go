package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/traceingest"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

const (
	// tracingPrefix is the root of every SDK-facing tracing route. It is "tracing", not "traces":
	// several SDKs treat "traces" as a path segment of their own and rewrite URLs that contain it.
	tracingPrefix = "/tracing"
	// traceUploadWindow is how long an upload URL handed to an SDK stays usable.
	traceUploadWindow = logstore.TraceUploadWindow
	// traceUploadMaxBytes caps one uploaded file.
	traceUploadMaxBytes = 25 << 20
)

// TraceIngestAuthenticator resolves the credential on an ingest request. The default checks
// tracing keys. Enterprise replaces it to accept scoped API keys too.
type TraceIngestAuthenticator interface {
	AuthenticateTraceIngest(ctx *fasthttp.RequestCtx, credential string) (*traceingest.Principal, error)
}

// TraceIngestHandler serves the endpoints observability SDKs push traces to. Each vendor adapter
// (Braintrust, Langfuse, OTLP) is a set of methods on it. The routes sit outside the LLM pipeline:
// no plugin runs and nothing is written to the gateway's own logs.
type TraceIngestHandler struct {
	runtime       *traceingest.Service
	config        *lib.Config
	logger        schemas.Logger
	authenticator TraceIngestAuthenticator
	forwarder     *traceingest.Forwarder
	prompts       TracePromptStore
	datasets      *datasets.Service
}

// NewTraceIngestHandler builds the handler over the shared ingest service, which every route needs.
// config is optional: without it, URLs handed to SDKs are inferred from the request.
func NewTraceIngestHandler(service *traceingest.Service, config *lib.Config, logger schemas.Logger) (*TraceIngestHandler, error) {
	if service == nil {
		return nil, MissingDependency("trace ingest", "service")
	}
	return &TraceIngestHandler{runtime: service, config: config, logger: logger}, nil
}

// SetAuthenticator replaces how ingest credentials are resolved.
func (h *TraceIngestHandler) SetAuthenticator(authenticator TraceIngestAuthenticator) {
	h.authenticator = authenticator
}

// SetForwarder sets the worker that replays received requests to a project's upstream vendor.
func (h *TraceIngestHandler) SetForwarder(forwarder *traceingest.Forwarder) {
	h.forwarder = forwarder
}

// forward queues the request for replay to each given project's upstream, when it has one. It is
// called after the request was stored, and cannot change the answer the SDK gets. path is the path
// below the adapter's base.
func (h *TraceIngestHandler) forward(ctx *fasthttp.RequestCtx, source, path string, projects ...*tables.TableTraceProject) {
	if h.forwarder == nil {
		return
	}
	var body []byte
	for _, project := range projects {
		if project == nil || project.Forward == nil || !project.Forward.Enabled {
			continue
		}
		if body == nil {
			// One copy for every target: fasthttp reuses the request buffer after the handler returns.
			body = append([]byte{}, ctx.PostBody()...)
		}
		request := traceingest.ForwardRequest{Source: source, Path: path, ContentType: string(ctx.Request.Header.ContentType()), Body: body}
		if parent := string(ctx.Request.Header.Peek("x-bt-parent")); parent != "" {
			request.Headers = map[string]string{"x-bt-parent": parent}
		}
		h.forwarder.Enqueue(project, request)
	}
}

// RegisterRoutes mounts every tracing ingest route.
func (h *TraceIngestHandler) RegisterRoutes(rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	upload := lib.ChainMiddlewares(h.receiveUpload, middlewares...)
	rt.PUT(tracingPrefix+"/uploads/{id}", upload)
	rt.POST(tracingPrefix+"/uploads/{id}", upload)
	for _, register := range traceIngestAdapters {
		register(h, rt, middlewares...)
	}
}

// traceIngestAdapters are the vendor adapters, each registered by its own file.
var traceIngestAdapters []func(h *TraceIngestHandler, rt *router.Router, middlewares ...schemas.BifrostHTTPMiddleware)

// traceIngestTimeout bounds the store work of one ingest request.
const traceIngestTimeout = 30 * time.Second

// ingestContext is the context store calls of an ingest request run under. It is not the request
// context: a commit must finish once it has started, even when the SDK hangs up, so the retry the
// SDK then sends finds its parts already stored.
func ingestContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), traceIngestTimeout)
}

// resolveProject resolves the project a request names, creating it when the key may. A project it
// creates is recorded (when a request context is given) as soon as the row is committed, before the key is bound to it, so a failed
// binding leaves the creation on record.
func (h *TraceIngestHandler) resolveProject(ctx *fasthttp.RequestCtx, storeCtx context.Context, principal *traceingest.Principal, ref string) (*tables.TableTraceProject, error) {
	if ctx != nil {
		storeCtx = traceingest.WithProjectCreatedHook(storeCtx, func(project *tables.TableTraceProject) {
			lib.RecordAuditChange(ctx, "trace_project.created", "trace_project", project.ID, project.Name, nil, project)
		})
	}
	return h.runtime.ResolveProject(storeCtx, principal, ref)
}

// authenticate resolves the request's credential, writing the error response when it fails.
func (h *TraceIngestHandler) authenticate(ctx *fasthttp.RequestCtx, credential string) (*traceingest.Principal, bool) {
	var principal *traceingest.Principal
	var err error
	if h.authenticator != nil {
		principal, err = h.authenticator.AuthenticateTraceIngest(ctx, credential)
	} else {
		storeCtx, cancel := ingestContext()
		defer cancel()
		principal, err = h.runtime.Authenticate(storeCtx, credential)
	}
	if err != nil {
		h.fail(ctx, err)
		return nil, false
	}
	return principal, true
}

// fail writes the status an SDK should see for an ingest error. A store failure is a 503, so the
// SDK retries: a resent part is stored once.
func (h *TraceIngestHandler) fail(ctx *fasthttp.RequestCtx, err error) {
	switch {
	case errors.Is(err, traceingest.ErrUnauthorized):
		SendError(ctx, fasthttp.StatusUnauthorized, "A valid tracing key is required. Create one under Observability > Tracing.")
	case errors.Is(err, traceingest.ErrForbidden):
		SendError(ctx, fasthttp.StatusForbidden, err.Error())
	case errors.Is(err, traceingest.ErrProjectNotFound):
		SendError(ctx, fasthttp.StatusNotFound, err.Error())
	case errors.Is(err, traceingest.ErrBatchOverRateLimit):
		SendError(ctx, fasthttp.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, traceingest.ErrRateLimited):
		ctx.Response.Header.Set("Retry-After", "1")
		SendError(ctx, fasthttp.StatusTooManyRequests, err.Error())
	case errors.Is(err, logstore.ErrTraceUploadsUnavailable):
		SendError(ctx, fasthttp.StatusNotImplemented, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, traceingest.ErrClosed):
		SendError(ctx, fasthttp.StatusServiceUnavailable, "trace ingest is not available, retry")
	default:
		if h.logger != nil {
			h.logger.Error("trace ingest failed: %v", err)
		}
		SendError(ctx, fasthttp.StatusServiceUnavailable, "trace ingest failed, retry")
	}
}

// bearerCredential reads a key from an Authorization header in any of the forms SDKs send:
// "Bearer <key>", "Basic base64(public:secret)" (the secret is the key), or the bare key.
func bearerCredential(header string) string {
	header = strings.TrimSpace(header)
	scheme, rest, found := strings.Cut(header, " ")
	if !found {
		return header
	}
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(scheme) {
	case "bearer":
		return rest
	case "basic":
		decoded, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return ""
		}
		_, secret, _ := strings.Cut(string(decoded), ":")
		return secret
	}
	return header
}

// publicBaseURL is the URL SDKs reach this Bifrost on, with no trailing slash. It is the configured
// external URL when there is one, else what the request itself was sent to, under server.base_path.
func (h *TraceIngestHandler) publicBaseURL(ctx *fasthttp.RequestCtx) string {
	configured := ""
	if h.config != nil {
		configured = h.config.GetMCPExternalClientURL()
	}
	return lib.BuildBaseURL(ctx, configured)
}

// newUpload records an upload an SDK is about to send and returns the URL to send it to. The id is
// random and unguessable, and the URL works once, for a short window.
func (h *TraceIngestHandler) newUpload(ctx *fasthttp.RequestCtx, project *tables.TableTraceProject, source, id, contentType, filename string) (*logstore.TraceUpload, string, error) {
	store := h.runtime.Store()
	if !store.TraceUploadsAvailable() {
		return nil, "", logstore.ErrTraceUploadsUnavailable
	}
	// A random id is the credential itself. An id derived from the content (a Braintrust attachment
	// key, a Langfuse media hash) can be computed by others, so its URL also carries a random token.
	token := ""
	if id == "" {
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			return nil, "", err
		}
		id = hex.EncodeToString(raw)
	} else {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return nil, "", err
		}
		token = hex.EncodeToString(raw)
	}
	// An upload is kept as long as the project's spans: its own retention, else the global one.
	upload := &logstore.TraceUpload{ID: id, ProjectID: project.ID, Source: source, ContentType: contentType, Filename: filename, Status: logstore.TraceUploadStatusPending,
		Token: token, ExpiresAt: h.runtime.Expiry(project, time.Now().UTC())}
	storeCtx, cancel := ingestContext()
	defer cancel()
	if err := store.CreateTraceUpload(storeCtx, upload); err != nil {
		return nil, "", err
	}
	// The store keeps an upload with this id that it did not refresh: another project's is refused,
	// and a finished one keeps its token, so its URL answers a repeated PUT without rewriting it.
	if upload.ProjectID != project.ID {
		return nil, "", fmt.Errorf("%w: the upload belongs to another project", traceingest.ErrForbidden)
	}
	uploadURL := h.publicBaseURL(ctx) + tracingPrefix + "/uploads/" + id
	if upload.Token != "" {
		uploadURL += "?token=" + upload.Token
	}
	return upload, uploadURL, nil
}

// receiveUpload stores the bytes of an upload an SDK was handed a URL for. The URL is the
// credential: SDKs send the file with no auth header, as they do to a presigned object-store URL.
func (h *TraceIngestHandler) receiveUpload(ctx *fasthttp.RequestCtx) {
	id, _ := ctx.UserValue("id").(string)
	store := h.runtime.Store()
	storeCtx, cancel := ingestContext()
	defer cancel()
	upload, err := store.FindTraceUpload(storeCtx, id)
	tokenMatches := err == nil && subtle.ConstantTimeCompare([]byte(upload.Token), ctx.QueryArgs().Peek("token")) == 1
	// A finished upload whose URL was issued again answers success and keeps its bytes, so an SDK
	// that lost the first answer can finish. Only a derived id carries a token.
	if err == nil && upload.Status == logstore.TraceUploadStatusDone && upload.Token != "" && tokenMatches {
		SendJSON(ctx, map[string]any{"id": id, "status": logstore.TraceUploadStatusDone})
		return
	}
	if err != nil || upload.Status != logstore.TraceUploadStatusPending || time.Since(upload.CreatedAt) > traceUploadWindow ||
		(upload.Token != "" && !tokenMatches) {
		SendError(ctx, fasthttp.StatusNotFound, "upload not found or no longer open")
		return
	}
	body := ctx.PostBody()
	if len(body) > traceUploadMaxBytes {
		SendError(ctx, fasthttp.StatusRequestEntityTooLarge, "upload is larger than the 25 MB limit")
		return
	}
	if !uploadMatchesID(id, body) {
		SendError(ctx, fasthttp.StatusBadRequest, "the bytes do not match the SHA-256 hash the upload was created for")
		return
	}
	// The stored copy must outlive the request buffer, which fasthttp reuses.
	if err := store.SaveTraceUploadBytes(storeCtx, id, append([]byte(nil), body...)); err != nil {
		// Another request completed the upload first, or it expired meanwhile.
		if errors.Is(err, logstore.ErrTraceUploadClosed) || errors.Is(err, logstore.ErrNotFound) {
			SendError(ctx, fasthttp.StatusNotFound, "upload not found or no longer open")
			return
		}
		h.fail(ctx, err)
		return
	}
	SendJSON(ctx, map[string]any{"id": id, "status": logstore.TraceUploadStatusDone})
}

// uploadMatchesID checks the bytes of an upload whose id is derived from its content. A Langfuse
// media id ("lf" + the base64 SHA-256 without +, / and =, cut short, then "-" + the project) can be
// computed by anyone who knows the file, so the bytes must hash to it. Other ids are random tokens.
func uploadMatchesID(id string, body []byte) bool {
	hashed, ok := strings.CutPrefix(id, "lf")
	if !ok {
		return true
	}
	prefix, _, _ := strings.Cut(hashed, "-")
	sum := sha256.Sum256(body)
	encoded := strings.NewReplacer("+", "", "/", "", "=", "").Replace(base64.StdEncoding.EncodeToString(sum[:]))
	return prefix != "" && strings.HasPrefix(encoded, prefix)
}
