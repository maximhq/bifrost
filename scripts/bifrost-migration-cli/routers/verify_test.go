package routers

import (
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyEdit pins that an edited file is accepted only when it holds exactly the input with the
// plan applied: a file that lost another setting, kept a removed key or misses a router is refused.
func TestVerifyEdit(t *testing.T) {
	input := []byte(`{"client": {"x": 1}, "governance": {"budgets": [], "routing_rules": [{"id": "rr-1"}]}, "model_routers": [{"id": "old", "routing": {"priority": 0}}]}`)
	router := conditionalRouter("rr-1", 0)
	data, err := routerJSON(router)
	require.NoError(t, err)
	p := &plan{routers: []configstore.ModelRouter{router}, moved: map[int]int{0: 1}}
	good := []byte(`{"client": {"x": 1}, "governance": {"budgets": []}, "model_routers": [{"id": "old", "routing": {"priority": 1}}, ` + string(data) + `]}`)
	require.NoError(t, verifyEdit(input, good, p, jsonLayout))

	for name, bad := range map[string]string{
		"another setting lost": `{"governance": {"budgets": []}, "model_routers": [{"id": "old", "routing": {"priority": 1}}, ` + string(data) + `]}`,
		"a removed key kept":   `{"client": {"x": 1}, "governance": {"budgets": [], "routing_rules": []}, "model_routers": [{"id": "old", "routing": {"priority": 1}}, ` + string(data) + `]}`,
		"a router missing":     `{"client": {"x": 1}, "governance": {"budgets": []}, "model_routers": [{"id": "old", "routing": {"priority": 1}}]}`,
		"a priority not moved": `{"client": {"x": 1}, "governance": {"budgets": []}, "model_routers": [{"id": "old", "routing": {"priority": 0}}, ` + string(data) + `]}`,
	} {
		assert.ErrorIs(t, verifyEdit(input, []byte(bad), p, jsonLayout), errEditMismatch, name)
	}
}
