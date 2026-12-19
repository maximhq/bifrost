package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const loaderTestScript = "def pre_llm_hook(ctx, req):\n    req.model = 'from-file'\n"

func writeScript(t *testing.T, name, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	return path
}

func TestStarlarkLoaderReadsALocalScript(t *testing.T) {
	path := writeScript(t, "plugin.star", loaderTestScript)
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "file", Path: &path})
	require.NoError(t, err)
	req := newChatRequest("hi")
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "from-file", req.ChatRequest.Model)
}

func TestStarlarkLoaderRefusesUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	notStar := writeScript(t, "plugin.py", loaderTestScript)
	starDir := filepath.Join(dir, "dir.star")
	require.NoError(t, os.Mkdir(starDir, 0o700))
	big := writeScript(t, "big.star", "# "+strings.Repeat("x", MaxStarlarkSourceBytes))
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"relative":         {"plugins/plugin.star", "must be absolute"},
		"not a .star file": {notStar, "must name a .star file"},
		"a directory":      {starDir, "not a regular file"},
		"too large":        {big, "exceeds"},
		"missing":          {filepath.Join(dir, "missing.star"), "cannot open"},
	} {
		t.Run(name, func(t *testing.T) {
			path := tc.path
			_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "bad", Path: &path})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestStarlarkLoaderChecksTheSHA256Pin(t *testing.T) {
	path := writeScript(t, "plugin.star", loaderTestScript)
	sum := sha256.Sum256([]byte(loaderTestScript))
	good := strings.ToUpper(hex.EncodeToString(sum[:]))
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "pinned", Path: &path, SHA256: &good})
	require.NoError(t, err)
	bad := strings.Repeat("0", 64)
	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "pinned", Path: &path, SHA256: &bad})
	require.ErrorContains(t, err, "does not match its sha256")
	src := loaderTestScript
	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "pinned", Source: &src, SHA256: &good})
	require.ErrorContains(t, err, "sha256 applies to a script loaded from path")
}

func TestStarlarkLoaderFetchesOnlyAllowlistedURLs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(loaderTestScript))
	}))
	defer server.Close()
	url := server.URL + "/plugin.star"
	loader := NewStarlarkPluginLoader(server.Client())

	t.Setenv(PluginURLAllowlistEnv, "")
	_, err := loader.Load(StarlarkPluginConfig{Name: "remote", Path: &url})
	require.ErrorContains(t, err, "is not in "+PluginURLAllowlistEnv, "with the allowlist empty no URL may load")

	t.Setenv(PluginURLAllowlistEnv, "127.0.0.1")
	p, err := loader.Load(StarlarkPluginConfig{Name: "remote", Path: &url})
	require.NoError(t, err)
	assert.Equal(t, []string{"pre_llm_hook"}, p.Hooks())

	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "remote", Path: &url})
	require.ErrorContains(t, err, "URL sources are not available")

	for _, scheme := range []string{"HTTP://", "Http://"} {
		upper := scheme + strings.TrimPrefix(url, "http://")
		p, err := loader.Load(StarlarkPluginConfig{Name: "remote", Path: &upper})
		require.NoError(t, err, "%s: a URL is one whatever the case of its scheme", scheme)
		assert.Equal(t, []string{"pre_llm_hook"}, p.Hooks())
	}
}

func TestStarlarkLoaderRejectsBadScripts(t *testing.T) {
	for name, tc := range map[string]struct {
		src  string
		want string
	}{
		"syntax error":       {"def pre_llm_hook(ctx, req)\n    pass\n", "got newline"},
		"wrong arity":        {"def pre_llm_hook(req):\n    req.model = 'x'\n", "must take exactly 2 parameters"},
		"hook not function":  {"pre_llm_hook = 1\n", "must be a function"},
		"load disabled":      {"load('x.star', 'y')\n", "load"},
		"undefined name":     {"def pre_llm_hook(ctx, req):\n    req.model = nope\n", "undefined: nope"},
		"top level fails":    {"fail('at load')\n", "at load"},
		"init with two args": {"def init(a, b):\n    pass\n", "init takes no parameters or config"},
		"cleanup with args":  {"def cleanup(x):\n    pass\n", "cleanup must be a function with no parameters"},
		"MATCH not a dict":   {"MATCH = ['openai']\n", "MATCH: must be a dict"},
		"MATCH wrong family": {"MATCH = {'pre_llm_hook': {'paths': ['/v1']}}\ndef pre_llm_hook(ctx, req):\n    req.model = 'x'\n", `key "paths" does not apply`},
	} {
		t.Run(name, func(t *testing.T) {
			src := tc.src
			_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "bad", Source: &src})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestStarlarkLoaderSourceRules(t *testing.T) {
	src, path := loaderTestScript, "/tmp/x.star"
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "both", Source: &src, Path: &path})
	require.ErrorContains(t, err, "set source or path, not both")
	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "none"})
	require.ErrorContains(t, err, "set source or path")
	huge := strings.Repeat("#", MaxStarlarkSourceBytes+1)
	_, err = NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "huge", Source: &huge})
	require.ErrorContains(t, err, "source exceeds")
	require.ErrorContains(t, CompileStarlarkPluginSource("huge", huge), "source exceeds")
	require.NoError(t, CompileStarlarkPluginSource("ok", loaderTestScript))
}

func TestStarlarkLoaderVerifyDoesNotRunTheScript(t *testing.T) {
	src := "fail('must not run')\ndef pre_llm_hook(ctx, req):\n    req.model = 'x'\n"
	require.NoError(t, NewStarlarkPluginLoader(nil).Verify(StarlarkPluginConfig{Name: "verify", Source: &src}))
	bad := "def pre_llm_hook(ctx, req)\n"
	require.Error(t, NewStarlarkPluginLoader(nil).Verify(StarlarkPluginConfig{Name: "verify", Source: &bad}))
}

