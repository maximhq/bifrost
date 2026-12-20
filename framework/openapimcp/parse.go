package openapimcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	yaml "go.yaml.in/yaml/v3"
)

// methodsV3 is the deterministic walk order of path-item methods.
var methodsV3 = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}

// Parse decodes a JSON or YAML spec into the version-independent Document.
func Parse(data []byte, opts ParseOptions) (*Document, error) {
	limit := specLimit(opts.MaxBytes)
	if len(data) > limit {
		return nil, specTooLargeError{limit: limit}
	}
	tree, err := decodeTree(data)
	if err != nil {
		return nil, err
	}
	version, warnings, err := DetectVersion(tree)
	if err != nil {
		return nil, err
	}
	doc := &Document{
		OpenAPIVersion:  version.Raw,
		SecuritySchemes: map[string]SecurityScheme{},
		Warnings:        warnings,
	}
	info := asMap(tree["info"])
	doc.Title = strings.TrimSpace(asString(info["title"]))
	doc.Version = strings.TrimSpace(asString(info["version"]))
	doc.Description = strings.TrimSpace(asString(info["description"]))

	res := &resolver{root: tree, siblingsApply: !version.Swagger2 && version.Minor >= 1}
	if version.Swagger2 {
		err = parseSwagger2(tree, res, doc, opts)
	} else {
		err = parseV3(tree, version, res, doc, opts)
	}
	if err != nil {
		return nil, err
	}
	doc.Warnings = append(doc.Warnings, res.warnings...)
	if len(doc.Operations) == 0 {
		return nil, errors.New("spec declares no operations under paths")
	}
	return doc, nil
}

// decodeTree turns JSON or YAML bytes into a string-keyed tree. JSON numbers are
// kept as json.Number so re-encoding does not reformat them; YAML scalars keep
// their native Go types and non-string keys (e.g. 200:) become strings.
func decodeTree(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	if len(trimmed) == 0 {
		return nil, errors.New("openapi spec is empty")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return nil, errors.New("invalid JSON: trailing data after the document")
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("invalid spec: top level must be an object")
		}
		return m, nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	var v any
	if err := root.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	m, ok := normalizeYAML(v).(map[string]any)
	if !ok {
		return nil, errors.New("invalid spec: top level must be a mapping")
	}
	keepVersionScalarsAsWritten(&root, m)
	return m, nil
}

// keepVersionScalarsAsWritten restores the top-level swagger/openapi values to
// the text the author wrote. YAML decodes an unquoted `swagger: 2.0` as the
// number 2 and `openapi: 3.10` as 3.1, which would misread the version.
func keepVersionScalarsAsWritten(root *yaml.Node, tree map[string]any) {
	doc := root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		doc = doc.Content[0]
	}
	if doc.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(doc.Content); i += 2 {
		key, val := doc.Content[i], doc.Content[i+1]
		if (key.Value == "swagger" || key.Value == "openapi") && val.Kind == yaml.ScalarNode {
			tree[key.Value] = val.Value
		}
	}
}

func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalizeYAML(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalizeYAML(val)
		}
		return out
	case time.Time:
		return t.Format(time.RFC3339)
	default:
		return t
	}
}

