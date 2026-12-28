package utils

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"unsafe"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// StorageLocationNotAllowedError is the 403 for a caller-named location no available key allows. It
// names the location, the bucket and both remedies: listing the bucket in listField (such as
// "batch_s3_config.buckets") or setting optOutField on a key that lists no buckets.
func StorageLocationNotAllowedError(location, bucket, listField, optOutField string) *schemas.BifrostError {
	return storageLocationRefusal(fmt.Sprintf("storage location %q is not allowed for this request: list bucket %q (with a prefix that covers the object) in %s of a key, or set %s on a key that lists no buckets", location, bucket, listField, optOutField))
}

// StorageLocationUncheckableError is the 403 for a body whose storage locations cannot be read.
func StorageLocationUncheckableError(detail string) *schemas.BifrostError {
	return storageLocationRefusal("the storage locations in this request body cannot be checked: " + detail)
}

// storageLocationRefusal is a 403 Bifrost returns itself, before any request is signed.
func storageLocationRefusal(message string) *schemas.BifrostError {
	return &schemas.BifrostError{IsBifrostError: true, StatusCode: new(http.StatusForbidden), Error: &schemas.ErrorField{Message: message}}
}

// StorageLocationFields names the JSON members that carry a storage location in a provider's body,
// and the members the provider passes through without reading a location from them. Names match
// case-insensitively, since a provider's JSON decoder may accept any spelling.
type StorageLocationFields struct {
	// Strings are members whose string value is a location URI, such as "s3Uri" or "fileUri".
	Strings []string
	// Objects are members whose object value holds the location URI under "uri", such as
	// "s3Location".
	Objects []string
	// Opaque are members holding caller data the provider never reads a location from (a tool's
	// schema or arguments), skipped. "parent.name" matches only inside parent; arrays pass names on.
	Opaque []string
}

// maxStorageWalkDepth bounds nesting, enforced by a stackless scan before validation or the walk recurse.
const maxStorageWalkDepth = 128

// CheckJSONStorageLocations calls check for every location URI fields names in body, outside its
// opaque members, and returns the first refusal. A uri may view body, so it is valid only during
// its check call: clone one to keep it. A body whose locations cannot be read (invalid JSON, a
// location member of the wrong shape, nesting past maxStorageWalkDepth) is refused.
//
// A callerWritten body (forwarded as the caller wrote it) must be valid JSON even when it names
// no field. A body Bifrost encoded that spells no field name is skipped unparsed. A \u escape can
// spell a name, and caller bytes reach encoded bodies as json.RawMessage, so it is always walked.
//
// Cost: an O(n) scan per field name; when walked, an O(n) depth scan, validation and walk, with at
// most maxStorageWalkDepth frames. Only names and URIs that carry escapes allocate.
func CheckJSONStorageLocations(body []byte, fields StorageLocationFields, callerWritten bool, check func(uri string) *schemas.BifrostError) *schemas.BifrostError {
	mayName := bodyMayNameStorageLocation(body, fields)
	if !mayName && !callerWritten {
		return nil
	}
	w := storageWalker{body: body, fields: fields}
	if refusal := w.readable(); refusal != nil || !mayName {
		return refusal
	}
	return w.value("", check)
}

// CheckJSONStrings calls check with every string value in body and the member that holds it (an
// array element is held by its array's member, the root by ""), outside the opaque members
// (named as StorageLocationFields.Opaque names them), and returns the first refusal. A value views
// body like a uri of CheckJSONStorageLocations. A body nested past maxStorageWalkDepth, or not
// valid JSON, is refused. Cost: an O(n) depth scan, validation and walk, no allocation for values
// without escapes, at most maxStorageWalkDepth frames.
func CheckJSONStrings(body []byte, opaque []string, check func(member, value string) *schemas.BifrostError) *schemas.BifrostError {
	w := storageWalker{body: body, every: check, fields: StorageLocationFields{Opaque: opaque}}
	if refusal := w.readable(); refusal != nil {
		return refusal
	}
	return w.value("", nil)
}