func TestStarlarkLoaderLimits(t *testing.T) {
	src := loaderTestScript
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "neg", Source: &src, Limits: &schemas.StarlarkPluginLimits{MaxSteps: -1}})
	require.ErrorContains(t, err, "must not be negative")
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "defaults", Source: &src})
	require.NoError(t, err)
	assert.Equal(t, schemas.StarlarkPluginLimits{}.WithDefaults(), p.limits, "unset limits take code mode's defaults")
	assert.Equal(t, schemas.DefaultCodeModeMaxSteps, p.limits.MaxSteps)
}

func TestStarlarkConfigNumbersArriveAsInts(t *testing.T) {
	p := loadStarlark(t, `
def init(config):
    if type(config["n"]) != "int" or type(config["f"]) != "float":
        fail("types: %s %s" % (type(config["n"]), type(config["f"])))
`, map[string]any{"n": float64(3), "f": 1.5})
	assert.NotNil(t, p)
}

// TestStarlarkTypedConfigKeepsIntegersExact pins that an integer in a configuration given as a Go
// struct reaches the script exactly, as one given in a map does, also past the range a float64
// holds exactly, and that a fractional value stays a float.
func TestStarlarkTypedConfigKeepsIntegersExact(t *testing.T) {
	type typed struct {
		Big      int64   `json:"big"`
		Unsigned uint64  `json:"unsigned"`
		Whole    float64 `json:"whole"`
		Fraction float64 `json:"fraction"`
	}
	script := `
def init(config):
    if config["big"] != 9007199254740993 or config["unsigned"] != 18446744073709551615:
        fail("integers: %d %d" % (config["big"], config["unsigned"]))
    if type(config["whole"]) != "int" or type(config["fraction"]) != "float" or config["fraction"] != 1.5:
        fail("types: %s %s" % (type(config["whole"]), type(config["fraction"])))
`
	assert.NotNil(t, loadStarlark(t, script, typed{Big: 9007199254740993, Unsigned: 18446744073709551615, Whole: 3, Fraction: 1.5}), "a struct")
	assert.NotNil(t, loadStarlark(t, script, map[string]any{"big": int64(9007199254740993), "unsigned": uint64(18446744073709551615), "whole": float64(3), "fraction": 1.5}), "a map")
}

func TestStarlarkLoaderKeepsAHookReassignedOverAPlaceholder(t *testing.T) {
	p := loadStarlark(t, `
def pre_llm_hook(ctx, req):
    pass

def rewrite(ctx, req):
    req.model = "rewritten"

pre_llm_hook = rewrite
`, nil)
	assert.True(t, p.DeclaresPluginType(schemas.PluginTypeLLM), "the function bound last is the hook")
	req := newChatRequest("hi")
	_, _, err := p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "rewritten", req.ChatRequest.Model)

	placeholder := loadStarlark(t, "def pre_llm_hook(ctx, req):\n    pass\n", nil)
	assert.False(t, placeholder.DeclaresPluginType(schemas.PluginTypeLLM), "an unrebound pass-only hook is still skipped")
}

func TestStarlarkLoaderRejectsKeywordOnlyHookParameters(t *testing.T) {
	src := "def pre_llm_hook(ctx, *, req):\n    req.model = 'x'\n"
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "kw", Source: &src})
	require.ErrorContains(t, err, "pre_llm_hook must take exactly 2 parameters")
}

func TestStarlarkLoaderRejectsMatchMixingHookAndFilterKeys(t *testing.T) {
	src := `
MATCH = {"providers": ["openai"], "pre_llm_hook": {"models": ["gpt-*"]}}

def pre_llm_hook(ctx, req):
    req.model = "x"
`
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "mixed", Source: &src})
	require.ErrorContains(t, err, `MATCH: key "providers" is not a hook name`)
}

func TestStarlarkLoaderRefusesAFIFOWithoutBlocking(t *testing.T) {
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("mkfifo is not available on this platform")
	}
	path := filepath.Join(t.TempDir(), "pipe.star")
	require.NoError(t, exec.Command(mkfifo, path).Run())
	done := make(chan error, 1)
	go func() {
		_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "fifo", Path: &path})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "is not a regular file")
	case <-time.After(5 * time.Second):
		// Open the write end so a loader blocked on opening the FIFO returns, and wait for it
		// before failing, so the test leaves no goroutine behind.
		if w, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("loading a FIFO blocked waiting for a writer")
	}
}

func TestStarlarkLoaderRejectsACyclicConfig(t *testing.T) {
	cyclic := map[string]interface{}{"n": float64(1)}
	cyclic["self"] = cyclic
	src := "def pre_llm_hook(ctx, req):\n    req.model = 'x'\n"
	_, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "cycle", Source: &src, Config: cyclic})
	require.ErrorContains(t, err, "config: plugin value exceeds nesting limit")
}

func TestStarlarkLoaderTreatsAnEmptyPathAsAbsent(t *testing.T) {
	src, empty := loaderTestScript, ""
	p, err := NewStarlarkPluginLoader(nil).Load(StarlarkPluginConfig{Name: "inline", Source: &src, Path: &empty})
	require.NoError(t, err, "validation treats an empty path as absent, so loading must too")
	req := newChatRequest("hi")
	_, _, err = p.PreLLMHook(newTestContext(), req)
	require.NoError(t, err)
	assert.Equal(t, "from-file", req.ChatRequest.Model)
}
