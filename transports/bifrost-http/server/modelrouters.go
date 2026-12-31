package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/routing"
	"github.com/maximhq/bifrost/plugins/routing/complexity"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// refreshModelRouter brings a saved router's row into memory and returns its record. A row that
// cannot be read, or is stored in a form this version cannot read, keeps the router's record and
// returns the read error; a row gone by the time it is read was deleted meanwhile, so its record is
// dropped and configstore.ErrNotFound returned, as a reload of it always has. The read does not
// carry the caller's data access: the gateway serves what is saved, not what the editor can see.
// opts, when given, replace lib.RefreshRetry for the read.
func (s *BifrostHTTPServer) refreshModelRouter(ctx context.Context, id string, opts ...livestore.RefreshOption) (*registry.ModelRouter, error) {
	if err := s.refreshRows(ctx, []livestore.Ref{{Kind: livestore.KindModelRouter, ID: id}}, opts...); err != nil {
		return nil, fmt.Errorf("failed to get model router from config store: %w", err)
	}
	live, err := s.liveStore()
	if err != nil {
		return nil, err
	}
	record, ok := live.Collections.ModelRouters.Get(id)
	if !ok {
		return nil, fmt.Errorf("failed to get model router from config store: %w", configstore.ErrNotFound)
	}
	return record, nil
}

// ReloadModelRouter brings a saved model router into memory and serves it. A router the routing plugin cannot build is a *lib.NotAppliedError, with
// the router built before, if any, still serving. Without the routing plugin it returns that plugin's
// error after refreshing, so memory follows the database either way.
func (s *BifrostHTTPServer) ReloadModelRouter(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	routingPlugin, pluginErr := s.getRoutingPlugin()
	record, err := s.refreshModelRouter(ctx, id, opts...)
	if pluginErr != nil {
		return fmt.Errorf("routing plugin not found: %w", pluginErr)
	}
	if err != nil {
		return err
	}
	return lib.NotApplied(livestore.KindModelRouter, id, routingPlugin.ReloadModelRouter(&record.Router))
}

// ReloadModelRouterTargets brings a saved router's targets into memory without reconfiguring its
// classifiers, so changing which model a tier gets never restarts a semantic warmup. The router
// reads its targets from the record. An edit of the rest of the router that this node had not
// followed is served with them (serveMissedModelRouterEdit). configstore.ErrNotFound means the
// plugin does not serve the router.
func (s *BifrostHTTPServer) ReloadModelRouterTargets(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	routingPlugin, pluginErr := s.getRoutingPlugin()
	before := s.heldModelRouter(id)
	record, err := s.refreshModelRouter(ctx, id, opts...)
	if pluginErr != nil {
		return fmt.Errorf("routing plugin not found: %w", pluginErr)
	}
	if err != nil {
		return err
	}
	if served, err := serveMissedModelRouterEdit(routingPlugin, before, &record.Router); served {
		return lib.NotApplied(livestore.KindModelRouter, id, err)
	}
	// A conditional router has no classifier, so it is served from its record alone.
	if !routingPlugin.ServesModelRouter(id) {
		return configstore.ErrNotFound
	}
	if record.Router.Routing != nil && !reflect.DeepEqual(before.Routing, record.Router.Routing) {
		return lib.NotApplied(livestore.KindModelRouter, id, routingPlugin.SetModelRouterRouting(id, *record.Router.Routing))
	}
	return nil
}

// ReloadModelRouterRouting brings a saved router's routing into memory and records it for matching,
// leaving the router's classifiers and targets as they are, unless this node had not followed an
// edit of them, which is then served too (serveMissedModelRouterEdit). Routing the plugin refuses is
// a *lib.NotAppliedError.
func (s *BifrostHTTPServer) ReloadModelRouterRouting(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	routingPlugin, pluginErr := s.getRoutingPlugin()
	before := s.heldModelRouter(id)
	record, err := s.refreshModelRouter(ctx, id, opts...)
	if pluginErr != nil {
		return fmt.Errorf("routing plugin not found: %w", pluginErr)
	}
	if err != nil {
		return err
	}
	if record.Router.Routing == nil {
		return fmt.Errorf("model router %q was read without routing", id)
	}
	if served, err := serveMissedModelRouterEdit(routingPlugin, before, &record.Router); served {
		return lib.NotApplied(livestore.KindModelRouter, id, err)
	}
	return lib.NotApplied(livestore.KindModelRouter, id, routingPlugin.SetModelRouterRouting(id, *record.Router.Routing))
}