// readable refuses a body nested past maxStorageWalkDepth, then one that is not valid JSON, and
// leaves the cursor at the start. The depth scan runs first because validation recurses once per
// container; it stops after the first value as the validator does, so it sees every level.
func (w *storageWalker) readable() *schemas.BifrostError {
	if w.space(); w.at < len(w.body) {
		w.skip()
	}
	w.at = 0
	if w.deepest > maxStorageWalkDepth {
		return StorageLocationUncheckableError(fmt.Sprintf("the body nests deeper than %d levels", maxStorageWalkDepth))
	}
	if !gjson.ValidBytes(w.body) {
		return StorageLocationUncheckableError("the body is not valid JSON")
	}
	return nil
}

// bodyMayNameStorageLocation reports whether body could carry a member fields names: one of the
// names appears in it (case-insensitively), or it has a \u escape that could spell one.
func bodyMayNameStorageLocation(body []byte, fields StorageLocationFields) bool {
	if bytes.Contains(body, unicodeEscape) {
		return true
	}
	for _, names := range [2][]string{fields.Strings, fields.Objects} {
		for _, name := range names {
			if containsFold(body, name) {
				return true
			}
		}
	}
	return false
}

// storageWalker reads a valid JSON body once, front to back, checking every location member it meets,
// duplicates included, so a repeated member cannot hide a location whichever copy the provider keeps.
// check is passed down, never stored, so the caller's closure stays on its stack.
type storageWalker struct {
	body    []byte
	at      int
	deepest int // the most containers skip has seen open at once
	fields  StorageLocationFields
	every   func(member, value string) *schemas.BifrostError // set by CheckJSONStrings: every string value is checked
}

// value walks the value at the cursor. holder is the member that holds it (for an array element,
// the array's member).
func (w *storageWalker) value(holder string, check func(string) *schemas.BifrostError) *schemas.BifrostError {
	w.space()
	c := w.body[w.at]
	if c == '"' && w.every != nil {
		return w.every(holder, w.text())
	}
	if c != '{' && c != '[' {
		w.skip()
		return nil
	}
	if c == '{' {
		return w.object(holder, "", check)
	}
	for w.at++; w.next(']'); {
		if refusal := w.value(holder, check); refusal != nil {
			return refusal
		}
	}
	return nil
}

// object walks the members of the object at the cursor, which holder holds. In a location member
// (named location) every "uri" is checked; one with none, or a non-string one, cannot be checked.
func (w *storageWalker) object(holder, location string, check func(string) *schemas.BifrostError) *schemas.BifrostError {
	found := false
	for w.at++; w.next('}'); {
		name := w.text()
		w.space()
		w.at++ // the colon
		w.space()
		var refusal *schemas.BifrostError
		switch {
		case location != "" && !sameFold(name, "uri"), location == "" && w.opaque(holder, name):
			w.skip()
		case location != "" || matchesAnyFold(name, w.fields.Strings):
			if w.body[w.at] != '"' {
				return StorageLocationUncheckableError(fmt.Sprintf("%q is not a string", name))
			}
			found = true
			refusal = check(w.text())
		case matchesAnyFold(name, w.fields.Objects):
			if w.body[w.at] != '{' {
				return StorageLocationUncheckableError(fmt.Sprintf("%q is not an object", name))
			}
			refusal = w.object(holder, name, check)
		default:
			refusal = w.value(name, check)
		}
		if refusal != nil {
			return refusal
		}
	}
	if location != "" && !found {
		return StorageLocationUncheckableError(fmt.Sprintf("%q has no uri", location))
	}
	return nil
}

// next moves past a separating comma and reports whether another element follows before end,
// moving past end when none does.
func (w *storageWalker) next(end byte) bool {
	w.space()
	if w.body[w.at] == ',' {
		w.at++
		w.space()
	}
	if w.body[w.at] == end {
		w.at++
		return false
	}
	return true
}

// opaque reports whether member name, held by holder, is one the provider never reads from. An
// entry is name itself, or "parent.name" with holder as parent; lengths are compared before any
// byte, so a member that matches no entry costs one length check per entry. A member name holding
// a dot matches no entry. O(entries) per member, no allocation.
func (w *storageWalker) opaque(holder, name string) bool {
	if strings.IndexByte(name, '.') >= 0 {
		return false
	}
	for _, entry := range w.fields.Opaque {
		switch n := len(entry) - len(name); {
		case n == 0:
			if sameFold(name, entry) {
				return true
			}
		case n > 0 && n-1 == len(holder) && entry[n-1] == '.':
			if sameFold(name, entry[n:]) && sameFold(holder, entry[:n-1]) {
				return true
			}
		}
	}
	return false
}