// parseV3 fills doc from an OpenAPI 3.x tree.
func parseV3(tree map[string]any, version Version, res *resolver, doc *Document, opts ParseOptions) error {
	if version.HasSelf() {
		doc.Self = strings.TrimSpace(asString(tree["$self"]))
	}
	doc.Servers = parseServers(tree["servers"], doc, opts, false, "the document").servers

	components := asMap(tree["components"])
	for _, name := range sortedKeys(asMap(components["securitySchemes"])) {
		node, err := res.resolve(asMap(components["securitySchemes"])[name])
		if err != nil {
			doc.Warnings = append(doc.Warnings, fmt.Sprintf("security scheme %q skipped: %v", name, err))
			continue
		}
		doc.SecuritySchemes[name] = parseSecurityScheme(name, asMap(node), false)
	}
	doc.GlobalSecurity = parseSecurityRequirements(tree["security"])

	paths := asMap(tree["paths"])
	for _, p := range sortedKeys(paths) {
		// Only the path item's own $ref is followed here; parameters and bodies
		// are resolved per operation so one unsupported reference costs one
		// operation, not the whole path.
		itemRaw, err := res.resolveShallow(paths[p])
		if err != nil {
			if errors.Is(err, errExternalRef) {
				doc.Warnings = append(doc.Warnings, fmt.Sprintf("path %s skipped: %v", p, err))
				continue
			}
			return fmt.Errorf("path %s: %w", p, err)
		}
		item := asMap(itemRaw)
		pathParams, pathParamErr := parseParametersV3(asSlice(item["parameters"]), res)
		pathServers := parseServers(item["servers"], doc, opts, true, "path "+p)
		methods := methodsV3
		if version.HasQueryMethod() {
			methods = append(append([]string(nil), methodsV3...), "query")
		}
		for _, method := range methods {
			opRaw, ok := item[method]
			if !ok {
				continue
			}
			doc.Operations = append(doc.Operations, buildOperationV3(strings.ToUpper(method), p, asMap(opRaw), pathParams, pathParamErr, pathServers, version, res, doc, opts))
		}
		if version.HasAdditionalOperations() {
			additional := asMap(item["additionalOperations"])
			for _, method := range sortedKeys(additional) {
				doc.Operations = append(doc.Operations, buildOperationV3(strings.ToUpper(method), p, asMap(additional[method]), pathParams, pathParamErr, pathServers, version, res, doc, opts))
			}
		}
	}
	return nil
}

// buildOperationV3 builds one operation of a path item. Its servers come from
// the operation's own servers list when it declares one, else from the path
// item's, else they are left empty for the document's servers or base URL: a
// scope that declares servers decides them, so the operation is never sent to a
// parent server in their place. A declared scope with no usable entry makes the
// operation Unsupported (no tool); one with only unresolved relative entries
// sets ServersUnresolved, which only an explicit base URL serves. Parameters and
// the request body are parsed after, and their failures also set Unsupported.
func buildOperationV3(method, path string, op map[string]any, pathParams []Parameter, pathParamErr error, pathServers serverScope, version Version, res *resolver, doc *Document, opts ParseOptions) Operation {
	operation := Operation{
		ID:          strings.TrimSpace(asString(op["operationId"])),
		Method:      method,
		Path:        path,
		Summary:     strings.TrimSpace(asString(op["summary"])),
		Description: strings.TrimSpace(asString(op["description"])),
		Deprecated:  asBool(op["deprecated"]),
		Tags:        asStringSlice(op["tags"]),
		Extensions:  operationExtensions(op),
	}
	// An operation (or its path item) that declares servers is sent only to
	// them: when none of them can be used the operation gets no tool rather
	// than reaching a parent server, which may be a different endpoint.
	if !parseServers(op["servers"], doc, opts, true, "operation "+method+" "+path).apply(&operation, "operation") {
		pathServers.apply(&operation, "path")
	}
	if _, has := op["security"]; has {
		operation.HasSecurity = true
		operation.Security = parseSecurityRequirements(op["security"])
	}
	if pathParamErr != nil {
		operation.Unsupported = pathParamErr.Error()
		return operation
	}
	opParams, err := parseParametersV3(asSlice(op["parameters"]), res)
	if err != nil {
		operation.Unsupported = err.Error()
		return operation
	}
	// A parameter that accepts no value can only be omitted: an optional one
	// is left out of the tool, a required one makes the operation uncallable.
	merged := mergeParameters(pathParams, opParams)
	operation.Params = merged[:0:0]
	for _, param := range merged {
		if param.Unsupported != "" {
			if param.Required || param.In == InPath {
				operation.Unsupported = param.Unsupported
				return operation
			}
			res.warn("%s %s: optional %s left out of the tool", method, path, param.Unsupported)
			continue
		}
		operation.Params = append(operation.Params, param)
	}

	if rbRaw, ok := op["requestBody"]; ok && rbRaw != nil {
		rb, content, err := resolveRequestBody(rbRaw, res)
		if err != nil {
			operation.Unsupported = "request body: " + err.Error()
			return operation
		}
		contentType, schema, ok, reason := SelectBodyContent(content)
		if !ok && !asBool(rb["required"]) && bodyAcceptsNoValue(content) {
			res.warn("%s %s: optional request body declares schema: false and is not sent", method, path)
			return operation
		}
		if !ok {
			operation.Unsupported = reason
			return operation
		}
		operation.Body = &RequestBody{
			ContentType: contentType,
			Required:    asBool(rb["required"]),
			Description: strings.TrimSpace(asString(rb["description"])),
			Schema:      schema,
		}
		if contentType == ContentTypeForm {
			operation.Body.FormDelimiters = formEncodingDelimiters(asMap(rb["content"]))
			operation.Body.FormObjectStyles = formEncodingObjectStyles(asMap(rb["content"]))
		}
	}
	return operation
}

