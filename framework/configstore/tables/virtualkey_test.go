package tables

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestVirtualKeyProviderConfigKeyIDs pins KeyIDs' actual empty-Keys semantics, which the Keys
// field's own comment previously contradicted: AllowAllKeys=false with no Keys rows means no
// keys allowed, not all keys allowed (matching AllowAllKeys' own comment, and the grant layer's
// deny-by-default reading of an empty KeyIDs list).
func TestVirtualKeyProviderConfigKeyIDs(t *testing.T) {
	t.Run("AllowAllKeys true returns the wildcard regardless of Keys", func(t *testing.T) {
		pc := &TableVirtualKeyProviderConfig{AllowAllKeys: true}
		got := pc.KeyIDs()
		if len(got) != 1 || got[0] != "*" {
			t.Fatalf("KeyIDs() = %v, want [\"*\"]", got)
		}
	})

	t.Run("AllowAllKeys false with no Keys means no keys allowed, not all keys", func(t *testing.T) {
		pc := &TableVirtualKeyProviderConfig{AllowAllKeys: false}
		got := pc.KeyIDs()
		if len(got) != 0 {
			t.Fatalf("KeyIDs() = %v, want an empty list (deny-by-default), not the all-keys wildcard", got)
		}
	})

	t.Run("AllowAllKeys false with specific Keys returns exactly those IDs", func(t *testing.T) {
		pc := &TableVirtualKeyProviderConfig{
			AllowAllKeys: false,
			Keys:         []TableKey{{KeyID: "key-1"}, {KeyID: "key-2"}},
		}
		got := pc.KeyIDs()
		if len(got) != 2 || got[0] != "key-1" || got[1] != "key-2" {
			t.Fatalf("KeyIDs() = %v, want [key-1 key-2]", got)
		}
	})
}

// TestVirtualKeyAssignedUserSerialization pins the tri-state assigned_user contract that the
// field's own comment, the TS VirtualKey type and useVirtualKeyUsage all depend on: a resolved
// key carries assigned_user (object or null), and a key whose assignee could not be resolved
// omits the field entirely so the UI can tell "unassigned" from "unknown" and refetch.
func TestVirtualKeyAssignedUserSerialization(t *testing.T) {
	marshalToMap := func(t *testing.T, vk TableVirtualKey) map[string]json.RawMessage {
		t.Helper()
		b, err := json.Marshal(vk)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	t.Run("resolved with an assignee emits the user", func(t *testing.T) {
		m := marshalToMap(t, TableVirtualKey{
			ID:               "vk-1",
			AssigneeResolved: true,
			AssignedUser:     &AssignedUser{ID: "user-1", Name: "Ada", Email: "ada@example.com"},
		})
		raw, ok := m["assigned_user"]
		if !ok {
			t.Fatal("expected assigned_user to be present for a resolved key")
		}
		var got AssignedUser
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal assigned_user: %v", err)
		}
		if got.Email != "ada@example.com" {
			t.Fatalf("assigned_user = %#v, want ada@example.com", got)
		}
	})

	t.Run("resolved with no assignee emits null, not an absent key", func(t *testing.T) {
		m := marshalToMap(t, TableVirtualKey{ID: "vk-1", AssigneeResolved: true})
		raw, ok := m["assigned_user"]
		if !ok {
			t.Fatal("expected assigned_user to be present (null) for a resolved, unassigned key")
		}
		if string(raw) != "null" {
			t.Fatalf("assigned_user = %s, want null", raw)
		}
	})

	t.Run("unresolved omits the key so callers can tell unknown from unassigned", func(t *testing.T) {
		m := marshalToMap(t, TableVirtualKey{ID: "vk-1"})
		if raw, ok := m["assigned_user"]; ok {
			t.Fatalf("expected assigned_user to be absent when unresolved, got %s", raw)
		}
		// The rest of the key must still serialize normally.
		if _, ok := m["id"]; !ok {
			t.Fatal("expected the remaining fields to survive the omission")
		}
	})
}

