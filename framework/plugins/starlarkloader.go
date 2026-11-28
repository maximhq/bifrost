package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/bytedance/sonic"
	"github.com/canonical/starlark/resolve"
	"github.com/canonical/starlark/starlark"
	"github.com/canonical/starlark/syntax"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/core/starlarkrt"
)

// MaxStarlarkSourceBytes bounds a plugin script, inline or loaded from a file or URL.
const MaxStarlarkSourceBytes = 256 * 1024

// StarlarkPluginConfig is everything needed to load a Starlark plugin.
type StarlarkPluginConfig struct {
	Name   string
	Source *string // the script itself; exclusive with Path
	Path   *string // an absolute path to a .star file, or an http(s) URL on the plugin allowlist
	SHA256 *string // optional hex digest the script from Path must match
	Config any     // the plugin's configuration, predeclared as config
	Limits *schemas.StarlarkPluginLimits
}

// StarlarkPluginLoader loads Starlark plugins. Scripts from a URL are fetched with the same
// SSRF-hardened client and URL allowlist as .so plugins; with the allowlist empty, which is the
// default, no URL loads.
type StarlarkPluginLoader struct {
	downloadClient *http.Client
}

// NewStarlarkPluginLoader returns a loader that fetches URL scripts with client, typically the
// one NewProxiedPluginDownloadClient builds.
func NewStarlarkPluginLoader(client *http.Client) *StarlarkPluginLoader {
	return &StarlarkPluginLoader{downloadClient: client}
}

// starlarkPluginDialect is the language a plugin script is written in. Recursion is off: a hook
// runs on the request path, and unbounded recursion would grow the Go stack.
var starlarkPluginDialect = &syntax.FileOptions{TopLevelControl: true, While: true, Set: true, GlobalReassign: true}

func pluginPredeclared(config starlark.Value) starlark.StringDict {
	predeclared := starlark.StringDict{"bifrost": bifrostModule, "config": config}
	for name, module := range starlarkrt.Modules {
		predeclared[name] = module
	}
	return predeclared
}

var pluginPredeclaredNames = pluginPredeclared(starlark.None)

// Verify checks that the plugin's script resolves and compiles, without running any of it.
func (l *StarlarkPluginLoader) Verify(cfg StarlarkPluginConfig) error {
	src, err := l.source(cfg)
	if err != nil {
		return err
	}
	_, _, err = compileStarlarkPlugin(cfg.Name, src)
	return err
}

