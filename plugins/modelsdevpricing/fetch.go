package modelsdevpricing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
)

const (
	fetchTimeout    = 60 * time.Second
	maxCatalogBytes = 50 << 20 // 50 MiB, same bound as the MCP library feed
)

var newHTTPClient = network.NewPrivateNetworkHTTPClient

// modelsDevPayload mirrors https://models.dev/api.json. Unknown fields are
// ignored so extra upstream metadata does not break the fetch.
type modelsDevPayload map[string]modelsDevProvider

type modelsDevProvider struct {
	ID     string                    `json:"id"`
	Name   string                    `json:"name"`
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	Family           string              `json:"family"`
	CanonicalModelID string              `json:"canonical_model_id"`
	Status           string              `json:"status"`
	Reasoning        bool                `json:"reasoning"`
	ToolCall         bool                `json:"tool_call"`
	Temperature      bool                `json:"temperature"`
	StructuredOutput bool                `json:"structured_output"`
	Modalities       modelsDevModalities `json:"modalities"`
	Limit            modelsDevLimit      `json:"limit"`
	Cost             modelsDevCost       `json:"cost"`
}

type modelsDevModalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

type modelsDevLimit struct {
	Context int64 `json:"context"`
	Output  int64 `json:"output"`
}

type modelsDevCost struct {
	Input           *float64        `json:"input"`
	Output          *float64        `json:"output"`
	CacheRead       *float64        `json:"cache_read"`
	CacheWrite      *float64        `json:"cache_write"`
	ContextOver200k *modelsDevRates `json:"context_over_200k"`
	Tiers           []modelsDevTier `json:"tiers"`
}

type modelsDevRates struct {
	Input     *float64 `json:"input"`
	Output    *float64 `json:"output"`
	CacheRead *float64 `json:"cache_read"`
}

type modelsDevTier struct {
	Rates modelsDevRates `json:"-"`
	Tier  struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"tier"`
}

// UnmarshalJSON reads a tier object: the rates are siblings of the "tier"
// descriptor, so trailing-comma-free decoding into modelsDevRates is enough.
func (t *modelsDevTier) UnmarshalJSON(data []byte) error {
	type plain struct {
		modelsDevRates
		Tier struct {
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"tier"`
	}
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	t.Rates = p.modelsDevRates
	t.Tier = p.Tier
	return nil
}

// fetchCatalog downloads and parses the catalog at rawURL. A file:// URL is
// read from disk, matching the datasheet feeds so air-gapped tests can use a
// committed fixture.
func fetchCatalog(ctx context.Context, rawURL string) (modelsDevPayload, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("models.dev: parse URL: %w", err)
	}

	var data []byte
	if parsed.Scheme == "file" {
		data, err = os.ReadFile(datasheet.FilePathFromURL(parsed))
		if err != nil {
			return nil, fmt.Errorf("models.dev: read catalog file: %w", err)
		}
	} else {
		if err := bifrost.ValidateExternalURL(rawURL, true); err != nil {
			return nil, fmt.Errorf("models.dev: URL validation failed: %w", err)
		}
		client := newHTTPClient(fetchTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("models.dev: create request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("models.dev: download catalog: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("models.dev: HTTP %d", resp.StatusCode)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
		if err != nil {
			return nil, fmt.Errorf("models.dev: read response: %w", err)
		}
		if len(data) > maxCatalogBytes {
			return nil, fmt.Errorf("models.dev: catalog exceeds %d bytes", maxCatalogBytes)
		}
	}

	var payload modelsDevPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("models.dev: unmarshal catalog: %w", err)
	}
	return payload, nil
}
