package routers

import (
	"encoding/json"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouterJSON pins the fields a written router has: a conditional router has no classifier
// settings, and no router has tier boundaries, which config.json's schema does not declare.
func TestRouterJSON(t *testing.T) {
	conditional := conditionalRouter("c", 0)
	conditional.Keywords.SimpleKeywords = []string{"dropped"}
	data, err := routerJSON(conditional)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.NotContains(t, fields, "keywords")
	assert.NotContains(t, fields, "tier_boundaries")

	classifier := configstore.ModelRouter{ID: "k", Name: "k", Mode: tables.ModelRouterModeClassifier}
	classifier.Keywords.SimpleKeywords = []string{"hi"}
	data, err = routerJSON(classifier)
	require.NoError(t, err)
	assert.Equal(t, `{"id":"k","name":"k","mode":"classifier","keywords":{"simple_keywords":["hi"],"medium_keywords":null,"complex_keywords":null}}`, string(data))
}
