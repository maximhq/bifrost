package gnani

import (
	"bytes"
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
			if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil || !source.Get("id").Exists() {
				continue
			}
			marker := "[" + strconv.FormatInt(source.Get("id").Int(), 10) + "]"
			content := *msg.Content.ContentStr
			offset, codeTicks := 0, 0
			for {
				before, after, found := strings.Cut(content, marker)
				if !found {
					break
				}
				start := offset + utf8.RuneCountInString(before)
				codeTicks = scanCodeDelimiters(before, codeTicks)
				if codeTicks == 0 {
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

// Track backtick runs across markers so indexes inside inline and fenced code stay literal.
func scanCodeDelimiters(text string, open int) int {
	for {
		_, rest, found := strings.Cut(text, "`")
		if !found {
			return open
		}
		text = strings.TrimLeft(rest, "`")
		run := 1 + len(rest) - len(text)
		switch {
		case open == 0:
			open = run
		case open == run:
			open = 0
		}
	}
}
