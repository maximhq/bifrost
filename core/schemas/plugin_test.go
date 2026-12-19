package schemas

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCaseInsensitiveLookup(t *testing.T) {
	tests := []struct {
		name     string
		data     map[string]string
		key      string
		expected string
	}{
		{
			name:     "nil map returns empty string",
			data:     nil,
			key:      "Content-Type",
			expected: "",
		},
		{
			name:     "empty key returns empty string",
			data:     map[string]string{"Content-Type": "application/json"},
			key:      "",
			expected: "",
		},
		{
			name:     "key not found returns empty string",
			data:     map[string]string{"Content-Type": "application/json"},
			key:      "Authorization",
			expected: "",
		},
		{
			name:     "exact match",
			data:     map[string]string{"Content-Type": "application/json"},
			key:      "Content-Type",
			expected: "application/json",
		},
		{
			name:     "lowercase key match - map has lowercase key",
			data:     map[string]string{"content-type": "application/json"},
			key:      "Content-Type",
			expected: "application/json",
		},
		{
			name:     "lowercase key match - query is lowercase",
			data:     map[string]string{"content-type": "application/json"},
			key:      "content-type",
			expected: "application/json",
		},
		{
			name:     "case-insensitive iteration - map has mixed case",
			data:     map[string]string{"Content-Type": "application/json"},
			key:      "content-type",
			expected: "application/json",
		},
		{
			name:     "case-insensitive iteration - uppercase query",
			data:     map[string]string{"Content-Type": "application/json"},
			key:      "CONTENT-TYPE",
			expected: "application/json",
		},
		{
			name:     "multiple keys - finds correct one",
			data:     map[string]string{"Accept": "text/html", "Content-Type": "application/json"},
			key:      "content-type",
			expected: "application/json",
		},
		// x-bf-vk header variations
		{
			name:     "x-bf-vk exact match lowercase",
			data:     map[string]string{"x-bf-vk": "sk-bf-test123"},
			key:      "x-bf-vk",
			expected: "sk-bf-test123",
		},
		{
			name:     "x-bf-vk mixed case in map",
			data:     map[string]string{"X-Bf-Vk": "sk-bf-test123"},
			key:      "x-bf-vk",
			expected: "sk-bf-test123",
		},
		{
			name:     "x-bf-vk uppercase in map",
			data:     map[string]string{"X-BF-VK": "sk-bf-test123"},
			key:      "x-bf-vk",
			expected: "sk-bf-test123",
		},
		// authorization header variations
		{
			name:     "authorization exact match lowercase",
			data:     map[string]string{"authorization": "Bearer sk-bf-test123"},
			key:      "authorization",
			expected: "Bearer sk-bf-test123",
		},
		{
			name:     "authorization capitalized in map",
			data:     map[string]string{"Authorization": "Bearer sk-bf-test123"},
			key:      "authorization",
			expected: "Bearer sk-bf-test123",
		},
		{
			name:     "authorization uppercase in map",
			data:     map[string]string{"AUTHORIZATION": "Bearer sk-bf-test123"},
			key:      "authorization",
			expected: "Bearer sk-bf-test123",
		},
		// x-api-key header variations
		{
			name:     "x-api-key exact match lowercase",
			data:     map[string]string{"x-api-key": "sk-bf-apikey123"},
			key:      "x-api-key",
			expected: "sk-bf-apikey123",
		},
		{
			name:     "x-api-key mixed case in map",
			data:     map[string]string{"X-Api-Key": "sk-bf-apikey123"},
			key:      "x-api-key",
			expected: "sk-bf-apikey123",
		},
		{
			name:     "x-api-key uppercase in map",
			data:     map[string]string{"X-API-KEY": "sk-bf-apikey123"},
			key:      "x-api-key",
			expected: "sk-bf-apikey123",
		},
		// x-goog-api-key header variations
		{
			name:     "x-goog-api-key exact match lowercase",
			data:     map[string]string{"x-goog-api-key": "sk-bf-google123"},
			key:      "x-goog-api-key",
			expected: "sk-bf-google123",
		},
		{
			name:     "x-goog-api-key mixed case in map",
			data:     map[string]string{"X-Goog-Api-Key": "sk-bf-google123"},
			key:      "x-goog-api-key",
			expected: "sk-bf-google123",
		},
		{
			name:     "x-goog-api-key uppercase in map",
			data:     map[string]string{"X-GOOG-API-KEY": "sk-bf-google123"},
			key:      "x-goog-api-key",
			expected: "sk-bf-google123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := caseInsensitiveLookup(tt.data, tt.key)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHTTPRequest_CaseInsensitiveHeaderLookup(t *testing.T) {
	tests := []struct {
		name     string
		headers  map[string]string
		key      string
		expected string
	}{
		{
			name:     "exact match",
			headers:  map[string]string{"Content-Type": "application/json"},
			key:      "Content-Type",
			expected: "application/json",
		},
		{
			name:     "case-insensitive match",
			headers:  map[string]string{"Content-Type": "application/json"},
			key:      "content-type",
			expected: "application/json",
		},
		{
			name:     "authorization header",
			headers:  map[string]string{"Authorization": "Bearer token123"},
			key:      "authorization",
			expected: "Bearer token123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &HTTPRequest{Headers: tt.headers}
			result := req.CaseInsensitiveHeaderLookup(tt.key)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHTTPRequest_CaseInsensitiveQueryLookup(t *testing.T) {
	tests := []struct {
		name     string
		query    map[string]string
		key      string
		expected string
	}{
		{
			name:     "exact match",
			query:    map[string]string{"apiKey": "test123"},
			key:      "apiKey",
			expected: "test123",
		},
		{
			name:     "case-insensitive match",
			query:    map[string]string{"ApiKey": "test123"},
			key:      "apikey",
			expected: "test123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &HTTPRequest{Query: tt.query}
			result := req.CaseInsensitiveQueryLookup(tt.key)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHTTPRequestCombinedHeadersResetOnRelease(t *testing.T) {
	req := AcquireHTTPRequest()
	req.MarkHeaderCombined("X-Repeated-Header")
	assert.True(t, req.HeaderWasCombined("x-repeated-header"))
	ReleaseHTTPRequest(req)

	reused := AcquireHTTPRequest()
	defer ReleaseHTTPRequest(reused)
	assert.False(t, reused.HeaderWasCombined("X-Repeated-Header"))
}

func BenchmarkHTTPRequestHeaderWasCombinedMixed(b *testing.B) {
	const headerCount = 500

	req := &HTTPRequest{}
	keys := make([]string, 0, 2*headerCount)
	for i := range headerCount {
		key := fmt.Sprintf("X-Repeated-%d", i)
		req.MarkHeaderCombined(key)
		keys = append(keys, key)
	}
	for i := range headerCount {
		keys = append(keys, fmt.Sprintf("X-Single-%d", i))
	}

	b.ReportAllocs()
	for b.Loop() {
		found := 0
		for _, key := range keys {
			if req.HeaderWasCombined(key) {
				found++
			}
		}
		if found != headerCount {
			b.Fatalf("found %d combined headers, want %d", found, headerCount)
		}
	}
}

func TestHTTPResponseMetadataHeaderHelpers(t *testing.T) {
	resp := &HTTPResponseMetadata{
		Headers: map[string]string{"X-Custom-Header": "old"},
	}

	assert.Equal(t, "old", resp.Header("x-custom-header"))
	resp.SetHeader("x-custom-header", "new")
	assert.Equal(t, "new", resp.Header("X-Custom-Header"))
	assert.Len(t, resp.Headers, 1, "SetHeader should not leave differently-cased duplicates")

	resp.DeleteHeader("X-CUSTOM-HEADER")
	assert.Empty(t, resp.Header("x-custom-header"))
	assert.Empty(t, resp.Headers)
}

func TestHTTPResponseMetadataPoolReset(t *testing.T) {
	resp := AcquireHTTPResponseMetadata()
	resp.StatusCode = 201
	resp.SetHeader("X-Test", "value")
	ReleaseHTTPResponseMetadata(resp)

	reused := AcquireHTTPResponseMetadata()
	defer ReleaseHTTPResponseMetadata(reused)
	assert.Zero(t, reused.StatusCode)
	assert.Empty(t, reused.Headers)
}

// llmMCPPlugin implements LLMPlugin and MCPPlugin with hooks that do nothing.
type llmMCPPlugin struct{ name string }

func (p *llmMCPPlugin) GetName() string { return p.name }
func (p *llmMCPPlugin) Cleanup() error  { return nil }
func (p *llmMCPPlugin) PreRequestHook(*BifrostContext, *BifrostRequest) error {
	return nil
}
func (p *llmMCPPlugin) PreLLMHook(_ *BifrostContext, req *BifrostRequest) (*BifrostRequest, *LLMPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *llmMCPPlugin) PostLLMHook(_ *BifrostContext, resp *BifrostResponse, err *BifrostError) (*BifrostResponse, *BifrostError, error) {
	return resp, err, nil
}
func (p *llmMCPPlugin) PreMCPHook(_ *BifrostContext, req *BifrostMCPRequest) (*BifrostMCPRequest, *MCPPluginShortCircuit, error) {
	return req, nil, nil
}
func (p *llmMCPPlugin) PostMCPHook(_ *BifrostContext, resp *BifrostMCPResponse, err *BifrostError) (*BifrostMCPResponse, *BifrostError, error) {
	return resp, err, nil
}

// declaringPlugin has every LLM and MCP hook method but declares only some kinds.
type declaringPlugin struct {
	llmMCPPlugin
	kinds []PluginType
}

func (p *declaringPlugin) DeclaresPluginType(t PluginType) bool {
	for _, kind := range p.kinds {
		if kind == t {
			return true
		}
	}
	return false
}

func TestAsPluginHelpersFollowTheGoTypeWithoutADeclarer(t *testing.T) {
	plugin := &llmMCPPlugin{name: "plain"}
	if _, ok := AsLLMPlugin(plugin); !ok {
		t.Error("an LLMPlugin without a declarer must join the LLM pipeline")
	}
	if _, ok := AsMCPPlugin(plugin); !ok {
		t.Error("an MCPPlugin without a declarer must join the MCP pipeline")
	}
	if _, ok := AsHTTPTransportPlugin(plugin); ok {
		t.Error("a plugin without HTTP transport methods must not join the HTTP pipeline")
	}
	if _, ok := AsObservabilityPlugin(plugin); ok {
		t.Error("a plugin without Inject must not be an observability plugin")
	}
}

func TestAsPluginHelpersHonourDeclaredKinds(t *testing.T) {
	plugin := &declaringPlugin{llmMCPPlugin: llmMCPPlugin{name: "scripted"}, kinds: []PluginType{PluginTypeMCP, PluginTypeHTTP}}
	if _, ok := AsLLMPlugin(plugin); ok {
		t.Error("a plugin that declines LLM hooks must stay out of the LLM pipeline")
	}
	if _, ok := AsMCPPlugin(plugin); !ok {
		t.Error("a plugin that declares MCP hooks must join the MCP pipeline")
	}
	if _, ok := AsHTTPTransportPlugin(plugin); ok {
		t.Error("declaring a kind never adds one the Go type does not implement")
	}
	none := &declaringPlugin{llmMCPPlugin: llmMCPPlugin{name: "empty"}}
	if _, ok := AsLLMPlugin(none); ok {
		t.Error("a plugin that declares nothing joins no pipeline")
	}
	if _, ok := AsMCPPlugin(none); ok {
		t.Error("a plugin that declares nothing joins no pipeline")
	}
}

// connectionPlugin is a declaringPlugin that also has the MCP connection hook methods.
type connectionPlugin struct{ declaringPlugin }

func (p *connectionPlugin) PreMCPConnectionHook(_ *BifrostContext, req *BifrostMCPConnectRequest) (*BifrostMCPConnectRequest, *MCPConnectionShortCircuit, error) {
	return req, nil, nil
}
func (p *connectionPlugin) PostMCPConnectionHook(_ *BifrostContext, resp *BifrostMCPConnectResponse, err *BifrostError) (*BifrostMCPConnectResponse, *BifrostError, error) {
	return resp, err, nil
}

func TestAsMCPConnectionPluginRequiresTheMCPKind(t *testing.T) {
	// Connection hooks run only for plugins in the MCP pipeline, so a declarer that declines MCP
	// hooks is no connection plugin either, whatever it declares about connections.
	for _, tc := range []struct {
		name  string
		kinds []PluginType
		want  bool
	}{
		{"connection and mcp", []PluginType{PluginTypeMCP, PluginTypeMCPConnection}, true},
		{"connection only", []PluginType{PluginTypeMCPConnection}, false},
		{"mcp only", []PluginType{PluginTypeMCP}, false},
	} {
		p := &connectionPlugin{declaringPlugin{llmMCPPlugin: llmMCPPlugin{name: tc.name}, kinds: tc.kinds}}
		_, gotConn := AsMCPConnectionPlugin(p)
		_, gotMCP := AsMCPPlugin(p)
		if gotConn != tc.want {
			t.Errorf("%s: AsMCPConnectionPlugin = %t, want %t", tc.name, gotConn, tc.want)
		}
		if gotConn && !gotMCP {
			t.Errorf("%s: a connection plugin must also join the MCP pipeline that dispatches its hooks", tc.name)
		}
	}
	plain := &connectionPlugin{declaringPlugin{llmMCPPlugin: llmMCPPlugin{name: "plain"}}}
	if _, ok := AsMCPConnectionPlugin(struct{ MCPConnectionPlugin }{plain}); !ok {
		t.Error("a connection plugin without a declarer must keep its connection hooks")
	}
}

// BenchmarkAsLLMPlugin measures the declarer check an As*Plugin call adds to a type assertion.
func BenchmarkAsLLMPlugin(b *testing.B) {
	for _, tc := range []struct {
		name   string
		plugin BasePlugin
	}{
		{"plain", &llmMCPPlugin{name: "plain"}},
		{"declaring", &declaringPlugin{llmMCPPlugin: llmMCPPlugin{name: "scripted"}, kinds: []PluginType{PluginTypeLLM}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, ok := AsLLMPlugin(tc.plugin); !ok {
					b.Fatal("not an LLM plugin")
				}
			}
		})
	}
}

// nanPlugin is a comparable value plugin that does not compare equal to itself once weight is NaN.
type nanPlugin struct {
	name   string
	weight float64
	ratio  complex128
}

func (p nanPlugin) GetName() string { return p.name }
func (p nanPlugin) Cleanup() error  { return nil }

// TestSamePluginInstanceHoldsForAValueThatDoesNotEqualItself pins that a value plugin is the same
// instance as its own copy even when == says otherwise, and still differs from another value.
func TestSamePluginInstanceHoldsForAValueThatDoesNotEqualItself(t *testing.T) {
	for _, p := range []nanPlugin{
		{name: "nan", weight: math.NaN()},
		{name: "nan", ratio: complex(math.NaN(), 1)},
	} {
		copied := p
		if !SamePluginInstance(p, copied) {
			t.Errorf("%+v is not the same instance as its copy", p)
		}
		other := p
		other.name = "other"
		if SamePluginInstance(p, other) {
			t.Errorf("%+v is the same instance as a value with another name", p)
		}
	}
	if SamePluginInstance(nanPlugin{name: "a", weight: 1}, nanPlugin{name: "a", weight: 2}) {
		t.Error("values with different weights are the same instance")
	}
	shared := &nanPlugin{name: "p"}
	if !SamePluginInstance(shared, shared) || SamePluginInstance(shared, &nanPlugin{name: "p"}) {
		t.Error("a pointer plugin is the same instance as itself only")
	}
}

func TestPluginSourceValidate(t *testing.T) {
	starlark, goType, bogus := CustomPluginTypeStarlark, CustomPluginTypeGo, CustomPluginType("wasm")
	for _, tc := range []struct {
		name string
		cfg  PluginConfig
		kind CustomPluginType
		err  string
	}{
		{name: "go path", cfg: PluginConfig{Path: Ptr("/p.so")}, kind: CustomPluginTypeGo},
		{name: "inline source implies starlark", cfg: PluginConfig{Source: Ptr("x = 1")}, kind: CustomPluginTypeStarlark},
		{name: "starlark path with pin", cfg: PluginConfig{Type: &starlark, Path: Ptr("/p.star"), SHA256: Ptr("ab")}, kind: CustomPluginTypeStarlark},
		{name: "go with source", cfg: PluginConfig{Type: &goType, Path: Ptr("/p.so"), Source: Ptr("x")}, kind: CustomPluginTypeGo, err: "apply to starlark plugins only"},
		{name: "go without path", cfg: PluginConfig{Type: &goType}, kind: CustomPluginTypeGo, err: "needs a path"},
		{name: "starlark with both", cfg: PluginConfig{Type: &starlark, Path: Ptr("/p.star"), Source: Ptr("x")}, kind: CustomPluginTypeStarlark, err: "exactly one of source or path"},
		{name: "starlark with neither", cfg: PluginConfig{Type: &starlark}, kind: CustomPluginTypeStarlark, err: "exactly one of source or path"},
		{name: "pin on inline source", cfg: PluginConfig{Source: Ptr("x"), SHA256: Ptr("ab")}, kind: CustomPluginTypeStarlark, err: "sha256 applies"},
		{name: "negative limit", cfg: PluginConfig{Source: Ptr("x"), StarlarkLimits: &StarlarkPluginLimits{MaxSteps: -1}}, kind: CustomPluginTypeStarlark, err: "must not be negative"},
		{name: "unknown type", cfg: PluginConfig{Type: &bogus, Path: Ptr("/p.wasm")}, kind: "wasm", err: `unknown plugin type "wasm"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.cfg.CustomSource()
			if !assert.NotNil(t, src) {
				return
			}
			assert.Equal(t, tc.kind, src.Kind())
			err := src.Validate()
			if tc.err == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.err)
			}
		})
	}
	assert.Nil(t, (&PluginConfig{Name: "logging"}).CustomSource(), "a built-in plugin has no source")
}

func TestStarlarkPluginLimitsDefaultToCodeMode(t *testing.T) {
	got := StarlarkPluginLimits{MaxSteps: 5}.WithDefaults()
	assert.Equal(t, 5, got.MaxSteps)
	assert.Equal(t, DefaultCodeModeMaxMemoryBytes, got.MaxMemoryBytes)
	assert.Equal(t, DefaultCodeModeMaxValueBytes, got.MaxValueBytes)
	assert.Equal(t, DefaultCodeModeMaxNestingDepth, got.MaxNestingDepth)
	assert.ErrorContains(t, StarlarkPluginLimits{MaxValueBytes: 1}.Validate(), "max_value_bytes must be at least")
	assert.ErrorContains(t, StarlarkPluginLimits{MaxNestingDepth: MaxCodeModeNestingDepth + 1}.Validate(), "max_nesting_depth must be at most")
}