// TestVirtualKeyOwnerPair pins that a key names its one owner with a type and an id. The owner
// decides whose money a request spends, so a half-named owner must never save.
func TestVirtualKeyOwnerPair(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&TableVirtualKey{}))

	ptr := func(s string) *string { return &s }
	newKey := func(name string) TableVirtualKey {
		return TableVirtualKey{
			ID:    name,
			Name:  name,
			Value: *schemas.NewSecretVar("sk-bf-" + name),
		}
	}

	t.Run("one owner is allowed", func(t *testing.T) {
		for _, ownerType := range []string{"team", "customer", "business_unit", "none"} {
			vk := newKey("solo-" + ownerType)
			if ownerType != "none" {
				vk.OwnerType, vk.OwnerID = ptr(ownerType), ptr(ownerType+"-1")
			}
			require.NoError(t, db.Create(&vk).Error, "a key owned by %s alone must save", ownerType)
		}
	})

	t.Run("a blank owner is no owner", func(t *testing.T) {
		// JSON decoding turns "owner_id": "" into a pointer to an empty string, which must not store
		// an owner nothing resolves.
		vk := newKey("blank-owner")
		vk.OwnerType, vk.OwnerID = ptr("  "), ptr("")
		require.NoError(t, db.Create(&vk).Error, "a blank owner pair must save as no owner")

		var stored TableVirtualKey
		require.NoError(t, db.First(&stored, "id = ?", vk.ID).Error)
		assert.Nil(t, stored.OwnerType)
		assert.Nil(t, stored.OwnerID)
	})

	t.Run("a half-named owner is rejected", func(t *testing.T) {
		for name, apply := range map[string]func(*TableVirtualKey){
			"type only":          func(vk *TableVirtualKey) { vk.OwnerType = ptr("team") },
			"id only":            func(vk *TableVirtualKey) { vk.OwnerID = ptr("team-1") },
			"type with blank id": func(vk *TableVirtualKey) { vk.OwnerType, vk.OwnerID = ptr("team"), ptr(" ") },
			"blank type with id": func(vk *TableVirtualKey) { vk.OwnerType, vk.OwnerID = ptr(""), ptr("team-1") },
		} {
			vk := newKey("half-" + strings.ReplaceAll(name, " ", "-"))
			apply(&vk)
			err := db.Create(&vk).Error
			require.Error(t, err, "a key with %s must be rejected", name)
			assert.Contains(t, err.Error(), "needs both a type and an id")
		}
	})

	t.Run("owner helpers", func(t *testing.T) {
		vk := newKey("helpers")
		vk.OwnerType, vk.OwnerID = ptr("team"), ptr("team-1")
		assert.True(t, vk.OwnerIs("team", "team-1"))
		assert.False(t, vk.OwnerIs("customer", "team-1"))
		id, ok := vk.OwnerOfType("team")
		assert.True(t, ok)
		assert.Equal(t, "team-1", id)
		_, ok = vk.OwnerOfType("customer")
		assert.False(t, ok)
	})
}

// TestValidateVirtualKeyMetadata covers the entry, key and value limits and the reserved keys,
// including the load balancer's "bifrost_alb_" prefix spelled out literally so a drift from
// core's schemas.LoadBalancerMetadataPrefix value shows up here.
func TestValidateVirtualKeyMetadata(t *testing.T) {
	tooMany := make(map[string]string, MaxVirtualKeyMetadataEntries+1)
	for i := range MaxVirtualKeyMetadataEntries + 1 {
		tooMany[fmt.Sprintf("k%d", i)] = "v"
	}
	atLimit := make(map[string]string, MaxVirtualKeyMetadataEntries)
	for i := range MaxVirtualKeyMetadataEntries {
		atLimit[fmt.Sprintf("k%d", i)] = "v"
	}
	tests := []struct {
		name     string
		metadata map[string]string
		wantErr  string
	}{
		{name: "nil", metadata: nil},
		{name: "empty", metadata: map[string]string{}},
		{name: "valid keys", metadata: map[string]string{"cost_center": "cc-42", "owner.email": "a@example.com", "env-1": ""}},
		{name: "entries at limit", metadata: atLimit},
		{name: "key at max length", metadata: map[string]string{strings.Repeat("k", MaxVirtualKeyMetadataKeyLength): "v"}},
		{name: "value at max length", metadata: map[string]string{"k": strings.Repeat("é", MaxVirtualKeyMetadataValueLength)}},
		{name: "too many entries", metadata: tooMany, wantErr: "at most 50 entries"},
		{name: "empty key", metadata: map[string]string{"": "v"}, wantErr: "invalid metadata key"},
		{name: "key with space", metadata: map[string]string{"cost center": "v"}, wantErr: `invalid metadata key "cost center"`},
		{name: "key with quote", metadata: map[string]string{`a"b`: "v"}, wantErr: "invalid metadata key"},
		{name: "key too long", metadata: map[string]string{strings.Repeat("k", MaxVirtualKeyMetadataKeyLength+1): "v"}, wantErr: "invalid metadata key"},
		{name: "reserved key", metadata: map[string]string{"isAsyncRequest": "true"}, wantErr: "reserved"},
		{name: "load balancer prefix", metadata: map[string]string{"bifrost_alb_provider": "x"}, wantErr: "reserved"},
		{name: "value too long", metadata: map[string]string{"k": strings.Repeat("v", MaxVirtualKeyMetadataValueLength+1)}, wantErr: "at most 512 characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateVirtualKeyMetadata(tt.metadata)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
