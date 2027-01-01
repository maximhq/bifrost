package integrations

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// OpenAI publishes the Live voice options in its documentation, not a list API.
// This bundled snapshot is the fallback before the first successful sync.
// It is a catalog for discovery, never an inference allowlist.
// 中文：首次同步前的内置备用目录，仅供查询和选择，不限制未来音色。
// https://developers.openai.com/api/docs/guides/live-conversations#voice-options
var liveBuiltInVoices = [...]string{
	"aabha", "alloy", "ash", "bailin", "ballad", "beacon", "bossa", "brise", "calandria", "cedar", "cinder", "compas", "coral", "delta", "destello", "echo", "flitz", "gleam", "halo", "harema", "hornero", "juni", "lino", "luciernaga", "marin", "meridian", "nader", "nira", "noeul", "nuri", "orkun", "pearl", "quartz", "ripple", "sage", "sandeul", "senda", "shida", "shimmer", "sillage", "stone", "tanyang", "tempo", "verse", "vesper", "willow", "yaz", "yomna",
}

// savedLiveVoice stores metadata only; the actual voice belongs to OpenAI.
// KeyID is the selected registered key's stable ID, never its secret value.
// 中文：只保存音色元数据及实际选中的上游 key ID，音色资源仍在 OpenAI。
type savedLiveVoice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Prompt    string `json:"prompt,omitempty"`
	Type      string `json:"type,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
	KeyID     string `json:"key_id,omitempty"`
}

// voiceDirectoryRecord is stored only in the gateway database. The deletion flag
// is set by a confirmed upstream response, never by an import or a caller.
// 中文：删除标记仅保存在网关数据库中，由上游确认删除后写入，不接受客户端设置。
type voiceDirectoryRecord struct {
	savedLiveVoice
	Deleted bool `json:"deleted,omitempty"`
}

type liveVoiceDirectoryResponse struct {
	BuiltIn  []string         `json:"built_in"`
	Custom   []savedLiveVoice `json:"custom"`
	Writable bool             `json:"writable"`
}

// voiceDirectory keeps only handles. Entries use the existing provider-object
// registry and its first-creator ownership rule, including SQLite/PostgreSQL.
// 中文：复用现有 provider_objects 表与首次归属规则，不另建音色数据库。
type voiceDirectory struct {
	client         *bifrost.Bifrost
	handlerStore   lib.HandlerStore
	accessResolver AccessResolver
	store          configstore.ConfigStore
	logger         schemas.Logger
	builtIn        liveVoiceCatalog
	deleted        *livestore.Table[string, bool]
}

func newVoiceDirectory(client *bifrost.Bifrost, handlerStore lib.HandlerStore, access AccessResolver, logger schemas.Logger) *voiceDirectory {
	d := &voiceDirectory{client: client, handlerStore: handlerStore, accessResolver: access, logger: logger}
	if persistent, ok := handlerStore.(interface {
		GetConfigStore() configstore.ConfigStore
	}); ok {
		d.store = persistent.GetConfigStore()
	}
	if handlerStore != nil {
		if shared := handlerStore.GetSharedTables(); shared != nil {
			d.builtIn.voices = shared.LiveVoiceCatalog
			d.deleted = shared.LiveVoiceDeleted
		}
	}
	return d
}

func voiceDirectoryError(status int, message string) *schemas.BifrostError {
	return newBifrostErrorWithCode(nil, message, status)
}

// resolveCaller uses the same resolved grant as inference, not a user-supplied
// owner ID or a hash of a secret. Unauthenticated entries form a separate scope
// only when normal inference authentication is disabled.
// 中文：复用治理 Grant 的真实身份，不接收客户端指定归属；开放网关的匿名目录独立。
func (d *voiceDirectory) resolveCaller(ctx *schemas.BifrostContext, provider schemas.ModelProvider) (string, *schemas.BifrostError) {
	var access schemas.Access
	if resolver, ok := d.accessResolver.(interface {
		ResolveAccess(*schemas.BifrostContext) (schemas.Access, error)
	}); ok {
		var err error
		access, err = resolver.ResolveAccess(ctx)
		if err != nil {
			d.logger.Error("voice directory: failed to resolve access: %v", err)
			return "", voiceDirectoryError(500, "failed to resolve voice directory access")
		}
	}
	authRequired := false
	if settings, ok := d.handlerStore.(clientSettingsProvider); ok {
		authRequired = settings.ClientSettings().EnforceAuthOnInference
	}
	if _, direct := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); direct {
		return "", voiceDirectoryError(403, "voice directory requires a gateway credential, not a direct provider key")
	}
	if (authRequired || governance.PresentedAnyCredential(ctx)) && !governance.PresentedCredentialResolved(ctx) {
		return "", voiceDirectoryError(401, "a valid gateway credential is required for the voice directory")
	}
	if access != nil && !access.IsProviderAllowed(string(provider)) {
		return "", voiceDirectoryError(403, "provider is not allowed for this credential")
	}
	if grant := ctx.Grant(); grant != nil && grant.Identity() != nil {
		identity := grant.Identity()
		if vk := identity.VirtualKey(); vk != nil {
			return vk.ID, nil
		}
		if user := identity.User(); user != nil {
			return "user:" + user.ID, nil
		}
	}
	if governance.PresentedAnyCredential(ctx) {
		return "", voiceDirectoryError(403, "the credential has no voice directory identity")
	}
	return "", nil
}

func voiceIDValid(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, char := range id {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-') {
			return false
		}
	}
	return true
}

// voiceDeletionKey identifies the same record as the conditional database writes.
// A later import may reuse the voice ID but must not inherit its deletion marker.
// 中文：内存标记与数据库写入使用相同的记录身份；重新导入同一 ID 不继承旧删除标记。
func voiceDeletionKey(row *tables.TableProviderObject) string {
	return fmt.Sprintf("%s\x00%s\x00%d", row.ID, row.VirtualKeyID, row.CreatedAt.UnixNano())
}

// confirmedDeleted checks the database first; memory is only a fallback when the
// database cannot save the confirmation yet.
// 中文：优先读取持久化删除标记；数据库暂时不可写时才使用内存中的确认记录。
func (d *voiceDirectory) confirmedDeleted(row *tables.TableProviderObject, record voiceDirectoryRecord) bool {
	if record.Deleted {
		return true
	}
	if d.deleted != nil {
		confirmed, _ := d.deleted.Get(voiceDeletionKey(row))
		return confirmed
	}
	return false
}

// rememberDeletion preserves proof of an upstream deletion when removing the row fails.
// The original creator and provider key stay unchanged for subsequent requests.
// 中文：删除数据库行失败时，保存上游已删除的凭据；保留原来的归属及上游 key。
func (d *voiceDirectory) rememberDeletion(ctx *schemas.BifrostContext, row *tables.TableProviderObject, record voiceDirectoryRecord) error {
	if record.Deleted {
		return nil
	}
	record.Deleted = true
	metadata, err := sonic.MarshalString(record)
	if err == nil {
		err = d.store.UpdateProviderVoiceMetadata(ctx, row, metadata)
	}
	if d.deleted != nil {
		key := voiceDeletionKey(row)
		if err != nil {
			d.deleted.Put(key, true)
		} else {
			d.deleted.Delete(key)
		}
	}
	return err
}

func (d *voiceDirectory) list(ctx *schemas.BifrostContext, provider schemas.ModelProvider, owner string) (*liveVoiceDirectoryResponse, *schemas.BifrostError) {
	result := &liveVoiceDirectoryResponse{BuiltIn: d.builtIn.list(), Custom: []savedLiveVoice{}, Writable: d.store != nil}
	if d.store == nil {
		return result, nil
	}
	records, err := d.store.ListProviderObjectsByOwner(ctx, tables.ProviderObjectKindVoice, string(provider), owner)
	if err != nil {
		d.logger.Error("voice directory: failed to list records: %v", err)
		return nil, voiceDirectoryError(500, "failed to list saved voices")
	}
	for _, record := range records {
		var voice voiceDirectoryRecord
		if err := sonic.UnmarshalString(record.VoiceMetadata, &voice); err != nil {
			d.logger.Error("voice directory: failed to read record %s: %v", record.ID, err)
			return nil, voiceDirectoryError(500, "failed to read saved voice metadata")
		}
		// Reconcile confirmed deletions on directory reads, without another upstream call.
		// 中文：只清理已经确认删除的记录，无需再次请求上游；清理失败也不再展示该音色。
		if d.confirmedDeleted(record, voice) {
			if err := d.store.DeleteProviderVoice(ctx, record); err != nil {
				d.logger.Warn("voice directory: failed to reconcile deletion %s: %v", record.ID, err)
				if err := d.rememberDeletion(ctx, record, voice); err != nil {
					d.logger.Warn("voice directory: failed to persist deletion %s: %v", record.ID, err)
				}
			} else if d.deleted != nil {
				d.deleted.Delete(voiceDeletionKey(record))
			}
			continue
		}
		result.Custom = append(result.Custom, voice.savedLiveVoice)
	}
	return result, nil
}

func (d *voiceDirectory) save(ctx *schemas.BifrostContext, provider schemas.ModelProvider, owner string, voice savedLiveVoice) *schemas.BifrostError {
	data, err := sonic.MarshalString(voice)
	if err != nil {
		return voiceDirectoryError(500, "failed to encode voice metadata")
	}
	id := tables.ProviderObjectID(tables.ProviderObjectKindVoice, string(provider), voice.ID)
	if err := d.store.UpsertProviderObject(ctx, &tables.TableProviderObject{
		ID: id, Kind: tables.ProviderObjectKindVoice, Provider: string(provider),
		ObjectID: voice.ID, VirtualKeyID: owner, VoiceMetadata: data,
	}); err != nil {
		d.logger.Error("voice directory: failed to save %s: %v", voice.ID, err)
		return voiceDirectoryError(500, "failed to save voice "+voice.ID)
	}
	// An import or replay cannot replace the creator or the actual routing key.
	// 中文：导入/重放既不能覆盖原始归属，也不能覆盖上游选中的 key。
	records, err := d.store.GetProviderObjectsByIDs(ctx, []string{id})
	if err != nil || len(records) != 1 {
		return voiceDirectoryError(500, "failed to verify saved voice "+voice.ID)
	}
	if records[0].VirtualKeyID != owner {
		return voiceDirectoryError(404, "voice not found")
	}
	return nil
}

// lookup checks other provider aliases too, just as the existing Live session
// ownership check does. Unknown IDs can still reach OpenAI's normal permissions.
// 中文：参考 Live 资源归属校验，防止用另一个供应商别名访问已绑定的音色。
func (d *voiceDirectory) lookup(ctx *schemas.BifrostContext, provider schemas.ModelProvider, owner, id string, enforce bool) (*tables.TableProviderObject, *schemas.BifrostError) {
	records, err := d.store.GetProviderObjectsByObjectID(ctx, tables.ProviderObjectKindVoice, id)
	if err != nil {
		d.logger.Error("voice directory: failed to check %s: %v", id, err)
		return nil, voiceDirectoryError(500, "failed to verify voice ownership")
	}
	var record *tables.TableProviderObject
	for _, item := range records {
		if enforce && item.VirtualKeyID != owner {
			return nil, voiceDirectoryError(404, "voice not found")
		}
		if item.Provider == string(provider) {
			record = item
		}
	}
	return record, nil
}

// liveVoiceManagementPath identifies operations that must pass through the directory,
// even when the request body or the voice ID happens to contain a streaming marker.
// 中文：音色写操作必须经过目录校验，不能因请求体或 ID 包含 stream 而走流式路径。
func liveVoiceManagementPath(method, path string) bool {
	path = strings.TrimPrefix(path, "/v1")
	id, deletePath := strings.CutPrefix(path, "/audio/voices/")
	return method == http.MethodPost && path == "/audio/voices" ||
		method == http.MethodDelete && deletePath && voiceIDValid(id)
}

type voiceDirectoryWarningKey struct{}

// execute wraps creates/deletes only. The common passthrough still owns admission,
// key selection, logging and the raw response; directory writes happen on success.
// 中文：只在音色写操作成功时同步目录，原透传管线负责鉴权、选 key 及原始响应。
func (d *voiceDirectory) execute(ctx *schemas.BifrostContext, provider schemas.ModelProvider, req *schemas.BifrostPassthroughRequest) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	path := strings.TrimPrefix(req.Path, "/v1")
	create := req.Method == "POST" && path == "/audio/voices"
	id, deletePath := strings.CutPrefix(path, "/audio/voices/")
	remove := req.Method == "DELETE" && deletePath && voiceIDValid(id)
	if !liveVoiceManagementPath(req.Method, req.Path) {
		return d.client.Passthrough(ctx, provider, req)
	}
	// Voice creation's model is a design version, not an inference model.
	req.Model = ""
	ctx.SetValue(schemas.BifrostContextKeySkipModelCheck, true)
	if d.store == nil {
		return d.client.Passthrough(ctx, provider, req)
	}
	// Direct upstream credentials must not populate or read the shared directory.
	if _, direct := ctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); direct {
		return d.client.Passthrough(ctx, provider, req)
	}
	owner, denied := d.resolveCaller(ctx, provider)
	if denied != nil {
		return nil, denied
	}
	var deletionRow *tables.TableProviderObject
	var deletionRecord voiceDirectoryRecord
	if remove {
		enforce := true
		if settings, ok := d.handlerStore.(interface{ ShouldEnforceVKObjectOwnership() bool }); ok {
			enforce = settings.ShouldEnforceVKObjectOwnership()
		}
		record, denied := d.lookup(ctx, provider, owner, id, enforce)
		if denied != nil {
			return nil, denied
		}
		if record != nil {
			deletionRow = record
			if err := sonic.UnmarshalString(record.VoiceMetadata, &deletionRecord); err != nil {
				return nil, voiceDirectoryError(500, "failed to read voice routing metadata")
			}
			if deletionRecord.KeyID != "" {
				// Select from exactly the original upstream project, through normal key admission.
				// 中文：复用正常选 key 流程，固定到原先创建音色的上游项目。
				ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, deletionRecord.KeyID)
			}
		}
	}
	resp, upstreamErr := d.client.Passthrough(ctx, provider, req)
	if upstreamErr != nil {
		return resp, upstreamErr
	}
	confirmedDeletion := false
	if remove && resp.StatusCode == http.StatusNotFound && deletionRow != nil {
		// A 404 alone is not proof of deletion (it may be a different upstream project).
		// Only reconcile a previously confirmed deletion, preserving the new upstream response.
		// 中文：不能仅凭 404 删除本地记录；仅重试已经确认过的删除，原样返回本次上游响应。
		confirmedDeletion = d.confirmedDeleted(deletionRow, deletionRecord)
	}
	if !confirmedDeletion && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return resp, nil
	}
	var directoryErr *schemas.BifrostError
	if create {
		var voice savedLiveVoice
		if err := sonic.Unmarshal(resp.Body, &voice); err != nil || !voiceIDValid(voice.ID) || voice.Name == "" {
			directoryErr = voiceDirectoryError(500, "upstream created a voice but returned no usable metadata")
		} else {
			// Never trust routing metadata from the upstream response body.
			voice.KeyID, _ = ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string)
			if voice.Prompt == "" && len(req.Body) != 0 {
				var input savedLiveVoice
				if sonic.Unmarshal(req.Body, &input) == nil {
					voice.Prompt = input.Prompt
				}
			}
			directoryErr = d.save(ctx, provider, owner, voice)
		}
	} else {
		var result struct {
			ID      string `json:"id"`
			Deleted bool   `json:"deleted"`
		}
		// Only clean up the row found before the upstream call, if one existed.
		// 中文：只清理上游请求前存在的记录，不影响请求期间新导入的音色。
		if deletionRow != nil && (confirmedDeletion || (sonic.Unmarshal(resp.Body, &result) == nil && result.ID == id && result.Deleted)) {
			if err := d.store.DeleteProviderVoice(ctx, deletionRow); err != nil {
				directoryErr = voiceDirectoryError(500, "upstream deleted voice "+id+" but directory update failed")
				if err := d.rememberDeletion(ctx, deletionRow, deletionRecord); err != nil {
					d.logger.Warn("voice directory: failed to persist deletion %s: %v", deletionRow.ID, err)
					directoryErr = voiceDirectoryError(500, "upstream deleted voice "+id+" but directory update failed and deletion confirmation could not be persisted")
				}
			} else if d.deleted != nil {
				d.deleted.Delete(voiceDeletionKey(deletionRow))
			}
		}
	}
	if directoryErr != nil {
		// Preserve the success body (especially the new ID) if only bookkeeping failed.
		// 中文：目录写入失败不改写上游成功响应，保留 ID，并向客户端报告网关错误。
		message := directoryErr.Error.Message
		d.logger.Error("voice directory: %s", message)
		// Keep gateway metadata separate from untrusted provider response headers.
		// 中文：网关自身的警告与不可信的上游响应头分开传递。
		ctx.SetTrustedValue(voiceDirectoryWarningKey{}, message)
	}
	return resp, nil
}

// OpenAIVoiceRouter exposes the official create/delete methods. The separate
// Bifrost directory endpoint returns both documented and saved custom voices.
type OpenAIVoiceRouter struct {
	*GenericRouter
	directory *voiceDirectory
}

func NewOpenAIVoiceRouter(client *bifrost.Bifrost, store lib.HandlerStore, access AccessResolver, logger schemas.Logger) *OpenAIVoiceRouter {
	d := newVoiceDirectory(client, store, access, logger)
	return &OpenAIVoiceRouter{directory: d, GenericRouter: NewGenericRouter(client, store, access, nil, &PassthroughConfig{
		Provider:      schemas.OpenAI,
		StripPrefix:   []string{"/openai", ""},
		PathModel:     func(string) string { return "" },
		ModelFreePath: func(string, string) bool { return true },
		StreamingPath: func(string, string) bool { return false },
		ExecuteUnary:  d.execute,
	}, logger)}
}

// StartVoiceCatalogSync loads the public cache and starts one background worker.
// The caller owns its lifetime; the catalog never blocks an inference request.
// 中文：加载公开缓存并启动单个后台任务，任务由调用方管理，不阻塞推理请求。
func (g *OpenAIVoiceRouter) StartVoiceCatalogSync(ctx context.Context, client *http.Client, appDir string) {
	cachePath := filepath.Join(appDir, liveVoiceCacheFile)
	if err := g.directory.builtIn.loadCache(cachePath); err != nil && !os.IsNotExist(err) {
		g.logger.Warn("Live voice catalog cache could not be loaded: %v", err)
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("BIFROST_LIVE_VOICE_SYNC_ENABLED")), "false") {
		g.logger.Info("Live voice catalog automatic sync disabled")
		return
	}
	go g.directory.builtIn.run(ctx, client, g.logger, cachePath, liveVoiceSyncPeriod)
}

func (g *OpenAIVoiceRouter) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handler := lib.MarkPassthroughRoute(lib.ChainMiddlewares(g.handlePassthrough, middlewares...))
	for _, prefix := range []string{"", "/openai"} {
		r.POST(prefix+"/v1/audio/voices", handler)
		r.DELETE(prefix+"/v1/audio/voices/{voice_id}", handler)
	}
	// This gateway-owned route is intentionally not GET /v1/audio/voices, which OpenAI
	// does not publish. POST imports an existing ID; no local-only DELETE is registered.
	// 中文：明确区分网关目录与官方路径；保留导入，不提供只删除目录的接口。
	r.GET("/bifrost/live/voices", lib.ChainMiddlewares(g.handleDirectory, middlewares...))
	r.POST("/bifrost/live/voices", lib.ChainMiddlewares(g.handleDirectory, middlewares...))
}

func (g *OpenAIVoiceRouter) handleDirectory(ctx *fasthttp.RequestCtx) {
	sendError := func(bifrostCtx *schemas.BifrostContext, err *schemas.BifrostError) {
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} { return err }, err)
	}
	provider, err := getPassthroughProvider(ctx, g.handlerStore, schemas.OpenAI, true)
	if err != nil {
		sendError(nil, voiceDirectoryError(400, err.Error()))
		return
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, g.handlerStore)
	defer cancel()
	owner, denied := g.directory.resolveCaller(bifrostCtx, provider)
	if denied != nil {
		sendError(bifrostCtx, denied)
		return
	}
	if ctx.IsPost() {
		if g.directory.store == nil {
			sendError(bifrostCtx, voiceDirectoryError(503, "configure Bifrost's config store to save voices"))
			return
		}
		// Import is a management action, not a way to bypass permission on voice creation.
		req := &schemas.BifrostPassthroughRequest{Method: "POST", Path: "/v1/audio/voices", Provider: provider, BaseProvider: schemas.OpenAI}
		if denied := g.client.CheckPassthroughRoute(bifrostCtx, provider, req); denied != nil {
			sendError(bifrostCtx, denied)
			return
		}
		var voice savedLiveVoice
		if err := sonic.Unmarshal(ctx.PostBody(), &voice); err != nil || !voiceIDValid(voice.ID) || strings.TrimSpace(voice.Name) == "" || len(voice.Name) > 1024 || len(voice.Prompt) > 8000 {
			sendError(bifrostCtx, voiceDirectoryError(400, "voice ID and name are required; invalid voice metadata"))
			return
		}
		if _, denied := g.directory.lookup(bifrostCtx, provider, owner, voice.ID, true); denied != nil {
			sendError(bifrostCtx, denied)
			return
		}
		// OpenAI has no read API to verify imported IDs or discover their project key.
		// Ignore any caller-supplied routing or upstream-generated metadata.
		// 中文：官方没有查询接口，导入记录不伪造上游验证，也不信任客户端的 key ID。
		voice.KeyID, voice.Type, voice.CreatedAt = "", "", 0
		if denied := g.directory.save(bifrostCtx, provider, owner, voice); denied != nil {
			sendError(bifrostCtx, denied)
			return
		}
	}
	result, denied := g.directory.list(bifrostCtx, provider, owner)
	if denied != nil {
		sendError(bifrostCtx, denied)
		return
	}
	body, err := sonic.Marshal(result)
	if err != nil {
		sendError(bifrostCtx, voiceDirectoryError(500, fmt.Sprintf("failed to encode voice directory: %v", err)))
		return
	}
	ctx.SetContentType("application/json")
	ctx.Response.Header.Set("Cache-Control", "no-store")
	ctx.SetBody(body)
}
