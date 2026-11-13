package traceingest

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/framework/logstore"
)

// OTelSpan is one OTLP span after wire decoding: ids as hex, attributes as a flat map.
type OTelSpan struct {
	TraceID       string
	SpanID        string
	ParentSpanID  string
	Name          string
	Kind          string // OTel span kind: client, server, internal, producer, consumer
	StartTime     time.Time
	EndTime       time.Time
	StatusError   bool
	StatusMessage string
	Attributes    map[string]any
	Resource      map[string]any
	Scope         string
	ScopeVersion  string
	Events        []OTelEvent
	Links         []OTelLink
}

// IDsFit reports whether the span's trace, span and parent span IDs fit the columns the trace
// store keeps them in. An exporter's span with an ID over a width cannot be stored, so a decoder
// leaves it out, as it does a span with no ID.
func (s *OTelSpan) IDsFit() bool {
	return utf8.RuneCountInString(s.TraceID) <= maxTraceIDLength &&
		utf8.RuneCountInString(s.SpanID) <= maxSpanIDLength &&
		utf8.RuneCountInString(s.ParentSpanID) <= maxSpanIDLength
}

// OTelLink is a span link: a pointer from a span to a span of another trace.
type OTelLink struct {
	TraceID    string
	SpanID     string
	Attributes map[string]any
}

// OTelEvent is one span event.
type OTelEvent struct {
	Name       string
	Time       time.Time
	Attributes map[string]any
}

// MapOTelSpan maps an OTLP span onto a span part. It reads every LLM convention in use on the wire:
// Langfuse (langfuse.*), OpenInference (Arize and Phoenix), OTel GenAI (gen_ai.*), OpenLLMetry
// (traceloop.*), the Vercel AI SDK (ai.*) and MLflow (mlflow.*). A span that matches none of them
// is still returned, as kind unknown, with all of its attributes kept.
func MapOTelSpan(span *OTelSpan) *SpanPart {
	attrs := attributes(span.Attributes)
	part := &SpanPart{
		TraceID: span.TraceID, SpanID: span.SpanID, Name: span.Name,
		Attributes: make(map[string]any, len(span.Attributes)+4),
	}
	if span.ParentSpanID != "" {
		part.ParentSpanIDs = []string{span.ParentSpanID}
	}
	if !span.StartTime.IsZero() {
		part.StartTime = &span.StartTime
	}
	if !span.EndTime.IsZero() {
		part.EndTime = &span.EndTime
	}
	if span.StatusError {
		part.Status = logstore.TraceSpanStatusError
		part.Error = span.StatusMessage
	}

	mapLangfuse(part, attrs, langfuseEncodesMetadata(span))
	mapOpenInference(part, attrs)
	mapGenAI(part, attrs, span.Events)
	mapTraceloop(part, attrs)
	mapVercelAI(part, attrs)
	mapMLflow(part, attrs)
	mapCommon(part, attrs, span)

	// Every attribute not folded into input or output is kept as received. One that shares a name
	// with an attribute the mapper adds below is kept as otel.attribute.<name>, so neither is lost.
	for key, value := range span.Attributes {
		if !attrs.consumed(key) {
			kept := key
			if generatedAttribute(span, key) {
				kept = "otel.attribute." + key
			}
			part.Attributes[kept] = value
			if attrs.isSpare(key) {
				part.contentAttributes = append(part.contentAttributes, kept)
			}
		}
	}
	if span.Kind != "" {
		part.Attributes["otel.span.kind"] = span.Kind
	}
	if span.Scope != "" {
		part.Attributes["otel.scope.name"] = span.Scope
	}
	if len(span.Resource) > 0 {
		part.Attributes[structuredKey(part.Attributes, "resource")] = span.Resource
	}
	if len(span.Events) > 0 {
		events := make([]any, len(span.Events))
		for i, event := range span.Events {
			events[i] = map[string]any{"name": event.Name, "time": event.Time.UTC().Format(time.RFC3339Nano), "attributes": event.Attributes}
		}
		part.eventsKey = structuredKey(part.Attributes, "events")
		part.Attributes[part.eventsKey] = events
	}
	if len(span.Links) > 0 {
		links := make([]any, len(span.Links))
		for i, link := range span.Links {
			links[i] = map[string]any{"trace_id": link.TraceID, "span_id": link.SpanID, "attributes": link.Attributes}
		}
		part.linksKey = structuredKey(part.Attributes, "links")
		part.Attributes[part.linksKey] = links
		// A link's attributes follow the span's rule: a key the mapping reads as content is content,
		// whether or not the span itself holds that key.
		for _, link := range span.Links {
			for _, key := range linkContentKeys(link.Attributes) {
				if !slices.Contains(part.linkContentKeys, key) {
					part.linkContentKeys = append(part.linkContentKeys, key)
				}
			}
		}
	}
	return part
}

