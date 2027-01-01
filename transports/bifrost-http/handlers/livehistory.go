package handlers

import (
	"errors"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// liveHistoryRoute is the minimum information a fork inherits but cannot send in session.start.
// OpenAI stores the recording; Bifrost stores only enough to enforce model/key policy on a fork.
// 中文：历史内容由 OpenAI 保存；网关只保存续接时需要核验的模型和密钥 ID，不保存音视频或密钥正文。
type liveHistoryRoute struct {
	Model   string `json:"model"`
	Backend string `json:"backend,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
}

func (g *liveGateway) recordLiveHistory(ctx *schemas.BifrostContext, owner string, provider schemas.ModelProvider, id string, route liveHistoryRoute) error {
	if g.config.ConfigStore == nil {
		return nil
	}
	raw, err := schemas.Marshal(route)
	if err != nil {
		return err
	}
	return g.config.ConfigStore.UpsertProviderObject(ctx, &tables.TableProviderObject{
		ID:           tables.ProviderObjectID(tables.ProviderObjectKindLiveSession, string(provider), id),
		Kind:         tables.ProviderObjectKindLiveSession,
		Provider:     string(provider),
		ObjectID:     id,
		VirtualKeyID: owner,
		LiveRoute:    string(raw),
	})
}

// resolveForkTarget reads the source model instead of inventing a model field in the official
// fork body. Explicit delegation overrides still use the original provider's model policy.
func (g *liveGateway) resolveForkTarget(req *liveRequest, body []byte, start *schemas.LiveSession) (liveTarget, *schemas.BifrostError) {
	fail := func(status int, message string) (liveTarget, *schemas.BifrostError) {
		return liveTarget{}, newRealtimeWireBifrostError(status, "invalid_request_error", message)
	}
	if start != nil && providerUtils.JSONFieldExists(body, "session.model") {
		return fail(400, "a Live fork inherits its model; omit session.model")
	}
	if g.config.ConfigStore == nil {
		return fail(400, "stored Live forks require the gateway config store")
	}
	id := tables.ProviderObjectID(tables.ProviderObjectKindLiveSession, string(req.providerKey), req.sessionID)
	objects, err := g.config.ConfigStore.GetProviderObjectsByIDs(req.preReqCtx, []string{id})
	if err != nil {
		return fail(500, "failed to read the stored Live session's routing")
	}
	var route liveHistoryRoute
	if len(objects) == 0 || objects[0].LiveRoute == "" || schemas.Unmarshal([]byte(objects[0].LiveRoute), &route) != nil || strings.TrimSpace(route.Model) == "" {
		return fail(404, "stored Live session routing is unavailable; use a finalized session stored through this gateway")
	}
	backend := route.Backend
	if providerUtils.JSONFieldExists(body, "session.delegation") {
		if start == nil {
			return fail(400, "invalid fork delegation")
		}
		backend, err = liveBackendModel(start, req.providerKey)
		if err != nil {
			return fail(400, err.Error())
		}
	}
	return liveTarget{provider: req.provider, providerKey: req.providerKey, voiceModel: route.Model, backendModel: backend, keyID: route.KeyID}, nil
}

// rewriteLiveForkModels leaves the inherited model absent from the wire. Only an explicit
// Responses model override can require alias resolution.
func rewriteLiveForkModels(body []byte, start *schemas.LiveSession, admission *liveAdmission) ([]byte, error) {
	if start == nil || start.Delegation == nil || start.Delegation.Responses == nil || admission.backendModel == "" {
		return body, nil
	}
	if start.Model != "" {
		return nil, errors.New("a Live fork cannot override the inherited model")
	}
	return setLiveModel(body, "session.delegation.responses.model", start.Delegation.Responses.Model, admission.key.Aliases.Resolve(admission.backendModel))
}
