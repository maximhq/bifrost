package integrations

import (
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// OpenAIVoiceRouter exposes only the documented OpenAI voice management methods.
// It reuses the existing passthrough pipeline, including its provider policies,
// key selection, logging and raw response forwarding. No Live media is involved.
// 中文：仅注册官方音色管理方法，复用现有透传鉴权、选 key、日志和原始响应；与实时媒体无关。
type OpenAIVoiceRouter struct {
	*GenericRouter
}

func NewOpenAIVoiceRouter(client *bifrost.Bifrost, store lib.HandlerStore, access AccessResolver, logger schemas.Logger) *OpenAIVoiceRouter {
	return &OpenAIVoiceRouter{GenericRouter: NewGenericRouter(client, store, access, nil, &PassthroughConfig{
		Provider:    schemas.OpenAI,
		StripPrefix: []string{"/openai", ""},
		// Voice creation's model is a voice-design version (e.g. auto), not a
		// Live inference model. The operator's passthrough route policy still applies.
		// 中文：创建模型是音色设计版本，不按推理模型筛选；仍遵守透传路径权限。
		PathModel:     func(string) string { return "" },
		ModelFreePath: func(string, string) bool { return true },
		StreamingPath: func(string, string) bool { return false },
	}, logger)}
}

// RegisterRoutes registers exact methods only, without a catch-all over the existing OpenAI API.
// OpenAI does not document list/retrieve voice requests; the Playground keeps a local directory.
// 中文：不注册通配路由，不伪造上游查询接口。本地音色目录由 Playground 维护。
func (g *OpenAIVoiceRouter) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	handler := lib.MarkPassthroughRoute(lib.ChainMiddlewares(g.handlePassthrough, middlewares...))
	for _, prefix := range []string{"", "/openai"} {
		r.POST(prefix+"/v1/audio/voices", handler)
		r.DELETE(prefix+"/v1/audio/voices/{voice_id}", handler)
	}
}