// operationExtensions returns an operation object's x-* keys (nil when it has
// none), so callers can act on vendor markers such as x-bifrost-destructive.
func operationExtensions(op map[string]any) map[string]any {
	var ext map[string]any
	for k, v := range op {
		if strings.HasPrefix(k, "x-") {
			if ext == nil {
				ext = map[string]any{}
			}
			ext[k] = v
		}
	}
	return ext
}

// resolveRequestBody resolves a request body and each of its media types on
// its own, so an alternative that cannot be resolved (an external $ref) is
// dropped rather than rejecting a body that offers a usable one. When every
// alternative fails, the first error is returned.
func resolveRequestBody(raw any, res *resolver) (map[string]any, map[string]any, error) {
	shallow, err := res.resolveShallow(raw)
	if err != nil {
		return nil, nil, err
	}
	rbNode := asMap(shallow)
	rb := make(map[string]any, len(rbNode))
	for k, v := range rbNode {
		if k == "content" {
			continue
		}
		resolved, err := res.resolve(v)
		if err != nil {
			return nil, nil, err
		}
		rb[k] = resolved
	}
	declared := asMap(rbNode["content"])
	content := make(map[string]any, len(declared))
	var firstErr error
	for _, mt := range sortedKeys(declared) {
		resolved, err := res.resolve(declared[mt])
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		content[mt] = resolved
	}
	if len(content) == 0 && firstErr != nil {
		return nil, nil, firstErr
	}
	rb["content"] = content
	return rb, content, nil
}

// bodyAcceptsNoValue reports whether every media type of a request body
// declares schema: false, so no body can be sent at all.
func bodyAcceptsNoValue(content map[string]any) bool {
	if len(content) == 0 {
		return false
	}
	for _, media := range content {
		if v, isBool := asMap(media)["schema"].(bool); !isBool || v {
			return false
		}
	}
	return true
}

