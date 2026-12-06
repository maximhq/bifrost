package cliproxyapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

func (s *fakeStore) GetVirtualKeys(_ context.Context) ([]tables.TableVirtualKey, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.keys, nil
}

func (s *fakeStore) GetVirtualKey(_ context.Context, id string) (*tables.TableVirtualKey, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.byID != nil {
		if vk, ok := s.byID[id]; ok {
			return vk, nil
		}
		return nil, configstore.ErrNotFound
	}
	for i := range s.keys {
		if s.keys[i].ID == id {
			return &s.keys[i], nil
		}
	}
	return nil, configstore.ErrNotFound
}

func testKey() tables.TableVirtualKey {
	active := true
	return tables.TableVirtualKey{
		ID:       "vk-1",
		Name:     "primary",
		IsActive: &active,
		ProviderConfigs: []tables.TableVirtualKeyProviderConfig{
			{
				Provider:      "openai",
				AllowedModels: schemas.WhiteList{"gpt-4o", "*"},
			},
		},
	}
}

func TestCredentials(t *testing.T) {
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{testKey()}})
	result, err := p.Credentials(t.Context())
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	if len(result.Files) != 1 {
		t.Fatalf("got %d files, want 1", len(result.Files))
	}
	file := result.Files[0]
	if file.ID != "vk-1" || file.AuthIndex != "vk-1" || file.Name != "primary" || file.Provider != "openai" {
		t.Errorf("unexpected credential: %+v", file)
	}
	if file.Status != "ready" || file.Disabled || file.Unavailable {
		t.Errorf("unexpected status: %+v", file)
	}
}

func TestCredentialsMarksInactiveAndExpired(t *testing.T) {
	key := testKey()
	inactive := false
	key.IsActive = &inactive
	key.ExpiresAt = &time.Time{}
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{key}})
	result, err := p.Credentials(t.Context())
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	file := result.Files[0]
	if file.Status != "unavailable" || !file.Disabled || !file.Unavailable {
		t.Errorf("unexpected expired credential: %+v", file)
	}
}

func TestCredentialModels(t *testing.T) {
	key := testKey()
	p := newTestPlugin(t, &fakeStore{keys: []tables.TableVirtualKey{key}})
	result, err := p.CredentialModels(t.Context(), "vk-1")
	if err != nil {
		t.Fatalf("CredentialModels: %v", err)
	}
	if len(result.Models) != 1 || result.Models[0].ID != "gpt-4o" {
		t.Fatalf("unexpected models: %+v", result.Models)
	}
	if _, err := p.CredentialModels(t.Context(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key error = %v, want ErrNotFound", err)
	}
}

func TestModelAllowed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		allowed   schemas.WhiteList
		blacklist schemas.BlackList
		want      bool
	}{
		{"allow list", "gpt-4o", schemas.WhiteList{"gpt-4o"}, nil, true},
		{"deny by default", "gpt-4o", nil, nil, false},
		{"wildcard allow", "gpt-4o", schemas.WhiteList{"*"}, nil, true},
		{"explicit block", "gpt-4o", schemas.WhiteList{"*"}, schemas.BlackList{"gpt-4o"}, false},
		{"wildcard block", "gpt-4o", schemas.WhiteList{"*"}, schemas.BlackList{"*"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelAllowed(tc.model, tc.allowed, tc.blacklist); got != tc.want {
				t.Errorf("modelAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}