// Load resolves, compiles and initializes the plugin: the script's top level runs once with
// config bound, then init() or init(config) if the script defines it, and then every global is
// frozen.
func (l *StarlarkPluginLoader) Load(cfg StarlarkPluginConfig) (*StarlarkPlugin, error) {
	limits := schemas.StarlarkPluginLimits{}
	if cfg.Limits != nil {
		if err := cfg.Limits.Validate(); err != nil {
			return nil, err
		}
		limits = *cfg.Limits
	}
	limits = limits.WithDefaults()
	src, err := l.source(cfg)
	if err != nil {
		return nil, err
	}
	file, program, err := compileStarlarkPlugin(cfg.Name, src)
	if err != nil {
		return nil, err
	}
	p := &StarlarkPlugin{name: cfg.Name, limits: limits, kinds: map[schemas.PluginType]bool{}}

	thread := p.newThread()
	thread.SetMaxSteps(int64(limits.MaxSteps))
	thread.SetMaxAllocs(int64(limits.MaxMemoryBytes))
	defer thread.Cancel("plugin loaded")
	config, err := configValue(thread, cfg.Config, limits)
	if err != nil {
		return nil, fmt.Errorf("starlark plugin %s: config: %w", cfg.Name, err)
	}
	globals, err := program.Init(thread, pluginPredeclared(config))
	if err != nil {
		return nil, fmt.Errorf("starlark plugin %s: %s", cfg.Name, truncateError(starlarkrt.Traceback(err, 6)))
	}
	if initFn, ok := globals["init"]; ok {
		fn, ok := initFn.(*starlark.Function)
		if !ok {
			return nil, fmt.Errorf("starlark plugin %s: init must be a function", cfg.Name)
		}
		var args starlark.Tuple
		switch fn.NumParams() {
		case 0:
		case 1:
			args = starlark.Tuple{config}
		default:
			return nil, fmt.Errorf("starlark plugin %s: init takes no parameters or config", cfg.Name)
		}
		if _, err := starlark.Call(thread, fn, args, nil); err != nil {
			return nil, fmt.Errorf("starlark plugin %s: init: %s", cfg.Name, truncateError(starlarkrt.Traceback(err, 6)))
		}
	}
	globals.Freeze()

	trivial := trivialFunctions(file)
	for h := starlarkHook(0); h < hookCount; h++ {
		spec := starlarkHookSpecs[h]
		value, ok := globals[spec.name]
		if !ok {
			continue
		}
		fn, ok := value.(*starlark.Function)
		if !ok {
			return nil, fmt.Errorf("starlark plugin %s: %s must be a function", cfg.Name, spec.name)
		}
		if fn.NumParams() != spec.params || fn.NumKwonlyParams() != 0 || fn.HasVarargs() || fn.HasKwargs() {
			return nil, fmt.Errorf("starlark plugin %s: %s must take exactly %d parameters", cfg.Name, spec.name, spec.params)
		}
		if trivial[fn.Position()] {
			continue
		}
		p.hooks[h] = fn
		for _, kind := range spec.kinds {
			p.kinds[kind] = true
		}
	}
	if value, ok := globals["cleanup"]; ok {
		fn, ok := value.(*starlark.Function)
		if !ok || fn.NumParams() != 0 {
			return nil, fmt.Errorf("starlark plugin %s: cleanup must be a function with no parameters", cfg.Name)
		}
		p.cleanup = fn
	}
	if err := p.compileMatch(globals["MATCH"]); err != nil {
		return nil, fmt.Errorf("starlark plugin %s: MATCH: %w", cfg.Name, err)
	}
	return p, nil
}

func truncateError(msg string) string {
	if len(msg) > maxPluginErrorBytes {
		return msg[:maxPluginErrorBytes] + "..."
	}
	return msg
}

// source returns the plugin's script from wherever its configuration points.
func (l *StarlarkPluginLoader) source(cfg StarlarkPluginConfig) ([]byte, error) {
	if cfg.Path != nil && *cfg.Path == "" {
		cfg.Path = nil // an empty path is absent, as PluginSource.Validate reads it
	}
	switch {
	case cfg.Source != nil && cfg.Path != nil:
		return nil, fmt.Errorf("starlark plugin %s: set source or path, not both", cfg.Name)
	case cfg.Source != nil:
		if cfg.SHA256 != nil {
			return nil, fmt.Errorf("starlark plugin %s: sha256 applies to a script loaded from path", cfg.Name)
		}
		if len(*cfg.Source) > MaxStarlarkSourceBytes {
			return nil, fmt.Errorf("starlark plugin %s: source exceeds %d bytes", cfg.Name, MaxStarlarkSourceBytes)
		}
		return []byte(*cfg.Source), nil
	case cfg.Path == nil || *cfg.Path == "":
		return nil, fmt.Errorf("starlark plugin %s: set source or path", cfg.Name)
	}
	path := *cfg.Path
	var src []byte
	var err error
	if isPluginURL(path) {
		if l.downloadClient == nil {
			return nil, fmt.Errorf("starlark plugin %s: URL sources are not available", cfg.Name)
		}
		src, err = fetchPlugin(path, l.downloadClient, MaxStarlarkSourceBytes)
	} else {
		src, err = readStarlarkFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("starlark plugin %s: %w", cfg.Name, err)
	}
	if cfg.SHA256 != nil {
		sum := sha256.Sum256(src)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(*cfg.SHA256)) {
			return nil, fmt.Errorf("starlark plugin %s: the script at %s does not match its sha256", cfg.Name, RedactPluginURL(path))
		}
	}
	return src, nil
}

