package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/require"
	"github.com/twsl/bifrost/twsl/migrations"
	"github.com/twsl/bifrost/twsl/types"
)

func validCircuitBreakerPolicy(name string) types.CircuitBreakerPolicy {
	return types.CircuitBreakerPolicy{
		Name:             name,
		Enabled:          true,
		PrimaryProvider:  "azure",
		PrimaryModel:     "gpt-4o-ptu",
		FallbackProvider: "azure",
		FallbackModel:    "gpt-4o-paygo",
		Condition: types.CircuitBreakerCondition{
			Operator: "or",
			Signals: []types.CircuitBreakerSignal{{
				Source:      "response_header",
				HeaderName:  "X-Ms-Is-Spilled-Over",
				HeaderValue: "true",
			}},
		},
		DefaultCooldown: types.CircuitBreakerDuration{Duration: 45 * time.Second},
	}
}

func newTestStore(t *testing.T) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, migrations.NoopLogger())
	require.NoError(t, err)
	t.Cleanup(func() { store.Close(context.Background()) })
	require.NoError(t, migrations.RegisterCircuitBreakerTable(ctx, store.DB(), migrations.NoopLogger()))
	return store
}

func TestCircuitBreakerConfigStoreRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	empty, err := Get(ctx, store)
	require.NoError(t, err)
	require.Empty(t, empty.Policies)

	config := &types.CircuitBreakerConfig{Policies: []types.CircuitBreakerPolicy{validCircuitBreakerPolicy("spillover")}}
	require.NoError(t, Set(ctx, store, config))

	stored, err := Get(ctx, store)
	require.NoError(t, err)
	require.Len(t, stored.Policies, 1)
	require.Equal(t, "spillover", stored.Policies[0].Name)
	require.Equal(t, "OR", stored.Policies[0].Condition.Operator)
	require.Equal(t, 45*time.Second, stored.Policies[0].DefaultCooldown.Duration)

	require.NoError(t, Set(ctx, store, &types.CircuitBreakerConfig{}))
	stored, err = Get(ctx, store)
	require.NoError(t, err)
	require.Empty(t, stored.Policies)
}

func TestCircuitBreakerConfigValidation(t *testing.T) {
	policy := validCircuitBreakerPolicy("spillover")
	require.NoError(t, types.ValidateCircuitBreakerPolicy(&policy))
	require.Equal(t, "OR", policy.Condition.Operator)

	both := validCircuitBreakerPolicy("bad")
	both.Condition.Signals[0].HeaderContains = "yes"
	require.Error(t, types.ValidateCircuitBreakerPolicy(&both))

	stored := &types.CircuitBreakerConfig{Policies: []types.CircuitBreakerPolicy{both}}
	require.ErrorIs(t, types.ValidateCircuitBreakerConfig(stored), types.ErrConfigUnreadable)
}

func TestCircuitBreakerDurationJSON(t *testing.T) {
	var d types.CircuitBreakerDuration
	require.NoError(t, d.UnmarshalJSON([]byte(`"1m30s"`)))
	require.Equal(t, 90*time.Second, d.Duration)

	require.NoError(t, d.UnmarshalJSON([]byte(`30000000000`)))
	require.Equal(t, 30*time.Second, d.Duration)

	data, err := d.MarshalJSON()
	require.NoError(t, err)
	require.JSONEq(t, `"30s"`, string(data))

	require.Error(t, d.UnmarshalJSON([]byte(`"-1s"`)))
}