// text reads the string at the cursor and returns its value. A string without escapes is viewed
// in the body without a copy (valid only while the walk runs); one with escapes is decoded.
func (w *storageWalker) text() string {
	start := w.at
	escaped := w.skipString()
	if !escaped {
		raw := w.body[start+1 : w.at-1]
		return unsafe.String(unsafe.SliceData(raw), len(raw))
	}
	return gjson.ParseBytes(w.body[start:w.at]).String()
}

// skipString moves the cursor past the string at it and reports whether the string has escapes.
func (w *storageWalker) skipString() bool {
	escaped := false
	for w.at++; w.at < len(w.body); w.at++ {
		switch w.body[w.at] {
		case '\\':
			escaped = true
			w.at++
		case '"':
			w.at++
			return escaped
		}
	}
	return escaped
}

// skip moves the cursor past the value at it without inspecting it. Containers are skipped by
// counting brackets outside strings, so no stack grows however deep they nest.
func (w *storageWalker) skip() {
	switch w.body[w.at] {
	case '"':
		w.skipString()
	case '{', '[':
		level := 0
		for w.at < len(w.body) {
			switch w.body[w.at] {
			case '"':
				w.skipString()
				continue
			case '{', '[':
				level++
				w.deepest = max(w.deepest, level)
			case '}', ']':
				level--
				if level == 0 {
					w.at++
					return
				}
			}
			w.at++
		}
	default:
		for w.at < len(w.body) {
			switch w.body[w.at] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return
			}
			w.at++
		}
	}
}

// space moves the cursor past JSON whitespace.
func (w *storageWalker) space() {
	for w.at < len(w.body) {
		switch w.body[w.at] {
		case ' ', '\t', '\n', '\r':
			w.at++
		default:
			return
		}
	}
}

// matchesAnyFold reports whether name equals one of names, ignoring case.
func matchesAnyFold(name string, names []string) bool {
	for _, candidate := range names {
		if sameFold(name, candidate) {
			return true
		}
	}
	return false
}

// unicodeEscape starts a JSON \uXXXX escape, the only escape that can spell a member name.
var unicodeEscape = []byte(`\u`)

// containsFold reports whether b holds ASCII word, ignoring ASCII case, without allocating. A false
// match costs the caller a parse. A caseless byte in word (a digit) anchors a bytes.IndexByte scan.
func containsFold(b []byte, word string) bool {
	n := len(word)
	if n == 0 {
		return true
	}
	if anchor := caselessByte(word); anchor >= 0 {
		for from := anchor; from < len(b); {
			at := bytes.IndexByte(b[from:], word[anchor])
			if at < 0 {
				return false
			}
			start := from + at - anchor
			if start+n <= len(b) && equalFoldASCII(b[start:start+n], word) {
				return true
			}
			from += at + 1
		}
		return false
	}
	for i := 0; i+n <= len(b); i++ {
		if equalFoldASCII(b[i:i+n], word) {
			return true
		}
	}
	return false
}

// caselessByte returns the index of the first byte of word that is not an ASCII letter, or -1.
func caselessByte(word string) int {
	for i := 0; i < len(word); i++ {
		c := word[i] | 0x20
		if c < 'a' || c > 'z' {
			return i
		}
	}
	return -1
}

// sameFold reports whether name equals word under the ASCII folding the pre-scan uses.
func sameFold(name, word string) bool { return len(name) == len(word) && equalFoldASCII(name, word) }

// equalFoldASCII reports whether b equals word under the same ASCII folding containsFold uses.
func equalFoldASCII[T string | []byte](b T, word string) bool {
	for i := range len(word) {
		if b[i]|0x20 != word[i]|0x20 {
			return false
		}
	}
	return true
}

// MayNameStorageLocation reports whether a request can name a storage location, for a storage
// hook to call after its equal-settings check. A chat or Responses request is scanned in place
// (O(string length), no allocation); any other request may name one, and so may a request in
// large-payload mode, whose typed request is empty because the body is streamed unread.
func MayNameStorageLocation(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) bool {
	if large, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool); large {
		return true
	}
	switch {
	case req.ChatRequest != nil:
		return req.ChatRequest.MayNameStorageLocation()
	case req.ResponsesRequest != nil:
		return req.ResponsesRequest.MayNameStorageLocation()
	}
	return true
}
