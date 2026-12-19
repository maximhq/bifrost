package routers

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// routerJSON is router as one compact model_routers entry, with its fields in the order a person
// writes them: who it is, its classifier settings when it is a classifier router, then what it
// routes to and which requests it takes. It writes only fields config.json's schema declares, so
// the tier boundaries, which no classifier reads, are left out, and so are a conditional router's
// classifier settings, which the gateway drops.
func routerJSON(router configstore.ModelRouter) ([]byte, error) {
	mode := tables.NormalizeModelRouterMode(router.Mode)
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	field := func(key string, value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("model router %q: %s: %w", router.ID, key, err)
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		name, _ := json.Marshal(key)
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(data)
		return nil
	}
	fields := []struct {
		key   string
		value any
		skip  bool
	}{
		{key: "id", value: router.ID},
		{key: "name", value: router.Name},
		{key: "description", value: router.Description, skip: router.Description == ""},
		{key: "mode", value: mode},
		{key: "migration", value: router.Migration, skip: router.Migration == nil},
	}
	if mode == tables.ModelRouterModeClassifier {
		settings := router.ComplexityAnalyzerConfig
		fields = append(fields, []struct {
			key   string
			value any
			skip  bool
		}{
			{key: "classifier", value: settings.Classifier, skip: settings.Classifier == ""},
			{key: "keywords", value: settings.Keywords},
			{key: "semantic", value: settings.Semantic, skip: settings.Semantic == nil},
			{key: "decision", value: settings.Decision, skip: settings.Decision == nil},
			{key: "llm", value: settings.LLM, skip: settings.LLM == nil},
			{key: "session", value: settings.Session, skip: settings.Session == nil},
			{key: "suggestions", value: settings.Suggestions, skip: settings.Suggestions == nil},
		}...)
	}
	fields = append(fields, []struct {
		key   string
		value any
		skip  bool
	}{
		{key: "targets", value: router.Targets, skip: len(router.Targets) == 0},
		{key: "routing", value: router.Routing, skip: router.Routing == nil},
	}...)
	for _, f := range fields {
		if f.skip {
			continue
		}
		if err := field(f.key, f.value); err != nil {
			return nil, err
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// routersJSON is routerJSON for each router.
func routersJSON(routers []configstore.ModelRouter) ([][]byte, error) {
	out := make([][]byte, 0, len(routers))
	for _, router := range routers {
		data, err := routerJSON(router)
		if err != nil {
			return nil, err
		}
		out = append(out, data)
	}
	return out, nil
}