// readStarlarkFile reads a local plugin script: an absolute path to a regular .star file no
// larger than MaxStarlarkSourceBytes.
func readStarlarkFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("path %q must be absolute", path)
	}
	if filepath.Ext(path) != ".star" {
		return nil, fmt.Errorf("path %q must name a .star file", path)
	}
	// Nonblocking, so a FIFO or device fails the regular-file check below instead of blocking
	// the open until a writer appears.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("cannot stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > MaxStarlarkSourceBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, MaxStarlarkSourceBytes)
	}
	src, err := io.ReadAll(io.LimitReader(f, MaxStarlarkSourceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if len(src) > MaxStarlarkSourceBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, MaxStarlarkSourceBytes)
	}
	return src, nil
}

func compileStarlarkPlugin(name string, src []byte) (*syntax.File, *starlark.Program, error) {
	file, program, err := starlark.SourceProgramOptions(starlarkPluginDialect, name+".star", src, pluginPredeclaredNames.Has)
	if err != nil {
		return nil, nil, fmt.Errorf("starlark plugin %s: %s", name, truncateError(err.Error()))
	}
	return file, program, nil
}

// CompileStarlarkPluginSource reports whether src compiles as a plugin script, for validating a
// script before it is saved.
func CompileStarlarkPluginSource(name, src string) error {
	if len(src) > MaxStarlarkSourceBytes {
		return fmt.Errorf("starlark plugin %s: source exceeds %d bytes", name, MaxStarlarkSourceBytes)
	}
	_, _, err := compileStarlarkPlugin(name, []byte(src))
	return err
}

// configValue converts the plugin configuration into a frozen Starlark value.
func configValue(thread *starlark.Thread, config any, limits schemas.StarlarkPluginLimits) (starlark.Value, error) {
	if config == nil {
		return starlark.None, nil
	}
	call := &proxyCall{thread: thread, limits: limits}
	goValue := config
	if _, ok := config.(map[string]interface{}); !ok {
		var err error
		if goValue, err = jsonShaped(config); err != nil {
			return nil, err
		}
	}
	normalized, err := normalizeJSONNumbers(goValue, limits.MaxNestingDepth)
	if err != nil {
		return nil, err
	}
	conv := call.conversion()
	value, err := conv.FromGo(normalized, 0)
	if err != nil {
		return nil, err
	}
	value.Freeze()
	return value, nil
}

// trivialFunctions returns the definition positions of the top-level functions whose body does
// nothing: only pass, a docstring, return, return None, or return of an argument unchanged. A
// hook like that is never called. Keying by position, not name, ties the check to the function a
// global finally holds, since a script may rebind a hook name to another function.
func trivialFunctions(file *syntax.File) map[syntax.Position]bool {
	trivial := map[syntax.Position]bool{}
	for _, stmt := range file.Stmts {
		def, ok := stmt.(*syntax.DefStmt)
		if !ok {
			continue
		}
		// Returning an argument other than ctx (the first) hands it back unchanged.
		args := map[string]bool{}
		for i, param := range def.Params {
			if id, ok := param.(*syntax.Ident); ok && i > 0 {
				args[id.Name] = true
			}
		}
		if bodyIsTrivial(def.Body, args) {
			trivial[def.Def] = true
		}
	}
	return trivial
}

// isUniversalNone reports whether id is the built-in None, not a global a script bound to that
// name.
func isUniversalNone(id *syntax.Ident) bool {
	if id.Name != "None" {
		return false
	}
	binding, ok := id.Binding.(*resolve.Binding)
	return ok && binding.Scope == resolve.Universal
}

func bodyIsTrivial(body []syntax.Stmt, args map[string]bool) bool {
	for i, stmt := range body {
		switch s := stmt.(type) {
		case *syntax.BranchStmt:
			if s.Token != syntax.PASS {
				return false
			}
		case *syntax.ExprStmt:
			lit, ok := s.X.(*syntax.Literal)
			if !ok || lit.Token != syntax.STRING || i != 0 {
				return false
			}
		case *syntax.ReturnStmt:
			if s.Result == nil {
				return true
			}
			id, ok := s.Result.(*syntax.Ident)
			return ok && (isUniversalNone(id) || args[id.Name])
		default:
			return false
		}
	}
	return true
}