// heldModelRouter returns the router memory holds, nil when it holds none.
func (s *BifrostHTTPServer) heldModelRouter(id string) *configstore.ModelRouter {
	live, err := s.liveStore()
	if err != nil {
		return nil
	}
	record, ok := live.Collections.ModelRouters.Get(id)
	if !ok {
		return nil
	}
	return &record.Router
}

// serveMissedModelRouterEdit serves the whole of after, as ReloadModelRouter does, when it differs
// from before, the router memory held until now, in more than its targets and its routing, and
// reports whether it did. A reload of either part reads the whole row, so an edit of the rest whose
// own reload this node missed shows in the record from then on, and nothing later would serve it. A
// router memory did not hold is served whole too. Targets and routing alone leave it to the caller,
// so neither restarts a classifier's warmup, and the row's times and the hashes kept beside the
// settings are no edit.
func serveMissedModelRouterEdit(plugin *routing.RoutingPlugin, before, after *configstore.ModelRouter) (served bool, err error) {
	if before != nil {
		rest := *before
		rest.Targets, rest.Routing, rest.ConfigHash = after.Targets, after.Routing, after.ConfigHash
		rest.ConfigHashes, rest.EmbeddingFingerprint = after.ConfigHashes, after.EmbeddingFingerprint
		rest.CreatedAt, rest.UpdatedAt = after.CreatedAt, after.UpdatedAt
		if reflect.DeepEqual(&rest, after) {
			return false, nil
		}
	}
	return true, plugin.ReloadModelRouter(after)
}

// RemoveModelRouter drops a deleted router from memory and stops serving it. Without the routing plugin it returns that plugin's error after dropping the record.
func (s *BifrostHTTPServer) RemoveModelRouter(ctx context.Context, id string) error {
	routingPlugin, pluginErr := s.getRoutingPlugin()
	err := s.removeRecord(ctx, livestore.KindModelRouter, id)
	if pluginErr != nil {
		return fmt.Errorf("routing plugin not found: %w", pluginErr)
	}
	return errors.Join(err, routingPlugin.RemoveModelRouter(id))
}

// GetModelRouterStatus reports one router's classifier readiness.
// configstore.ErrNotFound means the plugin does not serve the router.
func (s *BifrostHTTPServer) GetModelRouterStatus(_ context.Context, id string) (complexity.SemanticStatusInfo, complexity.LLMStatusInfo, error) {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return complexity.SemanticStatusInfo{}, complexity.LLMStatusInfo{}, fmt.Errorf("routing plugin not found: %w", err)
	}
	semantic, ok := routingPlugin.ModelRouterSemanticStatus(id)
	if !ok {
		return complexity.SemanticStatusInfo{}, complexity.LLMStatusInfo{}, configstore.ErrNotFound
	}
	llm, _ := routingPlugin.ModelRouterLLMStatus(id)
	return semantic, llm, nil
}

// RetryModelRouterWarmup restarts one router's failed semantic warmup.
// configstore.ErrNotFound means the plugin does not serve the router.
func (s *BifrostHTTPServer) RetryModelRouterWarmup(_ context.Context, id string) (complexity.SemanticStatusInfo, bool, error) {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return complexity.SemanticStatusInfo{}, false, fmt.Errorf("routing plugin not found: %w", err)
	}
	status, started, ok := routingPlugin.RetryModelRouterWarmup(id)
	if !ok {
		return complexity.SemanticStatusInfo{}, false, configstore.ErrNotFound
	}
	return status, started, nil
}

var _ handlers.ModelRouterClassifier = (*BifrostHTTPServer)(nil)

// ClassifyWithModelRouter classifies statements with one served router.
func (s *BifrostHTTPServer) ClassifyWithModelRouter(ctx context.Context, routerID string, inputs []routing.ModelRouterClassifyInput) (routing.ModelRouterClassifyResult, error) {
	routingPlugin, err := s.getRoutingPlugin()
	if err != nil {
		return routing.ModelRouterClassifyResult{}, fmt.Errorf("routing plugin not found: %w", err)
	}
	return routingPlugin.ClassifyWithModelRouter(ctx, routerID, inputs)
}
