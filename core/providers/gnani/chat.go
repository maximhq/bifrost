package gnani

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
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
		code := markdownCodeSpans(answer)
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

var markdownParser = goldmark.DefaultParser()

// Keep source byte offsets so citation indexes still refer to the original answer.
func markdownCodeSpans(answer string) []codeSpan {
	if !strings.ContainsAny(answer, "`\t") && !strings.Contains(answer, "~~~") && !strings.Contains(answer, "    ") {
		return nil
	}
	document := markdownParser.Parse(text.NewReader([]byte(answer)))
	var spans []codeSpan
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.Text:
			if node.Parent().Kind() == ast.KindCodeSpan {
				spans = append(spans, codeSpan{node.Segment.Start, node.Segment.Stop})
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			if fence, ok := node.(*ast.FencedCodeBlock); ok && fence.Info != nil {
				spans = append(spans, codeSpan{fence.Info.Segment.Start, fence.Info.Segment.Stop})
			}
			if lines := node.Lines(); lines.Len() > 0 {
				spans = append(spans, codeSpan{lines.At(0).Start, lines.At(lines.Len() - 1).Stop})
			}
		}
		return ast.WalkContinue, nil
	})
	return spans
}