// matchFamily groups the hooks that read the same MATCH keys.
type matchFamily uint8

const (
	familyNone matchFamily = iota
	familyLLM              // providers, models, request_types, streaming
	familyHTTP             // paths
	familyMCP              // mcp_clients
)

// matchFacts are what a hook call is matched on; empty fields are unknown.
type matchFacts struct {
	provider    string
	model       string
	requestType schemas.RequestType
	path        string
	mcpClient   string
}

// hookMatch is a compiled MATCH filter. A nil set matches anything.
type hookMatch struct {
	providers     map[string]bool
	models        map[string]bool
	modelPrefixes []string
	requestTypes  map[string]bool
	streaming     *bool
	pathPrefixes  []string
	mcpClients    map[string]bool
}

func (m *hookMatch) matches(f matchFacts) bool {
	if m.providers != nil && !m.providers[f.provider] {
		return false
	}
	if m.models != nil || m.modelPrefixes != nil {
		ok := m.models[f.model]
		for _, prefix := range m.modelPrefixes {
			ok = ok || strings.HasPrefix(f.model, prefix)
		}
		if !ok {
			return false
		}
	}
	if m.requestTypes != nil && !m.requestTypes[string(f.requestType)] {
		return false
	}
	if m.streaming != nil && bifrost.IsStreamRequestType(f.requestType) != *m.streaming {
		return false
	}
	if m.pathPrefixes != nil {
		ok := false
		for _, prefix := range m.pathPrefixes {
			ok = ok || strings.HasPrefix(f.path, prefix)
		}
		if !ok {
			return false
		}
	}
	if m.mcpClients != nil && !m.mcpClients[f.mcpClient] {
		return false
	}
	return true
}

var matchKeysByFamily = map[matchFamily][]string{
	familyLLM:  {"providers", "models", "request_types", "streaming"},
	familyHTTP: {"paths"},
	familyMCP:  {"mcp_clients"},
}

// compileMatch reads the script's MATCH global: either one filter for every hook, or a dict
// from hook name to that hook's filter. A hook only reads the keys of its family; a global
// filter's other keys do not apply to it.
func (p *StarlarkPlugin) compileMatch(value starlark.Value) error {
	if value == nil || value == starlark.None {
		return nil
	}
	dict, ok := value.(*starlark.Dict)
	if !ok {
		return fmt.Errorf("must be a dict")
	}
	isHook := func(name string) bool {
		for h := starlarkHook(0); h < hookCount; h++ {
			if starlarkHookSpecs[h].name == name {
				return true
			}
		}
		return false
	}
	perHook := false
	for _, k := range dict.Keys() {
		name, _ := starlark.AsString(k)
		perHook = perHook || isHook(name)
	}
	if perHook {
		for _, k := range dict.Keys() {
			if name, _ := starlark.AsString(k); !isHook(name) {
				return fmt.Errorf("key %q is not a hook name; a MATCH keyed by hook names holds only hook names", name)
			}
		}
	}
	for h := starlarkHook(0); h < hookCount; h++ {
		spec := starlarkHookSpecs[h]
		filter := dict
		if perHook {
			v, found, _ := dict.Get(starlark.String(spec.name))
			if !found {
				continue
			}
			if filter, ok = v.(*starlark.Dict); !ok {
				return fmt.Errorf("%s: must be a dict", spec.name)
			}
		}
		m, err := compileHookMatch(filter, spec, perHook)
		if err != nil {
			return err
		}
		p.match[h] = m
	}
	return nil
}