// formEncodingObjectStyles reads how a form body's object fields are encoded
// when their encoding entry declares a style or explode: exploded form sends
// each member as its own field, packed form sends key,value pairs, deepObject
// sends field[key]=value. Fields without a declared style keep the OpenAPI
// default for objects, a JSON value.
func formEncodingObjectStyles(content map[string]any) map[string]string {
	var encoding map[string]any
	for mt, raw := range content {
		if strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0])) == ContentTypeForm {
			encoding = asMap(asMap(raw)["encoding"])
		}
	}
	out := map[string]string{}
	for field, raw := range encoding {
		enc := asMap(raw)
		style := asString(enc["style"])
		_, explodeSet := enc["explode"]
		if style == "" && !explodeSet {
			continue
		}
		if style == "" {
			style = "form"
		}
		explode := style == "form"
		if explodeSet {
			explode = asBool(enc["explode"])
		}
		switch {
		case style == "deepObject":
			out[field] = "deepObject"
		case style == "form" && explode:
			out[field] = "form"
		case style == "form":
			out[field] = "formPacked"
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// formEncodingDelimiters reads the encoding object of a form media type: a
// field with style form and explode false, or a space/pipe-delimited style,
// joins its array into one value. Fields without an entry keep the default
// (style form, explode true), which repeats the key.
func formEncodingDelimiters(content map[string]any) map[string]string {
	var encoding map[string]any
	for mt, raw := range content {
		if strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0])) == ContentTypeForm {
			encoding = asMap(asMap(raw)["encoding"])
		}
	}
	out := map[string]string{}
	for field, raw := range encoding {
		enc := asMap(raw)
		style := asString(enc["style"])
		if style == "" {
			style = "form"
		}
		explode := style == "form"
		if v, set := enc["explode"]; set {
			explode = asBool(v)
		}
		switch {
		case style == "spaceDelimited" || style == "pipeDelimited":
			out[field] = delimiterFor(style)
		case style == "form" && !explode:
			out[field] = ","
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseParametersV3 converts a 3.x parameter list, resolving $refs. An external
// $ref makes the whole list unusable (returned as an error for the operation).
func parseParametersV3(list []any, res *resolver) ([]Parameter, error) {
	params := make([]Parameter, 0, len(list))
	for _, raw := range list {
		resolved, err := res.resolve(raw)
		if err != nil {
			return nil, fmt.Errorf("parameters: %w", err)
		}
		p := asMap(resolved)
		param := Parameter{
			Name:        strings.TrimSpace(asString(p["name"])),
			In:          strings.ToLower(strings.TrimSpace(asString(p["in"]))),
			Description: strings.TrimSpace(asString(p["description"])),
			Required:    asBool(p["required"]),
			Style:       strings.TrimSpace(asString(p["style"])),
		}
		if param.Name == "" || param.In == "" || ignoredHeaderParam(param.In, param.Name) {
			continue
		}
		if param.In == InPath {
			param.Required = true
		}
		if explode, ok := p["explode"].(bool); ok {
			param.Explode = &explode
		}
		schemaValue, declared := p["schema"]
		if !declared {
			if content := asMap(p["content"]); len(content) > 0 {
				for _, mt := range sortedKeys(content) {
					schemaValue = asMap(content[mt])["schema"]
					param.ContentType = strings.ToLower(strings.TrimSpace(strings.Split(mt, ";")[0]))
					break
				}
			}
		}
		// OpenAPI 3.1 allows boolean schemas: true (like {}) accepts any value
		// and stays unconstrained; false accepts nothing.
		switch v := schemaValue.(type) {
		case bool:
			if !v {
				// Recorded rather than returned: an operation may replace a
				// path-level parameter like this with a usable one.
				param.Unsupported = fmt.Sprintf("parameter %q declares schema: false, which accepts no value", param.Name)
			}
			param.Schema = map[string]any{}
		case map[string]any:
			param.Schema = v
		default:
			param.Schema = map[string]any{"type": "string"}
		}
		params = append(params, param)
	}
	return params, nil
}

// ignoredHeaderParam reports whether a parameter is one of the header
// parameters OpenAPI says to ignore (Accept, Content-Type, Authorization): the
// request's own content negotiation and the configured credentials own them.
func ignoredHeaderParam(in, name string) bool {
	if !strings.EqualFold(strings.TrimSpace(in), InHeader) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "accept", "content-type", "authorization":
		return true
	}
	return false
}

// mergeParameters overlays operation parameters on path-item ones (same name
// and location wins at the operation level), keeping path-item order first.
func mergeParameters(pathParams, opParams []Parameter) []Parameter {
	key := func(p Parameter) string { return p.In + "\x00" + p.Name }
	override := make(map[string]bool, len(opParams))
	for _, p := range opParams {
		override[key(p)] = true
	}
	out := make([]Parameter, 0, len(pathParams)+len(opParams))
	for _, p := range pathParams {
		if !override[key(p)] {
			out = append(out, p)
		}
	}
	return append(out, opParams...)
}

// maxServerURLBytes bounds a server URL after its variables are expanded and
// it is resolved: 8 KiB. A longer server is not used.
const maxServerURLBytes = 8 << 10

// maxWarningURLBytes is the most a warning about an unusable server takes: 200 bytes.
const maxWarningURLBytes = 200

// parseServers expands server variables and resolves relative URLs against
// $self, then the spec URL. A server longer than maxServerURLBytes is left out
// with a warning (serverWarning) that names where, the scope the list belongs to,
// and never quotes the URL. At document scope an
// unresolvable relative entry is kept (so the preview can show it) with a
// warning, and ResolveBaseURL insists on an override. At operation or path scope
// (overrides true) such an entry, a blank one and one without a url are left out
// with a warning: those servers are what the operation would be sent to, and it
// cannot be sent to them. unusable reports that the list declared at least one
// entry and none was kept, so the caller refuses the operation instead of falling
// back to a parent server.
func parseServers(raw any, doc *Document, opts ParseOptions, overrides bool, where string) serverScope {
	var scope serverScope
	list := asSlice(raw)
	seen := map[string]bool{}
	for _, item := range list {
		srv := asMap(item)
		u := strings.TrimSpace(asString(srv["url"]))
		if u == "" {
			if overrides {
				doc.Warnings = append(doc.Warnings, serverWarning(where, "has no url and is not used"))
			}
			continue
		}
		expanded, ok := expandServerVariables(u, asMap(srv["variables"]))
		if ok {
			expanded = resolveRelativeURL(expanded, doc.Self, opts.SpecURL)
			ok = len(expanded) <= maxServerURLBytes
		}
		if !ok {
			doc.Warnings = append(doc.Warnings, serverWarning(where, fmt.Sprintf("is longer than %d bytes once expanded and is not used", maxServerURLBytes)))
			continue
		}
		if !isAbsoluteHTTPURL(expanded) {
			if overrides {
				doc.Warnings = append(doc.Warnings, serverWarning(where, "is relative and could not be resolved; only an explicit openapi_config.base_url serves its operations"))
				scope.unresolved = true
				continue
			}
			doc.Warnings = append(doc.Warnings, serverWarning(where, "is relative and could not be resolved; set openapi_config.base_url"))
		}
		if !seen[expanded] {
			seen[expanded] = true
			scope.servers = append(scope.servers, expanded)
		}
	}
	scope.unusable = len(list) > 0 && len(scope.servers) == 0 && !scope.unresolved
	return scope
}

// serverScope is what one servers list resolved to: the usable servers, and
// when there are none although entries were declared, whether that is because
// they are relative and unresolved (an explicit base URL can still serve the
// operation) or because none can be used at all.
type serverScope struct {
	servers    []string
	unresolved bool // only unresolved relative entries were declared
	unusable   bool // entries were declared and none can be used, even with an explicit base URL
}

// apply sets operation's servers from the scope and reports whether the scope
// decided them (it declared entries); an undecided scope leaves them to the parent.
func (scope serverScope) apply(operation *Operation, level string) bool {
	switch {
	case len(scope.servers) > 0:
		operation.Servers = scope.servers
	case scope.unresolved:
		operation.ServersUnresolved = true
	case scope.unusable:
		operation.Unsupported = "none of the " + level + "'s servers can be used"
	default:
		return false
	}
	return true
}

// expandServerVariables replaces each {name} token of the template with its
// variable's default (or its first enum value when there is no default), in
// one pass over the template: inserted text is never scanned again, so a
// default that itself holds {other} stays literal. A token that names no
// variable is kept as written. Each variable is resolved once, however often
// it appears. ok is false when the result would pass maxServerURLBytes; the
// literal text before a token and the token's value are each checked against
// the remaining room before they are written, so nothing past the bound is
// ever built, and the work is O(len(template) + maxServerURLBytes).
func expandServerVariables(template string, variables map[string]any) (string, bool) {
	if len(variables) == 0 || !strings.Contains(template, "{") {
		return template, len(template) <= maxServerURLBytes
	}
	var b strings.Builder
	var resolved map[string]string
	write := func(part string) bool {
		if b.Len()+len(part) > maxServerURLBytes {
			return false
		}
		b.WriteString(part)
		return true
	}
	rest := template
	for rest != "" {
		open := strings.IndexByte(rest, '{')
		if open < 0 {
			break
		}
		closing := strings.IndexByte(rest[open:], '}')
		if closing < 0 {
			break
		}
		closing += open
		name := rest[open+1 : closing]
		v, declared := variables[name]
		if !declared {
			if !write(rest[:closing+1]) {
				return "", false
			}
			rest = rest[closing+1:]
			continue
		}
		value, done := resolved[name]
		if !done {
			if resolved == nil {
				// Sized by the tokens the template holds, not by every declared variable.
				resolved = make(map[string]string, min(len(variables), strings.Count(rest, "{")))
			}
			value = serverVariableValue(asMap(v))
			resolved[name] = value
		}
		if !write(rest[:open]) || !write(value) {
			return "", false
		}
		rest = rest[closing+1:]
	}
	if !write(rest) {
		return "", false
	}
	return b.String(), true
}

// serverVariableValue returns a server variable's default, or its first
// non-empty enum value when it declares no default, without copying the enum.
func serverVariableValue(v map[string]any) string {
	if def := asString(v["default"]); def != "" {
		return def
	}
	for _, item := range asSlice(v["enum"]) {
		if value := asString(item); value != "" {
			return value
		}
	}
	return ""
}

// serverWarning is the warning about an unusable server of scope ("the document",
// "path <p>" or "operation <METHOD> <p>"): a fixed text naming the scope and the
// reason, at most maxWarningURLBytes. It quotes no part of the server URL, whose
// userinfo, query or fragment can hold a credential, and which the warning would
// carry into the synthesis, the preview and the logs.
func serverWarning(scope, reason string) string {
	room := maxWarningURLBytes - len("a server of  ") - len(reason)
	if len(scope) > room {
		scope = cutOnRune(scope, max(room-3, 0)) + "..."
	}
	return "a server of " + scope + " " + reason
}

// cutOnRune returns at most limit bytes of s, ending on a rune boundary.
func cutOnRune(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func resolveRelativeURL(u, self, specURL string) string {
	if isAbsoluteHTTPURL(u) {
		return u
	}
	ref, err := url.Parse(u)
	if err != nil {
		return u
	}
	for _, baseStr := range []string{self, specURL} {
		if baseStr == "" {
			continue
		}
		base, err := url.Parse(baseStr)
		if err != nil || !isAbsoluteHTTPURL(baseStr) {
			continue
		}
		return base.ResolveReference(ref).String()
	}
	return u
}

func isAbsoluteHTTPURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// parseSecurityScheme normalizes one scheme. swagger2 maps the 2.0 "basic" type
// onto http/basic so the executor has one shape to inject.
func parseSecurityScheme(name string, m map[string]any, swagger2 bool) SecurityScheme {
	scheme := SecurityScheme{
		Name:        name,
		Type:        strings.TrimSpace(asString(m["type"])),
		Description: strings.TrimSpace(asString(m["description"])),
	}
	switch scheme.Type {
	case "apiKey":
		scheme.In = strings.ToLower(strings.TrimSpace(asString(m["in"])))
		scheme.ParamName = strings.TrimSpace(asString(m["name"]))
		switch scheme.In {
		case InHeader, InQuery, InCookie:
			scheme.Supported = scheme.ParamName != ""
			if !scheme.Supported {
				scheme.Reason = "apiKey scheme has no parameter name"
			}
		default:
			scheme.Reason = fmt.Sprintf("apiKey location %q is not supported", scheme.In)
		}
	case "basic":
		if swagger2 {
			scheme.Type = "http"
			scheme.Scheme = "basic"
			scheme.Supported = true
		} else {
			scheme.Reason = fmt.Sprintf("security scheme type %q is not supported", scheme.Type)
		}
	case "http":
		scheme.Scheme = strings.ToLower(strings.TrimSpace(asString(m["scheme"])))
		switch scheme.Scheme {
		case "bearer", "basic":
			scheme.Supported = true
		default:
			scheme.Reason = fmt.Sprintf("http authentication scheme %q is not supported (bearer and basic only)", scheme.Scheme)
		}
	case "oauth2", "openIdConnect", "mutualTLS":
		scheme.Reason = fmt.Sprintf("%s security schemes are not supported; configure an API key or bearer/basic credential, or static headers", scheme.Type)
	default:
		scheme.Reason = fmt.Sprintf("security scheme type %q is not supported", scheme.Type)
	}
	return scheme
}

func parseSecurityRequirements(raw any) []SecurityRequirement {
	list := asSlice(raw)
	out := make([]SecurityRequirement, 0, len(list))
	for _, item := range list {
		req := SecurityRequirement{}
		for name, scopes := range asMap(item) {
			req[name] = asStringSlice(scopes)
		}
		out = append(out, req)
	}
	return out
}

// ---- generic tree helpers ----

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	case json.Number:
		return t.String()
	default:
		return fmt.Sprint(t)
	}
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asStringSlice(v any) []string {
	list := asSlice(v)
	if list == nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s := asString(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