// generatedAttribute reports whether MapOTelSpan sets key from the span's kind or scope. The
// structured parts (resource, events, links) never replace a received attribute: structuredKey
// moves them aside instead.
func generatedAttribute(span *OTelSpan, key string) bool {
	switch key {
	case "otel.span.kind":
		return span.Kind != ""
	case "otel.scope.name":
		return span.Scope != ""
	}
	return false
}

// linkContentKeys returns the keys of a link's attributes that the mapping reads as content. It
// runs the mapping over the attributes as if they were a span's, with every candidate key recorded.
func linkContentKeys(values map[string]any) []string {
	if len(values) == 0 {
		return nil
	}
	linkAttrs := attributes(values)
	linkAttrs.allCandidates = true
	scratch := &SpanPart{Attributes: make(map[string]any)}
	mapLangfuse(scratch, linkAttrs, true)
	mapOpenInference(scratch, linkAttrs)
	mapGenAI(scratch, linkAttrs, nil)
	mapTraceloop(scratch, linkAttrs)
	mapVercelAI(scratch, linkAttrs)
	mapMLflow(scratch, linkAttrs)
	var keys []string
	for key := range values {
		if linkAttrs.isSpare(key) || inContentFamily(key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// structuredKey is the attribute name a structured part of the span (its resource, events or links)
// is stored under: its own name, or that name prefixed with "otel." when the span already has an
// attribute of that name, so neither value replaces the other.
func structuredKey(attributes map[string]any, name string) string {
	for {
		if _, taken := attributes[name]; !taken {
			return name
		}
		name = "otel." + name
	}
}

// attrs reads typed values out of a flat attribute map and records which content keys were folded
// into a field, so they are not stored twice.
type attrs struct {
	values map[string]any
	used   map[string]struct{}
	// usedPrefixes are indexed families (llm.input_messages.*) folded into a field.
	usedPrefixes []string
	// spare and sparePrefixes are content attributes left unused because their field was already
	// filled. They stay in Attributes, and are dropped with the rest of the content when it is hidden.
	spare         []string
	sparePrefixes []string
	// unfolded are keys of a family that had no place in the rebuilt tree; they stay attributes.
	unfolded map[string]struct{}
	// allCandidates records every key the mapping reads as content, held or not. It is set only
	// when classifying the attributes of a span link, which are not mapped into any field.
	allCandidates bool
}

// fill sets dst from the first of keys that holds a value, when dst is still empty. Only a key
// that fills dst is consumed: a fallback that is not needed stays in Attributes as received. Every
// other key the span holds is recorded as content, so one left unused is hidden and masked with the
// rest. A key the span does not hold is not recorded, so a span without these keys allocates nothing.
func (a *attrs) fill(dst *any, keys ...string) {
	if *dst == nil {
		*dst = a.content(keys...)
	}
	if a.allCandidates {
		a.spare = append(a.spare, keys...)
		return
	}
	for _, key := range keys {
		if _, ok := a.values[key]; ok && !a.consumed(key) {
			a.spare = append(a.spare, key)
		}
	}
}

// fillFamily is fill for an indexed family of keys.
func (a *attrs) fillFamily(dst *any, prefix string) {
	if *dst == nil {
		*dst = a.family(prefix)
	}
	if a.allCandidates {
		a.sparePrefixes = append(a.sparePrefixes, prefix)
		return
	}
	for key := range a.values {
		if inFamily(key, prefix) && !a.consumed(key) {
			a.sparePrefixes = append(a.sparePrefixes, prefix)
			return
		}
	}
}

// contentFamilies are the indexed attribute families the mappers read as content.
var contentFamilies = []string{"llm.input_messages.", "llm.output_messages.", "gen_ai.prompt.", "gen_ai.completion."}

// inContentFamily reports whether key sits in an indexed content family. A link's attributes are
// classified by it, since the span's own attributes may hold none of the family.
func inContentFamily(key string) bool {
	for _, prefix := range contentFamilies {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// isSpare reports whether key is a content attribute kept unused.
func (a *attrs) isSpare(key string) bool {
	if slices.Contains(a.spare, key) {
		return true
	}
	for _, prefix := range a.sparePrefixes {
		if inFamily(key, prefix) {
			return true
		}
	}
	return false
}

func attributes(values map[string]any) *attrs {
	return &attrs{values: values, used: make(map[string]struct{}), usedPrefixes: make([]string, 0, 4)}
}

func (a *attrs) consumed(key string) bool {
	if _, ok := a.unfolded[key]; ok {
		return false
	}
	if _, ok := a.used[key]; ok {
		return true
	}
	for _, prefix := range a.usedPrefixes {
		if inFamily(key, prefix) {
			return true
		}
	}
	return false
}

// inFamily reports whether key is prefix followed by a dot and more: a member of the flattened
// family the prefix names. It compares in place, so no "prefix." string is built per call.
func inFamily(key, prefix string) bool {
	return len(key) > len(prefix) && key[len(prefix)] == '.' && strings.HasPrefix(key, prefix)
}

// decodeAny is decodeValue for a value already held as any: a string that is a JSON object or array
// is decoded, and anything else is returned as it is, without boxing the string a second time.
func decodeAny(value any) any {
	text, isString := value.(string)
	if !isString || !looksLikeJSON(text) {
		return value
	}
	return decodeValue(text)
}

func (a *attrs) has(key string) bool {
	_, ok := a.values[key]
	return ok
}

// hasFamily reports whether any key sits under the dotted prefix, whatever it holds: an indexed
// message family is content even when it carries neither a role nor text, such as tool-call arguments.
func (a *attrs) hasFamily(prefix string) bool {
	for key := range a.values {
		if inFamily(key, prefix) {
			return true
		}
	}
	return false
}

// str returns the first of keys that holds a non-empty string.
func (a *attrs) str(keys ...string) string {
	for _, key := range keys {
		switch v := a.values[key].(type) {
		case string:
			if v != "" {
				return v
			}
		case nil:
		default:
			if s := strings.TrimSpace(encodeValue(v)); s != "" {
				return s
			}
		}
	}
	return ""
}

// langfuseEncodesMetadata reports whether the exporting SDK JSON-encodes string metadata values,
// which Langfuse SDKs do from v5. A span from the langfuse-sdk scope with an older major version
// does not. Any other scope or an unparsable version is read as v5.
func langfuseEncodesMetadata(span *OTelSpan) bool {
	if span.Scope != "langfuse-sdk" {
		return true
	}
	major, _, _ := strings.Cut(strings.TrimPrefix(span.ScopeVersion, "v"), ".")
	n, err := strconv.Atoi(major)
	return err != nil || n >= 5
}

// num returns the first of keys that holds a number.
func (a *attrs) num(keys ...string) (float64, bool) {
	for _, key := range keys {
		switch v := a.values[key].(type) {
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				return v, true
			}
		case int64:
			return float64(v), true
		case int:
			return float64(v), true
		case string:
			// NaN and the infinities parse but are not numbers a span can store.
			if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		}
	}
	return 0, false
}

func (a *attrs) integer(keys ...string) int {
	n, _ := a.num(keys...)
	return int(n)
}

// content takes the first of keys that holds a value and marks it folded. A string holding a JSON
// object or array is decoded, since every convention ships structured content as a JSON string.
func (a *attrs) content(keys ...string) any {
	for _, key := range keys {
		value, ok := a.values[key]
		if !ok || value == nil || value == "" {
			continue
		}
		a.used[key] = struct{}{}
		return decodeAny(value)
	}
	return nil
}

// object decodes a JSON-object attribute, nil when the key is absent or not an object.
func (a *attrs) object(key string) map[string]any {
	switch v := a.values[key].(type) {
	case map[string]any:
		return v
	case string:
		var decoded map[string]any
		if sonic.UnmarshalString(v, &decoded) == nil {
			return decoded
		}
	}
	return nil
}

// family rebuilds the nested value an SDK flattened into dotted keys under prefix:
// "p.0.message.role" and "p.0.message.content" become [{"message":{"role":..,"content":..}}].
// It marks the folded keys consumed. nil when no key has the prefix.
func (a *attrs) family(prefix string) any {
	root, found := a.familyTree(prefix, decodeAny)
	if !found {
		return nil
	}
	return listify(root)
}

// familyObject is family for a family that is an object at its root, such as metadata: keys under
// it that are numbers stay object keys at the root and become a list only below it.
func (a *attrs) familyObject(prefix string) map[string]any {
	return a.familyObjectOf(prefix, decodeAny)
}

// metadataObject is familyObject for Langfuse metadata. Langfuse v5 SDKs JSON-encode each metadata
// value, strings included ("\"growth\"" becomes "growth"), so a quoted string attribute is decoded.
// Only the attribute's own text is: a string inside an object it held is the user's value and keeps
// its quotes. A number or boolean attribute from a v5 SDK is decoded too, since the SDK encodes the
// string "123" as "\"123\"" and a bare 123 is the number. With encoded false (an SDK older than v5
// sends strings as they are) nothing is decoded and a bare "123" stays the string it was sent as.
func (a *attrs) metadataObject(prefix string, encoded bool) map[string]any {
	return a.familyObjectOf(prefix, func(value any) any {
		if text, isString := value.(string); encoded && isString && len(text) >= 1 && text[0] != '{' && text[0] != '[' {
			// A JSON scalar: a quoted string, a number or a boolean. Anything else is not v5's
			// encoding of a value and stays as received.
			var decoded any
			if err := sonic.UnmarshalString(text, &decoded); err == nil && decoded != nil {
				return decoded
			}
		}
		return decodeAny(value)
	})
}

func (a *attrs) familyObjectOf(prefix string, leaf func(any) any) map[string]any {
	root, found := a.familyTree(prefix, leaf)
	if !found {
		return nil
	}
	for key, child := range root {
		root[key] = listify(child)
	}
	return root
}

// familyTree builds the tree of the keys under prefix, reading each attribute value with leaf. A key
// that is both a leaf and the parent of others keeps its children, whatever the map order; the leaf,
// which has no place in the tree, is left in the attributes as received and classified as content.
// Values are copied, so the tree never shares a map with the decoded span. Most spans hold no key of
// a given family, so nothing is allocated until one is found.
func (a *attrs) familyTree(prefix string, leaf func(any) any) (map[string]any, bool) {
	var root map[string]any
	// decodedLeaves holds the keys whose decoded value is a map placed as a leaf. Such a map looks
	// like a branch, so a child of it must replace it, as it replaces any other leaf. Nil until one
	// is placed.
	var decodedLeaves map[string]struct{}
	for key, value := range a.values {
		if !inFamily(key, prefix) {
			continue
		}
		if root == nil {
			root = make(map[string]any)
		}
		node := root
		placed := true
		// Walk the dotted path segment by segment. Cut does not allocate, where Split built a
		// slice for every key.
		for rest := key[len(prefix)+1:]; ; {
			segment, tail, more := strings.Cut(rest, ".")
			if !more {
				if _, taken := node[segment]; taken {
					placed = false
					break
				}
				placedValue := copyValue(leaf(value))
				if _, decoded := placedValue.(map[string]any); decoded {
					if decodedLeaves == nil {
						decodedLeaves = make(map[string]struct{})
					}
					decodedLeaves[key] = struct{}{}
				}
				node[segment] = placedValue
				break
			}
			next, isMap := node[segment].(map[string]any)
			parentKey := key[:len(key)-len(rest)+len(segment)]
			if _, decoded := decodedLeaves[parentKey]; decoded {
				isMap = false
				delete(decodedLeaves, parentKey)
			}
			if !isMap {
				if _, taken := node[segment]; taken {
					// A leaf placed earlier is the parent of this key: the children win and the
					// leaf goes back to the attributes.
					a.unfold(parentKey)
				}
				next = make(map[string]any)
				node[segment] = next
			}
			node, rest = next, tail
		}
		if !placed {
			a.unfold(key)
		}
	}
	if root == nil {
		return nil, false
	}
	a.usedPrefixes = append(a.usedPrefixes, prefix)
	return root, true
}

// unfold keeps key out of the rebuilt tree: it stays an attribute and is classified as content.
func (a *attrs) unfold(key string) {
	if a.unfolded == nil {
		a.unfolded = make(map[string]struct{})
	}
	a.unfolded[key] = struct{}{}
	a.spare = append(a.spare, key)
}

// copyValue deep-copies the maps and lists of a decoded value.
func copyValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		copied := make(map[string]any, len(v))
		for key, child := range v {
			copied[key] = copyValue(child)
		}
		return copied
	case []any:
		copied := make([]any, len(v))
		for i, child := range v {
			copied[i] = copyValue(child)
		}
		return copied
	}
	return value
}

// listify turns every map whose keys are 0..n-1 into a list, depth first.
func listify(value any) any {
	node, ok := value.(map[string]any)
	if !ok {
		return value
	}
	for key, child := range node {
		node[key] = listify(child)
	}
	// A map is a list only when every key is an index. Most are not ("role", "content"), so the keys
	// are checked before anything is allocated: Atoi on a name allocates an error each time.
	if len(node) == 0 {
		return node
	}
	for key := range node {
		if !isIndex(key) {
			return node
		}
	}
	list := make([]any, len(node))
	for key, child := range node {
		index, err := strconv.Atoi(key)
		if err != nil || index >= len(node) {
			return node
		}
		list[index] = child
	}
	return list
}

// isIndex reports whether key is a non-negative decimal number with no sign.
func isIndex(key string) bool {
	if key == "" || len(key) > 9 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < '0' || key[i] > '9' {
			return false
		}
	}
	return true
}

func setIfEmpty(dst *string, value string) {
	if *dst == "" {
		*dst = value
	}
}

func setIntIfZero(dst *int, value int) {
	if *dst == 0 {
		*dst = value
	}
}

// kindNames maps each convention's span type names onto Bifrost's kinds.
var kindNames = map[string]string{
	// Langfuse observation types
	"generation": logstore.TraceSpanKindLLM, "span": logstore.TraceSpanKindTask, "event": logstore.TraceSpanKindEvent,
	"evaluator": logstore.TraceSpanKindEval,
	// OpenInference span kinds
	"llm": logstore.TraceSpanKindLLM, "tool": logstore.TraceSpanKindTool, "chain": logstore.TraceSpanKindChain,
	"agent": logstore.TraceSpanKindAgent, "retriever": logstore.TraceSpanKindRetriever, "embedding": logstore.TraceSpanKindEmbedding,
	"reranker": logstore.TraceSpanKindReranker, "guardrail": logstore.TraceSpanKindGuardrail, "prompt": logstore.TraceSpanKindTask,
	// OTel GenAI operation names
	"chat": logstore.TraceSpanKindLLM, "text_completion": logstore.TraceSpanKindLLM, "generate_content": logstore.TraceSpanKindLLM,
	"embeddings": logstore.TraceSpanKindEmbedding, "execute_tool": logstore.TraceSpanKindTool,
	"invoke_agent": logstore.TraceSpanKindAgent, "create_agent": logstore.TraceSpanKindAgent,
	"retrieval": logstore.TraceSpanKindRetriever,
	// OpenLLMetry span kinds
	"workflow": logstore.TraceSpanKindChain, "task": logstore.TraceSpanKindTask,
	// MLflow span types
	"chat_model": logstore.TraceSpanKindLLM, "parser": logstore.TraceSpanKindFunction, "memory": logstore.TraceSpanKindFunction,
	// Braintrust span types
	"function": logstore.TraceSpanKindFunction, "score": logstore.TraceSpanKindScore, "eval": logstore.TraceSpanKindEval,
	"automation": logstore.TraceSpanKindTask, "facet": logstore.TraceSpanKindTask, "preprocessor": logstore.TraceSpanKindFunction,
	"classifier": logstore.TraceSpanKindFunction, "review": logstore.TraceSpanKindScore,
	// A routing step (Braintrust and OpenInference "decision"), a question put to a person, and a plain log row.
	"decision": logstore.TraceSpanKindFunction, "question": logstore.TraceSpanKindTask, "log": logstore.TraceSpanKindEvent,
}

// KindFor maps a vendor's span type name onto a Bifrost kind, empty when the name is not known.
func KindFor(name string) string {
	return kindNames[strings.ToLower(strings.TrimSpace(name))]
}

func mapLangfuse(part *SpanPart, a *attrs, encoded bool) {
	setIfEmpty(&part.Kind, KindFor(a.str("langfuse.observation.type")))
	a.fill(&part.Input, "langfuse.observation.input", "langfuse.trace.input")
	a.fill(&part.Output, "langfuse.observation.output", "langfuse.trace.output")
	setIfEmpty(&part.Model, a.str("langfuse.observation.model.name"))
	setIfEmpty(&part.SessionID, a.str("langfuse.session.id"))
	setIfEmpty(&part.UserID, a.str("langfuse.user.id"))
	setIfEmpty(&part.Environment, a.str("langfuse.environment"))
	if usage := a.object("langfuse.observation.usage_details"); usage != nil {
		u := attributes(usage)
		setIntIfZero(&part.PromptTokens, u.integer("input", "prompt_tokens", "input_tokens"))
		setIntIfZero(&part.CompletionTokens, u.integer("output", "completion_tokens", "output_tokens"))
		setIntIfZero(&part.TotalTokens, u.integer("total", "total_tokens"))
		setIntIfZero(&part.CachedReadTokens, u.integer("cache_read_input_tokens", "input_cached_tokens", "input_cache_read"))
		setIntIfZero(&part.CachedWriteTokens, u.integer("cache_creation_input_tokens", "input_cache_creation"))
		setIntIfZero(&part.ReasoningTokens, u.integer("output_reasoning_tokens", "output_reasoning"))
	}
	if cost := a.object("langfuse.observation.cost_details"); cost != nil && part.Cost == nil {
		if total, ok := attributes(cost).num("total"); ok {
			part.Cost = &total
		}
	}
	if level := a.str("langfuse.observation.level"); strings.EqualFold(level, "ERROR") {
		part.Status = logstore.TraceSpanStatusError
		setIfEmpty(&part.Error, a.str("langfuse.observation.status_message"))
	}
	if metadata := a.metadataObject("langfuse.observation.metadata", encoded); metadata != nil {
		part.Metadata = mergeMap(part.Metadata, metadata)
	}
	if metadata := a.metadataObject("langfuse.trace.metadata", encoded); metadata != nil {
		part.Metadata = mergeMap(metadata, part.Metadata)
	}
	part.Tags = appendTags(part.Tags, a.values["langfuse.trace.tags"])
	if first := a.str("langfuse.observation.completion_start_time"); first != "" && part.StartTime != nil {
		if at, err := time.Parse(time.RFC3339Nano, strings.Trim(first, `"`)); err == nil {
			part.TimeToFirstToken = new(float64(at.Sub(*part.StartTime)) / float64(time.Millisecond))
		}
	}
}

// openInferenceContentKeys and openInferenceContentFamilies are the OpenInference attributes that
// carry retrieved text, reranker input and output, and embedding input text. They are not folded
// into Input or Output, so they stay attributes and count as content: hidden and masked with it.
var (
	openInferenceContentKeys     = []string{"reranker.query", "retrieval.documents", "reranker.input_documents", "reranker.output_documents", "embedding.embeddings", "input.documents", "output.documents"}
	openInferenceContentFamilies = []string{"retrieval.documents", "reranker.input_documents", "reranker.output_documents", "embedding.embeddings", "input.documents", "output.documents"}
)

func mapOpenInference(part *SpanPart, a *attrs) {
	setIfEmpty(&part.Kind, KindFor(a.str("openinference.span.kind")))
	for _, key := range openInferenceContentKeys {
		if _, present := a.values[key]; present {
			a.spare = append(a.spare, key)
		}
	}
	for _, family := range openInferenceContentFamilies {
		if a.hasFamily(family) {
			a.sparePrefixes = append(a.sparePrefixes, family)
		}
	}
	if a.hasFamily("llm.input_messages") {
		a.fillFamily(&part.Input, "llm.input_messages")
	}
	if a.hasFamily("llm.output_messages") {
		a.fillFamily(&part.Output, "llm.output_messages")
	}
	a.fill(&part.Input, "input.value")
	a.fill(&part.Output, "output.value")
	setIfEmpty(&part.Model, a.str("llm.model_name", "embedding.model_name", "reranker.model_name"))
	setIfEmpty(&part.Provider, a.str("llm.provider", "llm.system"))
	setIntIfZero(&part.PromptTokens, a.integer("llm.token_count.prompt"))
	setIntIfZero(&part.CompletionTokens, a.integer("llm.token_count.completion"))
	setIntIfZero(&part.TotalTokens, a.integer("llm.token_count.total"))
	setIntIfZero(&part.CachedReadTokens, a.integer("llm.token_count.prompt_details.cache_read"))
	setIntIfZero(&part.CachedWriteTokens, a.integer("llm.token_count.prompt_details.cache_write"))
	setIntIfZero(&part.ReasoningTokens, a.integer("llm.token_count.completion_details.reasoning"))
	if cost, ok := a.num("llm.cost.total"); ok && part.Cost == nil {
		part.Cost = &cost
	}
	if metadata := a.object("metadata"); metadata != nil {
		a.used["metadata"] = struct{}{}
		part.Metadata = mergeMap(metadata, part.Metadata)
	}
	part.Tags = appendTags(part.Tags, a.values["tag.tags"])
	// The provider's own response id sits inside the raw output of a model call.
	if output, ok := part.Output.(map[string]any); ok && part.ProviderResponseID == "" && part.Kind == logstore.TraceSpanKindLLM {
		if id, isString := output["id"].(string); isString {
			part.ProviderResponseID = id
		}
	}
}

func mapGenAI(part *SpanPart, a *attrs, events []OTelEvent) {
	setIfEmpty(&part.Kind, KindFor(a.str("gen_ai.operation.name")))
	if part.Kind == "" && (a.has("gen_ai.request.model") || a.has("gen_ai.system") || a.has("gen_ai.provider.name")) {
		part.Kind = logstore.TraceSpanKindLLM
	}
	setIfEmpty(&part.Model, a.str("gen_ai.response.model", "gen_ai.request.model"))
	setIfEmpty(&part.Provider, a.str("gen_ai.provider.name", "gen_ai.system"))
	setIfEmpty(&part.ProviderResponseID, a.str("gen_ai.response.id"))
	setIfEmpty(&part.SessionID, a.str("gen_ai.conversation.id"))
	setIntIfZero(&part.PromptTokens, a.integer("gen_ai.usage.input_tokens", "gen_ai.usage.prompt_tokens"))
	setIntIfZero(&part.CompletionTokens, a.integer("gen_ai.usage.output_tokens", "gen_ai.usage.completion_tokens"))
	setIntIfZero(&part.TotalTokens, a.integer("gen_ai.usage.total_tokens", "llm.usage.total_tokens"))
	setIntIfZero(&part.CachedReadTokens, a.integer("gen_ai.usage.cache_read_input_tokens", "gen_ai.usage.cache_read.input_tokens"))
	setIntIfZero(&part.CachedWriteTokens, a.integer("gen_ai.usage.cache_creation_input_tokens", "gen_ai.usage.cache_creation.input_tokens"))
	setIntIfZero(&part.ReasoningTokens, a.integer("gen_ai.usage.reasoning_tokens", "gen_ai.usage.reasoning.output_tokens"))
	if cost, ok := a.num("gen_ai.usage.cost"); ok && part.Cost == nil {
		part.Cost = &cost
	}
	// The system instructions travel beside the chat history. They stay an attribute, and count as
	// content so they are hidden and masked with it. Only a span that sends them records the key,
	// so the rest pay nothing.
	if _, present := a.values["gen_ai.system_instructions"]; present {
		a.spare = append(a.spare, "gen_ai.system_instructions")
	}
	a.fill(&part.Input, "gen_ai.input.messages", "gen_ai.tool.call.arguments")
	a.fill(&part.Output, "gen_ai.output.messages", "gen_ai.tool.call.result")
	if a.hasFamily("gen_ai.prompt") {
		a.fillFamily(&part.Input, "gen_ai.prompt")
	}
	if a.hasFamily("gen_ai.completion") {
		a.fillFamily(&part.Output, "gen_ai.completion")
	}
	// Older GenAI instrumentation sends messages as span events.
	var prompts, choices []any
	for _, event := range events {
		switch {
		case event.Name == "gen_ai.choice":
			choices = append(choices, event.Attributes)
		case strings.HasPrefix(event.Name, "gen_ai.") && strings.HasSuffix(event.Name, ".message"):
			message := map[string]any{"role": strings.TrimSuffix(strings.TrimPrefix(event.Name, "gen_ai."), ".message")}
			for key, value := range event.Attributes {
				message[key] = value
			}
			prompts = append(prompts, message)
		}
	}
	if part.Input == nil && len(prompts) > 0 {
		part.Input = prompts
	}
	if part.Output == nil && len(choices) > 0 {
		part.Output = choices
	}
	if part.Kind == logstore.TraceSpanKindTool {
		nameAfterTool(part, "execute_tool", a.str("gen_ai.tool.name"))
	}
}

// nameAfterTool gives a tool span its tool's name when the span is named only after its operation,
// so every tool in the tree does not read the same word. A name the instrumentation chose is kept.
func nameAfterTool(part *SpanPart, operation, tool string) {
	if tool != "" && (part.Name == "" || part.Name == operation) {
		part.Name = tool
	}
}

func mapTraceloop(part *SpanPart, a *attrs) {
	setIfEmpty(&part.Kind, KindFor(a.str("traceloop.span.kind")))
	a.fill(&part.Input, "traceloop.entity.input")
	a.fill(&part.Output, "traceloop.entity.output")
	setIfEmpty(&part.SessionID, a.str("traceloop.association.properties.session_id"))
	setIfEmpty(&part.UserID, a.str("traceloop.association.properties.user_id"))
}

// vercelInputKeys and vercelOutputKeys are the Vercel AI SDK attributes that hold content.
var (
	vercelInputKeys  = []string{"ai.prompt.messages", "ai.prompt", "ai.toolCall.args", "ai.value", "ai.values"}
	vercelOutputKeys = []string{"ai.response.text", "ai.response.object", "ai.response.toolCalls", "ai.toolCall.result", "ai.embedding", "ai.embeddings"}
)

func mapVercelAI(part *SpanPart, a *attrs) {
	operation := a.str("ai.operationId")
	// Read before the operation check so a span without an operation ID stores its metadata the
	// same way, and project masking reaches it.
	if metadata := a.familyObject("ai.telemetry.metadata"); metadata != nil {
		part.Metadata = mergeMap(metadata, part.Metadata)
	}
	if operation == "" {
		// Without an operation the span is not mapped as a Vercel span, but its content keys are
		// still content: they stay attributes and are hidden and masked with the rest. Only the keys
		// the span carries are recorded, so a span with none of them allocates nothing here.
		for _, keys := range [2][]string{vercelInputKeys, vercelOutputKeys} {
			for _, key := range keys {
				if _, ok := a.values[key]; ok {
					a.spare = append(a.spare, key)
				}
			}
		}
		return
	}
	switch {
	case strings.HasSuffix(operation, ".doGenerate"), strings.HasSuffix(operation, ".doStream"):
		setIfEmpty(&part.Kind, logstore.TraceSpanKindLLM)
	case operation == "ai.toolCall":
		setIfEmpty(&part.Kind, logstore.TraceSpanKindTool)
		nameAfterTool(part, "ai.toolCall", a.str("ai.toolCall.name"))
	case strings.HasSuffix(operation, ".doEmbed"):
		setIfEmpty(&part.Kind, logstore.TraceSpanKindEmbedding)
		// Only the provider call counts its input; the outer ai.embed span repeats it.
		setIntIfZero(&part.PromptTokens, a.integer("ai.usage.tokens"))
	default:
		// The outer ai.generateText span repeats its inner call's usage, so it is not a model call.
		setIfEmpty(&part.Kind, logstore.TraceSpanKindFunction)
	}
	a.fill(&part.Input, vercelInputKeys...)
	a.fill(&part.Output, vercelOutputKeys...)
	setIfEmpty(&part.Model, a.str("ai.response.model", "ai.model.id"))
	setIfEmpty(&part.Provider, a.str("ai.model.provider"))
	setIfEmpty(&part.ProviderResponseID, a.str("ai.response.id"))
	setIntIfZero(&part.PromptTokens, a.integer("ai.usage.inputTokens", "ai.usage.promptTokens"))
	setIntIfZero(&part.CompletionTokens, a.integer("ai.usage.outputTokens", "ai.usage.completionTokens"))
	setIntIfZero(&part.CachedReadTokens, a.integer("ai.usage.cachedInputTokens"))
	setIntIfZero(&part.ReasoningTokens, a.integer("ai.usage.reasoningTokens"))
	if ms, ok := a.num("ai.response.msToFirstChunk"); ok && part.TimeToFirstToken == nil {
		part.TimeToFirstToken = &ms
	}
}

func mapMLflow(part *SpanPart, a *attrs) {
	setIfEmpty(&part.Kind, KindFor(strings.Trim(a.str("mlflow.spanType"), `"`)))
	a.fill(&part.Input, "mlflow.spanInputs")
	a.fill(&part.Output, "mlflow.spanOutputs")
	if usage := a.object("mlflow.chat.tokenUsage"); usage != nil {
		u := attributes(usage)
		setIntIfZero(&part.PromptTokens, u.integer("input_tokens"))
		setIntIfZero(&part.CompletionTokens, u.integer("output_tokens"))
		setIntIfZero(&part.TotalTokens, u.integer("total_tokens"))
	}
	setIfEmpty(&part.SessionID, strings.Trim(a.str("mlflow.trace.session"), `"`))
	setIfEmpty(&part.UserID, strings.Trim(a.str("mlflow.trace.user"), `"`))
}

// mapCommon reads the attributes every convention shares and classifies what is left.
func mapCommon(part *SpanPart, a *attrs, span *OTelSpan) {
	setIfEmpty(&part.SessionID, a.str("session.id"))
	setIfEmpty(&part.UserID, a.str("user.id", "enduser.id"))
	setIfEmpty(&part.Environment, a.str("deployment.environment.name", "deployment.environment"))
	if part.Environment == "" {
		part.Environment = attributes(span.Resource).str("deployment.environment.name", "deployment.environment")
	}
	if part.Error == "" {
		for _, event := range span.Events {
			if event.Name == "exception" {
				part.Error = attributes(event.Attributes).str("exception.message", "exception.type")
				part.Status = logstore.TraceSpanStatusError
				break
			}
		}
	}
	if part.Kind == "" {
		switch {
		case a.has("tool.name"):
			part.Kind = logstore.TraceSpanKindTool
		case a.has("http.request.method") || a.has("http.method") || a.has("url.full"):
			part.Kind = logstore.TraceSpanKindHTTP
		}
	}
}

// appendTags adds the tags held by an attribute: a list, a JSON list, or one string.
func appendTags(tags []string, value any) []string {
	var found []any
	switch v := value.(type) {
	case []any:
		found = v
	case []string:
		for _, tag := range v {
			found = append(found, tag)
		}
	case string:
		if decoded, ok := decodeValue(v).([]any); ok {
			found = decoded
		} else if v != "" {
			found = []any{v}
		}
	}
	seen := tagSet(tags, len(found))
	for _, tag := range found {
		if text, ok := tag.(string); ok && text != "" {
			seen.add(&tags, text)
		}
	}
	return tags
}

// tagSetThreshold is the tag count above which duplicates are found with a set: a contains scan
// per tag is quadratic, and one request can carry tens of thousands of tags.
const tagSetThreshold = 32

// tagSeen finds duplicate tags. Below tagSetThreshold it scans the slice; above it, a set.
type tagSeen map[string]struct{}

// tagSet returns the duplicate finder for tags that are about to take incoming more tags.
func tagSet(tags []string, incoming int) tagSeen {
	if len(tags)+incoming <= tagSetThreshold {
		return nil
	}
	seen := make(tagSeen, len(tags)+incoming)
	for _, tag := range tags {
		seen[tag] = struct{}{}
	}
	return seen
}

// add appends text to tags unless it is already there, and reports whether it was added.
func (s tagSeen) add(tags *[]string, text string) bool {
	if s == nil {
		if slices.Contains(*tags, text) {
			return false
		}
	} else {
		if _, dup := s[text]; dup {
			return false
		}
		s[text] = struct{}{}
	}
	*tags = append(*tags, text)
	return true
}
