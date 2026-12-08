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
			if index := strings.Index(content, marker); index >= 0 {
				if msg.ChatAssistantMessage == nil {
					msg.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
				}
				start := utf8.RuneCountInString(content[:index])
				msg.Annotations = append(msg.Annotations, schemas.ChatAssistantMessageAnnotation{Type: "url_citation", URLCitation: schemas.ChatAssistantMessageAnnotationCitation{URL: new(url), Title: title, StartIndex: start, EndIndex: start + len(marker)}})
			}
		}
	}
	return req, resp, nil
}
