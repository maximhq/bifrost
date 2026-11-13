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

// TraceIngestAuthenticator resolves who an ingest request acts as. Enterprise sets one to accept
// scoped API keys. Without one, requests are checked against the dashboard's own credentials.
type TraceIngestAuthenticator interface {
	AuthenticateTraceIngest(ctx *fasthttp.RequestCtx) (*traceingest.Principal, error)
}

// TraceIngestCredentials checks the dashboard's credentials. The auth middleware implements it.
// SDKs authenticate with what the dashboard uses: when dashboard auth is off, no credential is needed.
type TraceIngestCredentials interface {
	IsDashboardAuthActive() bool
	VerifyAdminCredentials(username, password string) bool
	VerifySessionToken(token string) bool
}

// TraceIngestHandler serves the endpoints observability SDKs push traces to. Each vendor adapter
// (Braintrust, Langfuse, OTLP) is a set of methods on it. The routes sit outside the LLM pipeline:
// no plugin runs and nothing is written to the gateway's own logs.
type TraceIngestHandler struct {
	runtime       *traceingest.Service
	config        *lib.Config
	logger        schemas.Logger
	authenticator TraceIngestAuthenticator
	credentials   TraceIngestCredentials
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

// SetCredentials sets the dashboard credential check. Without one every request is accepted, as
// the dashboard accepts every request when its auth is off.
func (h *TraceIngestHandler) SetCredentials(credentials TraceIngestCredentials) {
	h.credentials = credentials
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

// ingestCredentialHeaders are the headers SDKs carry their API key in: Authorization for most,
// api_key and arize-api-key for Arize, x-api-key for others.
var ingestCredentialHeaders = []string{"Authorization", "api_key", "arize-api-key", "x-api-key", "x-bf-api-key"}

// authenticate resolves who the request acts as, writing the error response when it cannot.
func (h *TraceIngestHandler) authenticate(ctx *fasthttp.RequestCtx) (*traceingest.Principal, bool) {
	var principal *traceingest.Principal
	var err error
	if h.authenticator != nil {
		principal, err = h.authenticator.AuthenticateTraceIngest(ctx)
	} else {
		// A request an earlier middleware already authenticated with an API key needs nothing more.
		if isAPIKey, _ := ctx.UserValue(schemas.IsAPIKeyAuthContextKey).(bool); isAPIKey {
			return traceingest.AdminPrincipal(), true
		}
		candidates := make([]string, 0, 2)
		for _, name := range ingestCredentialHeaders {
			if value := strings.TrimSpace(string(ctx.Request.Header.Peek(name))); value != "" {
				candidates = append(candidates, value)
			}
		}
		principal, err = h.authorize(candidates)
	}
	if err != nil {
		h.fail(ctx, err)
		return nil, false
	}
	return principal, true
}

// authorize checks the credentials a request carried against the dashboard's. Any one that holds
// is enough. A credential is accepted in every form SDKs send an API key in:
//
//   - "Basic base64(username:password)", which Langfuse sends as public key and secret key
//   - "Bearer <session token>", a dashboard session
//   - "username:password", bare or after "Bearer"
//   - "base64(username:password)", bare or after "Bearer", as the dashboard API takes it
func (h *TraceIngestHandler) authorize(candidates []string) (*traceingest.Principal, error) {
	if h.credentials == nil || !h.credentials.IsDashboardAuthActive() {
		return traceingest.AdminPrincipal(), nil
	}
	for _, candidate := range candidates {
		if h.credentialHolds(candidate) {
			return traceingest.AdminPrincipal(), nil
		}
	}
	return nil, traceingest.ErrUnauthorized
}

func (h *TraceIngestHandler) credentialHolds(value string) bool {
	// Only "Basic" and "Bearer" are a scheme. Anything else is a bare credential, read whole, so a
	// password with spaces in it is not cut at its first space.
	scheme, rest := "", strings.TrimSpace(value)
	if prefix, remainder, found := strings.Cut(rest, " "); found && (strings.EqualFold(prefix, "basic") || strings.EqualFold(prefix, "bearer")) {
		scheme, rest = strings.ToLower(prefix), strings.TrimSpace(remainder)
	}
	if scheme == "basic" {
		username, password, ok := decodeUserPassword(rest)
		return ok && h.credentials.VerifyAdminCredentials(username, password)
	}
	if h.credentials.VerifySessionToken(rest) {
		return true
	}
	if username, password, ok := strings.Cut(rest, ":"); ok {
		return h.credentials.VerifyAdminCredentials(username, password)
	}
	username, password, ok := decodeUserPassword(rest)
	return ok && h.credentials.VerifyAdminCredentials(username, password)
}

// decodeUserPassword reads "username:password" out of its base64 form, padded or not.
func decodeUserPassword(encoded string) (string, string, bool) {
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if decoded, err := encoding.DecodeString(encoded); err == nil {
			return strings.Cut(string(decoded), ":")
		}
	}
	return "", "", false
}

// fail writes the status an SDK should see for an ingest error. A store failure is a 503, so the
// SDK retries: a resent part is stored once.
func (h *TraceIngestHandler) fail(ctx *fasthttp.RequestCtx, err error) {
	switch {
	case errors.Is(err, traceingest.ErrUnauthorized):
		ctx.Response.Header.Set("WWW-Authenticate", `Basic realm="bifrost"`)
		SendError(ctx, fasthttp.StatusUnauthorized, "Send your Bifrost dashboard username and password as the SDK's API key.")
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
