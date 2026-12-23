package suggest

import (
	"strings"
)

// Prompt templates and pasted material.
//
// Real traffic repeats templates: an agent framework's fixed system text, a
// "write a prompt for an image generator" scaffold, a role-play setup, each
// sent again and again with a different fill. Such a cluster is one request
// type, but the medoid the suggestion is written from carries one fill, and a
// minimal edit of it keeps that fill. Finding the wording the shown requests
// share lets the prompt say which part is the template, and lets a phrase that
// copies one request's own fill be refused as pasted material.

const (
	// templateMinWords is the shortest shared opening that counts as a
	// template; shorter ones ("summarise this:") are an instruction, not a
	// scaffold.
	templateMinWords = 6
	// templateMaxWords bounds the template quoted to the LLM.
	templateMaxWords = 40
	// templateMinRequests is how many distinct shown requests must share it.
	templateMinRequests = 3
	// pastedRunWords is the longest run of words a phrase may copy from a
	// single request when no other shown request has it: past that, the
	// phrase carries that request's own material rather than its type's.
	pastedRunWords = 8
)

// words splits text the way phrases are compared: lowercased, on whitespace.
func words(s string) []string {
	return strings.Fields(strings.ToLower(s))
}

// sharedTemplate returns the opening words the shown requests have in common,
// or "" when fewer than templateMinRequests distinct ones share at least
// templateMinWords.
func sharedTemplate(reps []Member) string {
	seen := map[string]bool{}
	var texts [][]string
	for _, r := range reps {
		w := words(r.Text)
		key := strings.Join(w, " ")
		if len(w) == 0 || seen[key] {
			continue
		}
		seen[key] = true
		texts = append(texts, w)
	}
	if len(texts) < templateMinRequests {
		return ""
	}
	n := len(texts[0])
	for _, w := range texts[1:] {
		n = min(n, len(w))
		for i := 0; i < n; i++ {
			if w[i] != texts[0][i] {
				n = i
				break
			}
		}
	}
	if n < templateMinWords {
		return ""
	}
	// Every distinct request equal to the shared opening means they differ
	// only past what was shown: a repeated request, not a template with a fill.
	whole := 0
	for _, w := range texts {
		if len(w) == n {
			whole++
		}
	}
	if whole == len(texts) {
		return ""
	}
	return strings.Join(texts[0][:min(n, templateMaxWords)], " ")
}

// pastedFrom reports whether a phrase copies a run of more than
// pastedRunWords words from the own material of exactly one request in a template
// cluster: its words outside the shared template, the part that changes from one
// request to the next. Each request is aligned to the template first (ownMaterial),
// so the template's wording is never a request's own material wherever the request
// puts it. Outside a template there is no telling a request's material from its
// type's wording (a phrase is meant to be a minimal edit of one request), so nothing
// is refused.
func pastedFrom(phrase, template string, reps []Member) bool {
	p := words(phrase)
	if template == "" || len(p) <= pastedRunWords {
		return false
	}
	tw := words(template)
	seen := map[string]bool{}
	var materials [][]string
	for _, r := range reps {
		segments := ownMaterial(words(r.Text), tw)
		if len(segments) == 0 {
			continue
		}
		key := strings.Join(segments, "|")
		if !seen[key] {
			seen[key] = true
			materials = append(materials, segments)
		}
	}
	for i := 0; i+pastedRunWords < len(p); i++ {
		run := " " + strings.Join(p[i:i+pastedRunWords+1], " ") + " "
		holders := 0
		for _, segments := range materials {
			for _, seg := range segments {
				if strings.Contains(seg, run) {
					holders++
					break
				}
			}
		}
		if holders == 1 {
			return true
		}
	}
	return false
}

// ownMaterial is a request's words outside the template, as space-padded segments: the
// words before the template's first occurrence and the words after it, or all of them
// when the request does not hold the template. Segments are kept apart, so no run
// spans the place the template was. O(len(w) * len(template)).
func ownMaterial(w, template []string) []string {
	at := -1
	for i := 0; i+len(template) <= len(w); i++ {
		match := true
		for j := range template {
			if w[i+j] != template[j] {
				match = false
				break
			}
		}
		if match {
			at = i
			break
		}
	}
	parts := [][]string{w}
	if at >= 0 {
		parts = [][]string{w[:at], w[at+len(template):]}
	}
	var segments []string
	for _, part := range parts {
		if len(part) > 0 {
			segments = append(segments, " "+strings.Join(part, " ")+" ")
		}
	}
	return segments
}

// pastedFromShown is pastedFrom for every request shown so far: shown starts with
// the reps representatives of the first prompt, then holds the requests coverage
// retries quoted. A phrase is refused when it copies one request's own material
// among the representatives or among everything shown, so a later request that
// shares a copied run never makes a refused phrase acceptable.
func pastedFromShown(phrase, template string, shown []Member, reps int) bool {
	reps = min(reps, len(shown))
	if pastedFrom(phrase, template, shown[:reps]) {
		return true
	}
	return len(shown) > reps && pastedFrom(phrase, template, shown)
}

// templateNote tells the LLM which part of the requests is fixed.
func templateNote(template string) string {
	return "These requests share a fixed template that starts: \"" + template + "\". Write the phrases from the template's fixed wording and what it asks for; do not copy the parts that change from one request to the next."
}

// withoutPasted moves phrases that copy one request's own material (see
// pastedFromShown) from kept to leaked, so they get the same feedback and fallback
// as any other leak.
func withoutPasted(kept, leaked []string, template string, shown []Member, reps int) ([]string, []string) {
	out := kept[:0:0]
	for _, p := range kept {
		if pastedFromShown(p, template, shown, reps) {
			leaked = append(leaked, p)
			continue
		}
		out = append(out, p)
	}
	return out, leaked
}