func compileHookMatch(filter *starlark.Dict, spec starlarkHookSpec, strict bool) (*hookMatch, error) {
	allowed := map[string]bool{}
	for _, family := range []matchFamily{familyLLM, familyHTTP, familyMCP} {
		for _, key := range matchKeysByFamily[family] {
			allowed[key] = family == spec.family
		}
	}
	m := &hookMatch{}
	used := false
	for _, kv := range filter.Items() {
		key, ok := starlark.AsString(kv[0])
		if !ok {
			return nil, fmt.Errorf("keys must be strings")
		}
		applies, known := allowed[key]
		if !known {
			return nil, fmt.Errorf("unknown key %q", key)
		}
		if !applies {
			if strict {
				return nil, fmt.Errorf("%s: key %q does not apply to this hook", spec.name, key)
			}
			continue
		}
		used = true
		if key == "streaming" {
			b, ok := kv[1].(starlark.Bool)
			if !ok {
				return nil, fmt.Errorf("streaming must be True or False")
			}
			streaming := bool(b)
			m.streaming = &streaming
			continue
		}
		values, err := matchStrings(key, kv[1])
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool, len(values))
		var prefixes []string
		for _, v := range values {
			if (key == "models" || key == "paths") && strings.HasSuffix(v, "*") {
				prefixes = append(prefixes, strings.TrimSuffix(v, "*"))
				continue
			}
			set[v] = true
		}
		switch key {
		case "providers":
			m.providers = set
		case "models":
			if len(set) > 0 {
				m.models = set
			}
			m.modelPrefixes = prefixes
			if m.models == nil && m.modelPrefixes == nil {
				m.models = map[string]bool{}
			}
		case "request_types":
			m.requestTypes = set
		case "paths":
			for v := range set {
				prefixes = append(prefixes, v)
			}
			if prefixes == nil {
				prefixes = []string{}
			}
			m.pathPrefixes = prefixes
		case "mcp_clients":
			m.mcpClients = set
		}
	}
	if !used {
		return nil, nil
	}
	return m, nil
}

func matchStrings(key string, v starlark.Value) ([]string, error) {
	seq, ok := v.(starlark.Sequence)
	if !ok {
		return nil, fmt.Errorf("%s must be a list of strings", key)
	}
	var out []string
	iter := seq.Iterate()
	defer iter.Done()
	var item starlark.Value
	for iter.Next(&item) {
		s, ok := starlark.AsString(item)
		if !ok {
			return nil, fmt.Errorf("%s must be a list of strings", key)
		}
		out = append(out, s)
	}
	return out, nil
}

// jsonShaped converts a configuration value of any Go type to its JSON form, keeping each number
// as the literal it was written as, so an integer is not rounded through a float.
func jsonShaped(v any) (any, error) {
	data, err := sonic.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeJSONNumbers turns the integral float64 values JSON decoding produces into int64, so
// a configured 5 reaches the script as the int 5, not 5.0, and each number literal into the
// integer it spells exactly, or a float when it has a fraction or an exponent. It refuses an
// integer literal no 64-bit integer holds, and a value nested deeper than maxDepth, which also
// stops it on a map or slice that contains itself.
func normalizeJSONNumbers(v any, maxDepth int) (any, error) {
	return normalizeJSONNumbersAt(v, 0, maxDepth)
}

func normalizeJSONNumbersAt(v any, depth, maxDepth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("plugin value exceeds nesting limit or contains a cycle")
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return i, nil
		}
		if u, err := strconv.ParseUint(x.String(), 10, 64); err == nil {
			return u, nil
		}
		if !strings.ContainsAny(x.String(), ".eE") {
			return nil, fmt.Errorf("integer %s does not fit in 64 bits", x)
		}
		f, err := x.Float64()
		if err != nil {
			return nil, err
		}
		return normalizeJSONNumbersAt(f, depth, maxDepth)
	case float64:
		if x == float64(int64(x)) {
			return int64(x), nil
		}
		return x, nil
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, item := range x {
			n, err := normalizeJSONNumbersAt(item, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
		return out, nil
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, item := range x {
			n, err := normalizeJSONNumbersAt(item, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			out[k] = n
		}
		return out, nil
	}
	return v, nil
}
