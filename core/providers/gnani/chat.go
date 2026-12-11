package gnani

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// Evon numbers search results and cites them inline as [1], [2], etc.
// Streaming sources arrive before the answer, so only a complete message has citation offsets.
func decodeChatResponse(body []byte, response *schemas.BifrostChatResponse, request []byte, rawRequest, rawResponse bool) (any, any, *schemas.BifrostError) {
	req, resp, err := providerUtils.HandleProviderResponse(body, response, request, rawRequest, rawResponse)
	if err != nil || !bytes.Contains(body, []byte(`"web_search"`)) {
		return req, resp, err
	}
	for i, wire := range gjson.GetBytes(body, "choices").Array() {
		if i >= len(response.Choices) {
			break
		}
		choice := &response.Choices[i]
		var msg *schemas.ChatMessage
		sources := wire.Get("delta.web_search.sources")
		if choice.ChatNonStreamResponseChoice != nil && choice.Message != nil {
			msg = choice.Message
			sources = wire.Get("message.web_search.sources")
		}
		var answer string
		if msg != nil && msg.Content != nil && msg.Content.ContentStr != nil {
			answer = *msg.Content.ContentStr
		}
		code := backtickCodeSpans(answer)
		for _, source := range sources.Array() {
			url, title := source.Get("url").String(), source.Get("title").String()
			if url == "" {
				continue
			}
			result := schemas.SearchResult{URL: url, Title: title}
			if snippet := source.Get("snippet"); snippet.Exists() {
				result.Snippet = new(snippet.String())
			}
			response.Citations = append(response.Citations, url)
			response.SearchResults = append(response.SearchResults, result)
			if answer == "" || !source.Get("id").Exists() {
				continue
			}
			marker := "[" + strconv.FormatInt(source.Get("id").Int(), 10) + "]"
			content, spans := answer, code
			offset := 0
			for {
				before, after, found := strings.Cut(content, marker)
				if !found {
					break
				}
				start := offset + utf8.RuneCountInString(before)
				byteIndex := len(answer) - len(after) - len(marker)
				for len(spans) > 0 && spans[0].end <= byteIndex {
					spans = spans[1:]
				}
				if len(spans) == 0 || byteIndex < spans[0].start {
					if msg.ChatAssistantMessage == nil {
						msg.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
					}
					msg.Annotations = append(msg.Annotations, schemas.ChatAssistantMessageAnnotation{
						Type:        "url_citation",
						URLCitation: schemas.ChatAssistantMessageAnnotationCitation{URL: new(url), Title: title, StartIndex: start, EndIndex: start + len(marker)},
					})
				}
				offset, content = start+len(marker), after
			}
		}
	}
	return req, resp, nil
}

type codeSpan struct{ start, end int }

var listMarker = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)])([ \t]+|$)`)

// Markdown tab stops are four columns apart. Keep byte offsets for slicing the original answer.
func indentColumn(whitespace string, column int) int {
	for _, ch := range whitespace {
		if ch == '\t' {
			column += 4 - column%4
		} else {
			column++
		}
	}
	return column
}

// Backtick fences end on a matching or longer fence, or at the end of the answer.
// Inline spans can cross lines within a paragraph and require equal-length delimiters.
func backtickCodeSpans(text string) []codeSpan {
	if !strings.Contains(text, "`") {
		return nil
	}
	var spans, ticks []codeSpan
	var pos, fenceStart, fenceSize, fenceIndent int
	var listColumns []int
	for line := range strings.SplitAfterSeq(text, "\n") {
		end := pos + len(line)
		trimmed := strings.TrimLeft(line, " \t")
		indent := indentColumn(line[:len(line)-len(trimmed)], 0)
		blank := strings.TrimSpace(trimmed) == ""
		if fenceSize > 0 && !blank && indent < fenceIndent {
			spans = append(spans, codeSpan{fenceStart, pos})
			fenceSize = 0
		}
		if fenceSize == 0 && !blank {
			for len(listColumns) > 0 && indent < listColumns[len(listColumns)-1] {
				listColumns = listColumns[:len(listColumns)-1]
			}
			baseColumn := 0
			if len(listColumns) > 0 {
				baseColumn = listColumns[len(listColumns)-1]
			}
			if indent-baseColumn <= 3 {
				lineContent := strings.TrimRight(trimmed, "\r\n")
				if marker := listMarker.FindStringSubmatchIndex(lineContent); marker != nil {
					markerEnd := indent + marker[2]
					indent = indentColumn(trimmed[marker[2]:marker[3]], markerEnd)
					contentStart := marker[1]
					if contentStart == len(lineContent) {
						// An empty list item has one column of padding regardless of trailing whitespace.
						indent = markerEnd + 1
					} else if indent-markerEnd > 4 {
						indent = markerEnd + 1
						contentStart = marker[2] + 1
					}
					trimmed = trimmed[contentStart:]
					listColumns = append(listColumns, indent)
				}
			}
		}
		column := 0
		if len(listColumns) > 0 {
			column = listColumns[len(listColumns)-1]
		}
		rest := strings.TrimLeft(trimmed, "`")
		size := len(trimmed) - len(rest)
		fence := indent >= column && indent-column <= 3 && size >= 3
		switch {
		case fenceSize > 0:
			if fence && size >= fenceSize && strings.Trim(rest, " \t\r\n") == "" {
				spans = append(spans, codeSpan{fenceStart, end})
				fenceSize = 0
			}
		case fence && !strings.Contains(rest, "`"):
			spans = appendInlineCodeSpans(spans, text, ticks)
			ticks = ticks[:0]
			fenceStart, fenceSize, fenceIndent = pos, size, column
		case blank:
			spans = appendInlineCodeSpans(spans, text, ticks)
			ticks = ticks[:0]
		default:
			for cursor := 0; cursor < len(line); {
				i := strings.IndexByte(line[cursor:], '`')
				if i < 0 {
					break
				}
				start := cursor + i
				cursor = len(line) - len(strings.TrimLeft(line[start:], "`"))
				ticks = append(ticks, codeSpan{pos + start, pos + cursor})
			}
		}
		pos = end
	}
	if fenceSize > 0 {
		return append(spans, codeSpan{fenceStart, len(text)})
	}
	return appendInlineCodeSpans(spans, text, ticks)
}

func appendInlineCodeSpans(spans []codeSpan, text string, ticks []codeSpan) []codeSpan {
	if len(ticks) < 2 {
		return spans
	}
	// Count possible closers once. An unmatched run stays literal and cannot hide later spans.
	remaining := make(map[int]int)
	for _, tick := range ticks {
		remaining[tick.end-tick.start]++
	}
	var start, open int
	for _, tick := range ticks {
		size := tick.end - tick.start
		remaining[size]--
		if open != 0 {
			if size == open {
				spans = append(spans, codeSpan{start, tick.end})
				open = 0
			}
			continue
		}
		// Outside code, an odd number of backslashes escapes the first backtick.
		i := tick.start
		for i > 0 && text[i-1] == '\\' {
			i--
		}
		escaped := (tick.start - i) % 2
		if size > escaped && remaining[size-escaped] > 0 {
			start, open = tick.start+escaped, size-escaped
		}
	}
	return spans
}
