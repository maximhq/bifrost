package gemini

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Live Vertex streams with toolConfig.functionCallingConfig.streamFunctionCallArguments,
// captured 2026-12-03 and trimmed: string values cut short, thought signatures replaced.

const geminiStreamedArgsThoughtsThenCall = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"**Finalizing Note Conten","thought":true}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"**Refining Lighthouse De","thought":true}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_note","id":"0fcrVDvs","willContinue":true},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"Lighthouses have stood a","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" coastlines for centurie","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":", these towering beacons","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" across vast ocean expan","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" retain both functional ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"amed forces of nature. T","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"aring heritage and the s","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":"Maritime History","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":"Lighthouses","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[]"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":"Sentinels of the Sea","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":69,"candidatesTokenCount":186,"totalTokenCount":2798},"modelVersion":"gemini-3.7-flash"}
`

const geminiStreamedArgsParallelCalls = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_note","id":"YERkipbh","willContinue":true},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"Owls are","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" remarkable nocturnal ra","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" their sockets, they rot","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" talons, these stealthy ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" remarkable precision.","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":"owls","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":"wildlife","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[]"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":"Silent Predators of the ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_note","id":"8iqlKFVR","willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"Otters are highly intell","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":"-aquatic mammals celebra","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" they glide effortlessly","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":" sophisticated problem-s","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.content","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":"otters","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[0]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":"wildlife","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[1]","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[]"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":"Playful Masters of the W","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.title","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":227,"totalTokenCount":2066},"modelVersion":"gemini-3.7-flash"}
`

const geminiStreamedArgsLeafKinds = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"record_event","id":"pqSnxU4U","partialArgs":[{"jsonPath":"$.active","boolValue":false}],"willContinue":true},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].age","numberValue":31}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].name","stringValue":"Ann","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0]{}"},{"jsonPath":"$.attendees[1].age","numberValue":27}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1].name","stringValue":"Bo","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1].name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1]{}"},{"jsonPath":"$.count","numberValue":3}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.city","stringValue":"Paris","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.city","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.coords.lat","numberValue":48.8566},{"jsonPath":"$.location.coords.lng","numberValue":2.3522}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.meta{}"}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.name","stringValue":"Launch \"Q4\"","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.note","nullValue":null},{"jsonPath":"$.ratio","numberValue":0.75}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.summary","stringValue":"The fourth quarter produ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.summary","stringValue":" metrics indicate strong","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.summary","stringValue":" confirmed that every mi","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.summary","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.tags[]"}],"willContinue":true}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]}}],"modelVersion":"gemini-4-argon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":406,"candidatesTokenCount":184,"totalTokenCount":590},"modelVersion":"gemini-4-argon"}
`

const geminiStreamedArgsMalformed = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"record_event","id":"2N0stzc6","willContinue":true},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.a-b","stringValue":"dash","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.a-b","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.active","boolValue":false}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].age","numberValue":31}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].name","stringValue":"Ann","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0].name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[0]{}"},{"jsonPath":"$.attendees[1].age","numberValue":27}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1].name","stringValue":"Bo","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1].name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.attendees[1]{}"},{"jsonPath":"$.count","numberValue":3}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.first name","stringValue":"Ann","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.first name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.city","stringValue":"Paris","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.city","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.location.coords.lat","numberValue":48.8566},{"jsonPath":"$.location.coords.lng","numberValue":2.3522},{"jsonPath":"$.meta{}"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.name","stringValue":"Launch \"Q4\"","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.name","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.note","nullValue":null}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q'k","stringValue":"quote","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q'k","stringValue":""}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.ratio","numberValue":0.75}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.summary","stringValue":"The global launch event ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":272,"totalTokenCount":1067},"modelVersion":"gemini-3.7-flash"}
`

const (
	wantThoughtsThenCallArgs = `{"content":"Lighthouses have stood a coastlines for centurie, these towering beacons across vast ocean expan retain both functional amed forces of nature. Taring heritage and the s","tags":["Maritime History","Lighthouses"],"title":"Sentinels of the Sea"}`
	wantParallelFirstArgs    = `{"content":"Owls are remarkable nocturnal ra their sockets, they rot talons, these stealthy  remarkable precision.","tags":["owls","wildlife"],"title":"Silent Predators of the "}`
	wantParallelSecondArgs   = `{"content":"Otters are highly intell-aquatic mammals celebra they glide effortlessly sophisticated problem-s","tags":["otters","wildlife"],"title":"Playful Masters of the W"}`
	wantLeafKindsArgs        = `{"active":false,"attendees":[{"age":31,"name":"Ann"},{"age":27,"name":"Bo"}],"count":3,"location":{"city":"Paris","coords":{"lat":48.8566,"lng":2.3522}},"meta":{},"name":"Launch \"Q4\"","note":null,"ratio":0.75,"summary":"The fourth quarter produ metrics indicate strong confirmed that every mi","tags":[]}`
	wantMalformedPartialArgs = `{"a-b":"dash","active":false,"attendees":[{"age":31,"name":"Ann"},{"age":27,"name":"Bo"}],"count":3,"first name":"Ann","location":{"city":"Paris","coords":{"lat":48.8566,"lng":2.3522}},"meta":{},"name":"Launch \"Q4\"","note":null,"q'k":"quote","ratio":0.75,"summary":"The global launch event `
	geminiTestSignedSuffix   = thoughtSignatureSeparator + "c2lnbmF0dXJl"
)

// geminiSSEChunks decodes each data line of a captured stream the way the stream reader does.
func geminiSSEChunks(t testing.TB, sse string) []*GenerateContentResponse {
	t.Helper()
	var chunks []*GenerateContentResponse
	for _, line := range strings.Split(strings.TrimSpace(sse), "\n") {
		chunk, err := processGeminiStreamChunk([]byte(strings.TrimPrefix(line, "data: ")))
		require.NoError(t, err)
		chunks = append(chunks, chunk)
	}
	return chunks
}

type geminiChatStreamedCall struct {
	id, name    string
	headers     int
	argDeltas   int
	args        strings.Builder
	idOnHeaders bool
}

type geminiChatReplay struct {
	calls   []*geminiChatStreamedCall
	content string
	finish  string
}

// replayGeminiChatStream runs a captured stream through the chat converter and assembles
// each tool call the way an OpenAI client does: by index, appending arguments.
func replayGeminiChatStream(t *testing.T, sse string) geminiChatReplay {
	t.Helper()
	var out geminiChatReplay
	state := NewGeminiStreamState()
	for _, chunk := range geminiSSEChunks(t, sse) {
		deltas, bifrostErr, _ := chunk.ToBifrostChatCompletionStream(state)
		require.Nil(t, bifrostErr)
		for _, resp := range deltas {
			require.Len(t, resp.Choices, 1)
			choice := resp.Choices[0]
			if choice.FinishReason != nil {
				out.finish = *choice.FinishReason
			}
			delta := choice.ChatStreamResponseChoice.Delta
			if delta.Content != nil {
				out.content += *delta.Content
			}
			for _, tc := range delta.ToolCalls {
				for int(tc.Index) >= len(out.calls) {
					out.calls = append(out.calls, &geminiChatStreamedCall{idOnHeaders: true})
				}
				call := out.calls[tc.Index]
				if tc.ID != nil {
					call.headers++
					call.id = *tc.ID
					require.NotNil(t, tc.Function.Name)
					call.name = *tc.Function.Name
				} else if tc.Function.Name != nil || tc.Type != nil {
					call.idOnHeaders = false
				}
				if tc.Function.Arguments != "" {
					call.argDeltas++
					call.args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}
	return out
}

func TestGeminiStreamedArgsChat(t *testing.T) {
	t.Run("arguments stream after thoughts and close on the end part", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsThoughtsThenCall)
		require.Len(t, got.calls, 1)
		call := got.calls[0]
		assert.Equal(t, 1, call.headers)
		assert.True(t, call.idOnHeaders, "later deltas carry only index and arguments")
		assert.Equal(t, "0fcrVDvs"+geminiTestSignedSuffix, call.id)
		assert.Equal(t, "write_note", call.name)
		assert.Greater(t, call.argDeltas, 10)
		assert.Equal(t, wantThoughtsThenCallArgs, call.args.String())
		assert.Equal(t, "tool_calls", got.finish)
	})

	t.Run("parallel calls stream one after another on their own index", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsParallelCalls)
		require.Len(t, got.calls, 2)
		assert.Equal(t, "YERkipbh"+geminiTestSignedSuffix, got.calls[0].id)
		assert.Equal(t, "8iqlKFVR", got.calls[1].id, "only the first call carries a signature")
		assert.Equal(t, wantParallelFirstArgs, got.calls[0].args.String())
		assert.Equal(t, wantParallelSecondArgs, got.calls[1].args.String())
		assert.Equal(t, "tool_calls", got.finish)
	})

	t.Run("every value kind and container marker", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsLeafKinds)
		require.Len(t, got.calls, 1)
		assert.Equal(t, "pqSnxU4U"+geminiTestSignedSuffix, got.calls[0].id)
		assert.Equal(t, wantLeafKindsArgs, got.calls[0].args.String())
		assert.True(t, json.Valid([]byte(got.calls[0].args.String())))
	})

	t.Run("a call cut off by MALFORMED_FUNCTION_CALL keeps its partial arguments", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsMalformed)
		require.Len(t, got.calls, 1)
		assert.Equal(t, wantMalformedPartialArgs, got.calls[0].args.String())
		assert.Equal(t, ConvertGeminiFinishReasonToBifrost(FinishReasonMalformedFunctionCall), got.finish)
	})

	t.Run("text after the call closes its arguments", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsTextAfterCall)
		require.Len(t, got.calls, 1)
		assert.Equal(t, `{"q":"lighthouse \"keeper\""}`, got.calls[0].args.String())
		assert.Equal(t, "Searching now.", got.content)
		assert.Equal(t, "tool_calls", got.finish)
	})

	t.Run("MAX_TOKENS leaves the arguments partial under finish_reason length", func(t *testing.T) {
		got := replayGeminiChatStream(t, geminiStreamedArgsMaxTokens)
		require.Len(t, got.calls, 1)
		assert.Equal(t, `{"q":"lighthouse`, got.calls[0].args.String())
		assert.Equal(t, "length", got.finish)
	})
}

// Synthetic streams for the cases the live captures do not cover.
const geminiStreamedArgsTextAfterCall = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search","id":"c1","willContinue":true},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"lighthouse \"keeper\"","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Searching now."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":5,"totalTokenCount":10},"modelVersion":"gemini-3.7-flash"}
`

const geminiStreamedArgsMaxTokens = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"search","id":"c1","willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"lighthouse","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":5,"totalTokenCount":10},"modelVersion":"gemini-3.7-flash"}
`

// replayGeminiResponsesStream runs a captured stream through the Responses converter.
func replayGeminiResponsesStream(t *testing.T, sse, clientToolSearchName string) []*schemas.BifrostResponsesStreamResponse {
	t.Helper()
	state := acquireGeminiResponsesStreamState()
	defer releaseGeminiResponsesStreamState(state)
	state.ClientToolSearchName = clientToolSearchName
	var events []*schemas.BifrostResponsesStreamResponse
	for _, chunk := range geminiSSEChunks(t, sse) {
		got, bifrostErr := chunk.ToBifrostResponsesStream(len(events), state)
		require.Nil(t, bifrostErr)
		events = append(events, got...)
	}
	if !state.HasEmittedCompleted {
		events = append(events, FinalizeGeminiResponsesStream(state, nil, len(events))...)
	}
	for i, ev := range events {
		require.Equal(t, i, ev.SequenceNumber, "sequence numbers run without gaps")
	}
	return events
}

type geminiResponsesStreamedCall struct {
	itemID, callID string
	argDeltas      int
	deltas         strings.Builder
	doneEvents     int // arguments.done events, counted apart from their payload
	doneArgs       *string
	item           *schemas.ResponsesMessage
}

// geminiResponsesCalls groups function call events by output index and checks that every
// event of a call names the item it was opened with.
func geminiResponsesCalls(t *testing.T, events []*schemas.BifrostResponsesStreamResponse) (map[int]*geminiResponsesStreamedCall, []int) {
	t.Helper()
	calls := map[int]*geminiResponsesStreamedCall{}
	var order []int
	for _, ev := range events {
		switch ev.Type {
		case schemas.ResponsesStreamResponseTypeOutputItemAdded:
			if ev.Item.Type == nil || (*ev.Item.Type != schemas.ResponsesMessageTypeFunctionCall && *ev.Item.Type != schemas.ResponsesMessageTypeToolSearchCall) {
				continue
			}
			require.NotContains(t, calls, *ev.OutputIndex)
			calls[*ev.OutputIndex] = &geminiResponsesStreamedCall{itemID: *ev.ItemID, callID: *ev.Item.CallID}
			order = append(order, *ev.OutputIndex)
		case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
			call := calls[*ev.OutputIndex]
			require.NotNil(t, call)
			require.Equal(t, call.itemID, *ev.ItemID)
			require.Nil(t, call.item, "no delta after the item is done")
			call.argDeltas++
			call.deltas.WriteString(*ev.Delta)
		case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone:
			call := calls[*ev.OutputIndex]
			require.NotNil(t, call)
			require.Equal(t, call.itemID, *ev.ItemID)
			call.doneEvents++
			call.doneArgs = ev.Arguments
		case schemas.ResponsesStreamResponseTypeOutputItemDone:
			if call, ok := calls[*ev.OutputIndex]; ok {
				require.Equal(t, call.itemID, *ev.ItemID)
				call.item = ev.Item
			}
		}
	}
	return calls, order
}

func geminiTerminalEvent(t *testing.T, events []*schemas.BifrostResponsesStreamResponse) *schemas.BifrostResponsesStreamResponse {
	t.Helper()
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.NotNil(t, last.Response)
	return last
}

func TestGeminiStreamedArgsResponses(t *testing.T) {
	t.Run("arguments stream as deltas on an fc_ item and close completed", func(t *testing.T) {
		events := replayGeminiResponsesStream(t, geminiStreamedArgsThoughtsThenCall, "")
		calls, order := geminiResponsesCalls(t, events)
		require.Len(t, order, 1)
		call := calls[order[0]]
		assert.True(t, strings.HasPrefix(call.itemID, "fc_"), call.itemID)
		assert.NotContains(t, call.itemID, thoughtSignatureSeparator, "the signature rides only on call_id")
		assert.Equal(t, "0fcrVDvs", call.callID)
		assert.Contains(t, signedCallItems(geminiTerminalEvent(t, events).Response.Output), "reasoning:"+markedCallSignature("0fcrVDvs", []byte("signature")))
		assert.Greater(t, call.argDeltas, 10)
		assert.Equal(t, wantThoughtsThenCallArgs, call.deltas.String())
		assert.Equal(t, 1, call.doneEvents)
		require.NotNil(t, call.doneArgs)
		assert.Equal(t, wantThoughtsThenCallArgs, *call.doneArgs)
		require.NotNil(t, call.item)
		assert.Equal(t, "completed", *call.item.Status)
		assert.Equal(t, call.callID, *call.item.CallID)
		assert.Equal(t, "write_note", *call.item.Name)
		assert.Equal(t, wantThoughtsThenCallArgs, *call.item.Arguments)

		terminal := geminiTerminalEvent(t, events)
		assert.Equal(t, schemas.ResponsesStreamResponseTypeCompleted, terminal.Type)
		var found bool
		for _, item := range terminal.Response.Output {
			if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeFunctionCall {
				found = true
				assert.Equal(t, wantThoughtsThenCallArgs, *item.Arguments)
			}
		}
		assert.True(t, found, "response.completed carries the call")
	})

	t.Run("parallel calls get their own items in order", func(t *testing.T) {
		events := replayGeminiResponsesStream(t, geminiStreamedArgsParallelCalls, "")
		calls, order := geminiResponsesCalls(t, events)
		require.Len(t, order, 2)
		assert.Less(t, order[0], order[1])
		assert.NotEqual(t, calls[order[0]].itemID, calls[order[1]].itemID)
		assert.Equal(t, "YERkipbh", calls[order[0]].callID)
		assert.Equal(t, []string{"reasoning:" + markedCallSignature("YERkipbh", []byte("signature")), "function_call:YERkipbh", "function_call:8iqlKFVR"},
			signedCallItems(geminiTerminalEvent(t, events).Response.Output))
		assert.Equal(t, "8iqlKFVR", calls[order[1]].callID)
		assert.Equal(t, 1, calls[order[0]].doneEvents)
		assert.Equal(t, 1, calls[order[1]].doneEvents)
		assert.Equal(t, wantParallelFirstArgs, *calls[order[0]].doneArgs)
		assert.Equal(t, wantParallelSecondArgs, *calls[order[1]].doneArgs)
	})

	t.Run("every value kind and container marker", func(t *testing.T) {
		calls, order := geminiResponsesCalls(t, replayGeminiResponsesStream(t, geminiStreamedArgsLeafKinds, ""))
		require.Len(t, order, 1)
		assert.Equal(t, wantLeafKindsArgs, calls[order[0]].deltas.String())
		assert.Equal(t, 1, calls[order[0]].doneEvents)
		assert.Equal(t, wantLeafKindsArgs, *calls[order[0]].doneArgs)
	})

	t.Run("a call cut off by MALFORMED_FUNCTION_CALL ends incomplete without arguments.done", func(t *testing.T) {
		calls, order := geminiResponsesCalls(t, replayGeminiResponsesStream(t, geminiStreamedArgsMalformed, ""))
		require.Len(t, order, 1)
		call := calls[order[0]]
		assert.Zero(t, call.doneEvents)
		assert.Nil(t, call.doneArgs)
		require.NotNil(t, call.item)
		assert.Equal(t, "incomplete", *call.item.Status)
		assert.Equal(t, wantMalformedPartialArgs, *call.item.Arguments)
		assert.Equal(t, wantMalformedPartialArgs, call.deltas.String())
	})

	t.Run("MAX_TOKENS ends the call and the response incomplete", func(t *testing.T) {
		events := replayGeminiResponsesStream(t, geminiStreamedArgsMaxTokens, "")
		calls, order := geminiResponsesCalls(t, events)
		require.Len(t, order, 1)
		call := calls[order[0]]
		assert.Zero(t, call.doneEvents)
		assert.Nil(t, call.doneArgs)
		assert.Equal(t, "incomplete", *call.item.Status)
		assert.Equal(t, `{"q":"lighthouse`, *call.item.Arguments)
		assert.Equal(t, schemas.ResponsesStreamResponseTypeIncomplete, geminiTerminalEvent(t, events).Type)
	})

	t.Run("text after the call closes it before the message opens", func(t *testing.T) {
		events := replayGeminiResponsesStream(t, geminiStreamedArgsTextAfterCall, "")
		calls, order := geminiResponsesCalls(t, events)
		require.Len(t, order, 1)
		call := calls[order[0]]
		assert.Equal(t, 1, call.doneEvents)
		assert.Equal(t, `{"q":"lighthouse \"keeper\""}`, *call.doneArgs)
		assert.Equal(t, "completed", *call.item.Status)
		callDone, textAdded := -1, -1
		for i, ev := range events {
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && ev.ItemID != nil && *ev.ItemID == call.itemID {
				callDone = i
			}
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta && textAdded < 0 {
				textAdded = i
			}
		}
		require.GreaterOrEqual(t, textAdded, 0)
		assert.Less(t, callDone, textAdded)
	})

	t.Run("a client tool_search call keeps its arguments whole", func(t *testing.T) {
		const sse = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"tool_search","id":"s1","willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.query","stringValue":"weather","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.query","stringValue":" tools"}],"willContinue":true}}]}}],"modelVersion":"gemini-3.7-flash"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":5,"totalTokenCount":10},"modelVersion":"gemini-3.7-flash"}
`
		calls, order := geminiResponsesCalls(t, replayGeminiResponsesStream(t, sse, "tool_search"))
		require.Len(t, order, 1)
		call := calls[order[0]]
		assert.Zero(t, call.argDeltas)
		assert.Zero(t, call.doneEvents)
		assert.Nil(t, call.doneArgs)
		assert.Equal(t, schemas.ResponsesMessageTypeToolSearchCall, *call.item.Type)
		assert.Equal(t, `{"query":"weather tools"}`, *call.item.Arguments)
	})

	t.Run("the /genai egress still hands out the call whole", func(t *testing.T) {
		egress := NewBifrostToGeminiStreamState()
		var parts []*Part
		for _, ev := range replayGeminiResponsesStream(t, geminiStreamedArgsThoughtsThenCall, "") {
			if chunk := ToGeminiResponsesStreamResponse(ev, egress); chunk != nil {
				for _, cand := range chunk.Candidates {
					if cand.Content == nil {
						continue
					}
					for _, part := range cand.Content.Parts {
						if part.FunctionCall != nil {
							parts = append(parts, part)
						}
					}
				}
			}
		}
		require.Len(t, parts, 1)
		assert.Equal(t, "write_note", parts[0].FunctionCall.Name)
		assert.JSONEq(t, wantThoughtsThenCallArgs, string(parts[0].FunctionCall.Args))
		assert.Equal(t, []byte("signature"), parts[0].ThoughtSignature)
		assert.Equal(t, "0fcrVDvs", parts[0].FunctionCall.ID, "the signature rides only in thoughtSignature")
		assert.Empty(t, parts[0].FunctionCall.PartialArgs)
	})
}

func TestGeminiStreamedCallRebuildsArguments(t *testing.T) {
	str := func(s string) *string { return &s }
	pieces := func(args ...*PartialArg) []*PartialArg { return args }
	for _, tc := range []struct {
		name   string
		pieces []*PartialArg
		want   string
	}{
		{"no arguments", nil, `{}`},
		{"escapes in values and keys", pieces(
			&PartialArg{JSONPath: `$.say "hi"`, StringValue: str("a\"b\\c\nd\te\x01"), WillContinue: new(true)},
			&PartialArg{JSONPath: `$.say "hi"`, StringValue: str("")},
		), `{"say \"hi\"":"a\"b\\c\nd\te\u0001"}`},
		{"a string continued after its closing piece stays one value", pieces(
			&PartialArg{JSONPath: "$.s", StringValue: str("ab")},
			&PartialArg{JSONPath: "$.s", StringValue: str("cd")},
		), `{"s":"abcd"}`},
		{"a piece with no value ends a string, as in Google's controlLight example", pieces(
			&PartialArg{JSONPath: "$.brightness", NumberValue: "50"},
			&PartialArg{JSONPath: "$.colorTemperature", StringValue: str("warm"), WillContinue: new(true)},
			&PartialArg{JSONPath: "$.colorTemperature"},
		), `{"brightness":50,"colorTemperature":"warm"}`},
		{"a null at another path after a string is still null", pieces(
			&PartialArg{JSONPath: "$.s", StringValue: str("ab"), WillContinue: new(true)},
			&PartialArg{JSONPath: "$.n"},
		), `{"s":"ab","n":null}`},
		{"arrays of arrays", pieces(
			&PartialArg{JSONPath: "$.m[0][0]", NumberValue: "1"},
			&PartialArg{JSONPath: "$.m[0][1]", NumberValue: "2"},
			&PartialArg{JSONPath: "$.m[1][0]", NumberValue: "-3.5e2"},
		), `{"m":[[1,2],[-3.5e2]]}`},
		{"an empty container inside an array element", pieces(
			&PartialArg{JSONPath: "$.rows[0].cells[]"},
			&PartialArg{JSONPath: "$.rows[0]{}"},
			&PartialArg{JSONPath: "$.rows[1].cells[0]", BoolValue: new(true)},
		), `{"rows":[{"cells":[]},{"cells":[true]}]}`},
		{"closing markers after the last child change nothing", pieces(
			&PartialArg{JSONPath: "$.a.b", NumberValue: "1"},
			&PartialArg{JSONPath: "$.a{}"},
			&PartialArg{JSONPath: "$.c", BoolValue: new(false)},
		), `{"a":{"b":1},"c":false}`},
		{"a bracketed name keeps dots, brackets and quotes in the key", pieces(
			&PartialArg{JSONPath: `$['a.b']`, NumberValue: "1"},
			&PartialArg{JSONPath: `$.x["c[0]"][0]`, BoolValue: new(true)},
			&PartialArg{JSONPath: `$.x['it\'s \\ "q"']`, StringValue: str("v")},
			&PartialArg{JSONPath: `$.x["line\nbreak"]`, NumberValue: "2"},
			&PartialArg{JSONPath: `$['e.f']{}`},
		), `{"a.b":1,"x":{"c[0]":[true],"it's \\ \"q\"":"v","line\nbreak":2},"e.f":{}}`},
		{"a bracketed name that does not close is skipped", pieces(
			&PartialArg{JSONPath: `$['abc`, NumberValue: "1"},
			&PartialArg{JSONPath: `$['a']x`, NumberValue: "1"},
			&PartialArg{JSONPath: `$['a\`, NumberValue: "1"},
			&PartialArg{JSONPath: "$.ok", NumberValue: "1"},
		), `{"ok":1}`},
		{"unreadable paths are skipped", pieces(
			&PartialArg{JSONPath: "a", NumberValue: "1"},
			&PartialArg{JSONPath: "$.x[", NumberValue: "1"},
			&PartialArg{JSONPath: "$..", NumberValue: "1"},
			&PartialArg{JSONPath: "$.ok", NumberValue: "1"},
		), `{"ok":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var call geminiStreamedCall
			call.begin(0, "id", "f")
			call.add(&FunctionCall{PartialArgs: tc.pieces})
			assert.True(t, call.ended)
			got := call.delta()
			assert.Equal(t, tc.want, got)
			assert.True(t, json.Valid([]byte(got)), got)
		})
	}
	t.Run("reset keeps the buffers but clears what the call left in them", func(t *testing.T) {
		var call geminiStreamedCall
		call.begin(0, "id", "f")
		call.add(&FunctionCall{PartialArgs: pieces(
			&PartialArg{JSONPath: "$.user.address.city", StringValue: str("Paris"), WillContinue: new(true)},
		), WillContinue: new(true)})
		require.NotZero(t, cap(call.frames))
		require.NotZero(t, cap(call.segs))
		call.reset()
		assert.Empty(t, call.frames)
		assert.Empty(t, call.segs)
		assert.NotZero(t, cap(call.text), "a small buffer is kept for the next call")
		for _, f := range call.frames[:cap(call.frames)] {
			assert.Zero(t, f)
		}
		for _, seg := range call.segs[:cap(call.segs)] {
			assert.Zero(t, seg)
		}
		assert.Equal(t, make([]byte, cap(call.text)), call.text[:cap(call.text)])
	})
}

func TestApplyStreamFunctionCallArguments(t *testing.T) {
	fn := func(params string) *FunctionDeclaration {
		fd := &FunctionDeclaration{Name: "f"}
		if params != "" {
			fd.ParametersJSONSchema = json.RawMessage(params)
		}
		return fd
	}
	const params = `{"properties":{"city":{"description":"City name, e.g. St. Louis [US].","type":"string"},"opts":{"properties":{"max_results":{"type":"integer"}},"type":"object"}},"required":["city"],"type":"object"}`
	caps := schemas.ResolveModelCaps(schemas.Vertex, "gemini-3.8-flash")
	for _, tc := range []struct {
		name string
		req  *GeminiGenerationRequest
		caps schemas.ModelCaps
		want bool
	}{
		{"function tools on Gemini 3", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params), fn("")}}}}, caps, true},
		{"mode ANY", &GeminiGenerationRequest{
			Tools:      []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}},
			ToolConfig: &ToolConfig{FunctionCallingConfig: &FunctionCallingConfig{Mode: FunctionCallingConfigModeAny, AllowedFunctionNames: []string{"f"}}},
		}, caps, true},
		{"next to Google Search", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}, {GoogleSearch: &GoogleSearch{}}}}, caps, false},
		{"next to code execution", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}, CodeExecution: &ToolCodeExecution{}}}}, caps, false},
		{"mode NONE", &GeminiGenerationRequest{
			Tools:      []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}},
			ToolConfig: &ToolConfig{FunctionCallingConfig: &FunctionCallingConfig{Mode: FunctionCallingConfigModeNone}},
		}, caps, false},
		{"no tools", &GeminiGenerationRequest{}, caps, false},
		{"a dotted property name", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(`{"properties":{"filter.status":{"type":"string"}},"type":"object"}`)}}}}, caps, false},
		{"a bracketed nested property name", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(`{"properties":{"o":{"properties":{"w[0]":{"type":"string"}},"type":"object"}},"type":"object"}`)}}}}, caps, false},
		{"a dotted typed property name", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{{Name: "f", Parameters: &Schema{Type: TypeObject, Properties: map[string]*Schema{"a.b": {Type: TypeString}}}}}}}}, caps, false},
		{"Gemini 2.5", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}}}, schemas.ResolveModelCaps(schemas.Vertex, "gemini-2.5-flash"), false},
		{"gemini-3.1-flash-lite", &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}}}, schemas.ResolveModelCaps(schemas.Vertex, "gemini-3.1-flash-lite"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ApplyStreamFunctionCallArguments(nil, tc.req, tc.caps, false)
			var got *bool
			if tc.req.ToolConfig != nil && tc.req.ToolConfig.FunctionCallingConfig != nil {
				got = tc.req.ToolConfig.FunctionCallingConfig.StreamFunctionCallArguments
			}
			if tc.want {
				require.NotNil(t, got)
				assert.True(t, *got)
			} else {
				assert.Nil(t, got, "the flag is never written false")
			}
			if tc.name == "no tools" {
				assert.Nil(t, tc.req.ToolConfig, "a request without tools is left untouched")
			}
		})
	}

	t.Run("the datasheet decides over the model name", func(t *testing.T) {
		schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
			switch model {
			case "gemini-3.8-flash":
				return &schemas.ModelCapabilities{SupportsStreamFunctionCallArgs: new(false)}
			case "gemini-3.1-flash-lite":
				return &schemas.ModelCapabilities{SupportsStreamFunctionCallArgs: new(true)}
			}
			return nil
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
		off := &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}}}
		ApplyStreamFunctionCallArguments(nil, off, schemas.ResolveModelCaps(schemas.Vertex, "gemini-3.8-flash"), false)
		assert.Nil(t, off.ToolConfig)
		on := &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}}}
		ApplyStreamFunctionCallArguments(nil, on, schemas.ResolveModelCaps(schemas.Vertex, "gemini-3.1-flash-lite"), false)
		require.NotNil(t, on.ToolConfig)
		assert.True(t, *on.ToolConfig.FunctionCallingConfig.StreamFunctionCallArguments)
	})
	t.Run("eager_input_streaming false on every function tool turns it off", func(t *testing.T) {
		req := &GeminiGenerationRequest{Tools: []Tool{{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}}}
		ApplyStreamFunctionCallArguments(nil, req, caps, true)
		assert.Nil(t, req.ToolConfig)
	})
	t.Run("a /genai client's choice decides", func(t *testing.T) {
		choose := func(toolConfig *ToolConfig, tools ...Tool) *GeminiGenerationRequest {
			ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
			RecordStreamFunctionCallArguments(ctx, &GeminiGenerationRequest{ToolConfig: toolConfig})
			req := &GeminiGenerationRequest{Tools: tools}
			ApplyStreamFunctionCallArguments(ctx, req, caps, false)
			return req
		}
		functions := Tool{FunctionDeclarations: []*FunctionDeclaration{fn(params)}}
		asked := &ToolConfig{FunctionCallingConfig: &FunctionCallingConfig{StreamFunctionCallArguments: new(true)}}
		assert.Nil(t, choose(nil, functions).ToolConfig, "a client that did not ask never gets it")
		assert.Nil(t, choose(&ToolConfig{FunctionCallingConfig: &FunctionCallingConfig{StreamFunctionCallArguments: new(false)}}, functions).ToolConfig)
		on := choose(asked, functions)
		require.NotNil(t, on.ToolConfig)
		assert.True(t, *on.ToolConfig.FunctionCallingConfig.StreamFunctionCallArguments)
		assert.Nil(t, choose(asked, functions, Tool{GoogleSearch: &GoogleSearch{}}).ToolConfig, "Vertex would reject it next to Google Search")
	})
}

func TestGeminiJSONKeysPathSafe(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"properties":{"a":{"description":"x.y [z] {w}","enum":["a.b"]}}}`: true,
		`{"properties":{"a.b":{}}}`:                                         false,
		`{"properties" : {"a" : {"properties" : {"b{": {}}}}}}`:             false,
		`{"description":"say \"a.b\": now","properties":{"q":{}}}`:          true,
		`{"properties":{"a\\":{"description":"."}}}`:                        true,
		`{"properties":{"":{}}}`:                                            false,
	} {
		assert.Equal(t, want, geminiJSONKeysPathSafe([]byte(raw)), raw)
	}
}

func BenchmarkGeminiStreamedArgsChat(b *testing.B) {
	chunks := geminiSSEChunks(b, geminiStreamedArgsLeafKinds)
	b.ReportAllocs()
	for b.Loop() {
		state := NewGeminiStreamState()
		for _, chunk := range chunks {
			_, _, _ = chunk.ToBifrostChatCompletionStream(state)
		}
	}
}

func BenchmarkApplyStreamFunctionCallArguments(b *testing.B) {
	params := json.RawMessage(`{"properties":{"city":{"description":"City name, for example St. Louis. Use the full official name of the city, not an abbreviation, and include the state or region when two cities share a name.","type":"string"},"days":{"description":"Number of days to forecast, from 1 to 14.","type":"integer"},"units":{"enum":["metric","imperial"],"type":"string"}},"required":["city"],"type":"object"}`)
	caps := schemas.ResolveModelCaps(schemas.Vertex, "gemini-3.8-flash")
	tools := []Tool{{FunctionDeclarations: []*FunctionDeclaration{
		{Name: "get_weather", ParametersJSONSchema: params},
		{Name: "get_forecast", ParametersJSONSchema: params},
		{Name: "get_alerts", ParametersJSONSchema: params},
	}}}
	b.ReportAllocs()
	for b.Loop() {
		req := GeminiGenerationRequest{Tools: tools}
		ApplyStreamFunctionCallArguments(nil, &req, caps, false)
	}
}

// encodeGeminiArgs runs args through the /genai encoder in slices of size n.
func encodeGeminiArgs(args string, n int) ([]*PartialArg, bool) {
	var e geminiArgsEncoder
	var pieces []*PartialArg
	for i := 0; i < len(args); i += n {
		pieces = e.feed(args[i:min(i+n, len(args))], pieces)
	}
	return pieces, e.failed
}

// rebuildGeminiArgs reassembles pieces the way a Vertex client does.
func rebuildGeminiArgs(pieces []*PartialArg) string {
	var c geminiStreamedCall
	c.begin(0, "", "")
	for _, p := range pieces {
		c.write(p)
	}
	c.end()
	return string(c.text)
}

func TestGeminiArgsEncoder(t *testing.T) {
	t.Run("pieces take the shapes Vertex streams", func(t *testing.T) {
		pieces, failed := encodeGeminiArgs(`{"name":"Ann","tags":[],"meta":{},"n":null,"ok":true,"no":false,"x":-3.5e2,"list":[{"a":1},[2,"s"]],"e":""}`, 1000)
		require.False(t, failed)
		got, err := json.Marshal(pieces)
		require.NoError(t, err)
		assert.JSONEq(t, `[
			{"jsonPath":"$.name","stringValue":"Ann","willContinue":true},{"jsonPath":"$.name","stringValue":""},
			{"jsonPath":"$.tags[]"},{"jsonPath":"$.meta{}"},
			{"jsonPath":"$.n","nullValue":null},{"jsonPath":"$.ok","boolValue":true},{"jsonPath":"$.no","boolValue":false},
			{"jsonPath":"$.x","numberValue":-3.5e2},
			{"jsonPath":"$.list[0].a","numberValue":1},{"jsonPath":"$.list[1][0]","numberValue":2},
			{"jsonPath":"$.list[1][1]","stringValue":"s","willContinue":true},{"jsonPath":"$.list[1][1]","stringValue":""},
			{"jsonPath":"$.e","stringValue":""}]`, string(got))
		assert.Contains(t, string(got), `"numberValue":-3.5e2`, "a number goes out as sent")
	})
	t.Run("a string goes out as it arrives", func(t *testing.T) {
		var e geminiArgsEncoder
		first := e.feed(`{"content":"Light`, nil)
		second := e.feed(`houses guide ships","n":1}`, nil)
		require.Len(t, first, 1)
		assert.Equal(t, "Light", *first[0].StringValue)
		assert.True(t, *first[0].WillContinue)
		require.Len(t, second, 3)
		assert.Equal(t, "houses guide ships", *second[0].StringValue)
		assert.Equal(t, "", *second[1].StringValue)
		assert.Nil(t, second[1].WillContinue, "the closing piece ends the string")
		assert.Equal(t, json.Number("1"), second[2].NumberValue)
	})
	t.Run("any slicing rebuilds the same arguments", func(t *testing.T) {
		for _, args := range []string{
			`{}`,
			`{"a":1}`,
			"{ \"pretty\" : [ 1 , 2.5e-3 , true , null ] ,\n \"o\" : { } }",
			`{"esc":"q\"uote\\back\nline\té😀\/","raw":"é漢😀 done"}`,
			`{"deep":{"a":[[[]],{},[{"b":[-0.5,{"c":"d"}]}]]},"z":false}`,
			`{"lone":"\ud83d!","ctrl":"\u0001"}`,
			`{"a.b":{"c[0]":[1,{"d{e}":"f"}]},"q'\"\\":true,"":{"x.y":[]}}`,
		} {
			for _, n := range []int{1, 2, 3, 5, 7, len(args)} {
				pieces, failed := encodeGeminiArgs(args, n)
				require.False(t, failed, "%s in slices of %d", args, n)
				for _, p := range pieces {
					if p.StringValue != nil {
						assert.True(t, utf8.ValidString(*p.StringValue), "no rune is cut: %q", *p.StringValue)
					}
				}
				var want any
				require.NoError(t, json.Unmarshal([]byte(args), &want))
				wantJSON, _ := json.Marshal(want)
				assert.JSONEq(t, string(wantJSON), rebuildGeminiArgs(pieces), "%s in slices of %d", args, n)
			}
		}
	})
	t.Run("only a plain name uses the dot form, any other key goes in brackets", func(t *testing.T) {
		args := `{"labels":{"service.name":"x","a-b":1,"first name":2,"it's.\\":3,"":4,"t\tab[0]":5,"*":6,"1a":7,"max_results":8}}`
		pieces, failed := encodeGeminiArgs(args, 1000)
		require.False(t, failed)
		var paths []string
		for _, p := range pieces {
			if len(paths) == 0 || paths[len(paths)-1] != p.JSONPath {
				paths = append(paths, p.JSONPath)
			}
		}
		assert.Equal(t, []string{`$.labels['service.name']`, `$.labels['a-b']`, `$.labels['first name']`, `$.labels['it\'s.\\']`, `$.labels['']`, `$.labels['t\tab[0]']`, `$.labels['*']`, `$.labels['1a']`, `$.labels.max_results`}, paths)
		assert.JSONEq(t, args, rebuildGeminiArgs(pieces))
	})
	t.Run("text that is not a JSON object stops the pieces", func(t *testing.T) {
		for _, args := range []string{`[1,2]`, `{"a":tru}`, `{"a":1,}`, `{"a":"\x"}`, `{"a":[1}`, `{"a":1}x`} {
			_, failed := encodeGeminiArgs(args, 1000)
			assert.True(t, failed, args)
		}
	})
	t.Run("a null piece marshals as nullValue null", func(t *testing.T) {
		got, err := json.Marshal(&PartialArg{JSONPath: "$.n", Null: true})
		require.NoError(t, err)
		assert.Equal(t, `{"jsonPath":"$.n","nullValue":null}`, string(got))
	})
}

type geminiGenAICall struct {
	start  *Part
	pieces []*PartialArg
	parts  int // continuation parts
	ended  bool
}

// geminiGenAIChunks runs Bifrost stream events through the /genai egress.
func geminiGenAIChunks(events []*schemas.BifrostResponsesStreamResponse, streamArgs bool) []*GenerateContentResponse {
	egress := NewBifrostToGeminiStreamState()
	egress.StreamFunctionCallArguments = streamArgs
	var chunks []*GenerateContentResponse
	for _, ev := range events {
		if chunk := ToGeminiResponsesStreamResponse(ev, egress); chunk != nil {
			chunks = append(chunks, chunk)
		}
	}
	return chunks
}

// geminiGenAICalls reads the function calls of /genai chunks the way a Vertex client does.
func geminiGenAICalls(t *testing.T, chunks []*GenerateContentResponse) []*geminiGenAICall {
	t.Helper()
	var calls []*geminiGenAICall
	for _, chunk := range chunks {
		for _, cand := range chunk.Candidates {
			if cand.Content == nil {
				continue
			}
			for _, part := range cand.Content.Parts {
				fc := part.FunctionCall
				if fc == nil {
					continue
				}
				assert.Empty(t, fc.Args, "a streamed call never carries whole args")
				switch {
				case fc.Name != "":
					assert.True(t, geminiWillContinue(fc.WillContinue), "the start part says more follow")
					calls = append(calls, &geminiGenAICall{start: part})
				case len(fc.PartialArgs) > 0:
					require.NotEmpty(t, calls)
					call := calls[len(calls)-1]
					require.False(t, call.ended, "pieces after the end part")
					assert.True(t, geminiWillContinue(fc.WillContinue))
					call.pieces = append(call.pieces, fc.PartialArgs...)
					call.parts++
				default:
					require.NotEmpty(t, calls)
					assert.Nil(t, fc.WillContinue)
					calls[len(calls)-1].ended = true
				}
			}
		}
	}
	return calls
}

func TestGeminiStreamedArgsGenAIEgress(t *testing.T) {
	t.Run("id-less parallel calls of one function keep distinct ids", func(t *testing.T) {
		sse := strings.NewReplacer(`,"id":"YERkipbh"`, "", `,"id":"8iqlKFVR"`, "").Replace(geminiStreamedArgsParallelCalls)
		require.NotContains(t, sse, `"id":`)
		events := replayGeminiResponsesStream(t, sse, "")
		calls := geminiGenAICalls(t, geminiGenAIChunks(events, true))
		require.Len(t, calls, 2)
		first, second := calls[0].start.FunctionCall.ID, calls[1].start.FunctionCall.ID
		assert.NotEmpty(t, first)
		assert.NotEqual(t, first, second, "partialArgs egress: same-name calls need distinct ids to pair their results")
		assert.NotContains(t, first+second, thoughtSignatureSeparator)

		var whole []string
		for _, chunk := range geminiGenAIChunks(events, false) {
			for _, cand := range chunk.Candidates {
				if cand.Content == nil {
					continue
				}
				for _, part := range cand.Content.Parts {
					if part.FunctionCall != nil && part.FunctionCall.Name != "" {
						whole = append(whole, part.FunctionCall.ID)
					}
				}
			}
		}
		require.Len(t, whole, 2)
		assert.NotEqual(t, whole[0], whole[1], "whole-call egress: same-name calls need distinct ids")
	})
	t.Run("a client that asked gets the call as partialArgs", func(t *testing.T) {
		chunks := geminiGenAIChunks(replayGeminiResponsesStream(t, geminiStreamedArgsThoughtsThenCall, ""), true)
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 1)
		call := calls[0]
		assert.Equal(t, "write_note", call.start.FunctionCall.Name)
		assert.Equal(t, []byte("signature"), call.start.ThoughtSignature)
		assert.Equal(t, "0fcrVDvs", call.start.FunctionCall.ID, "the signature rides only in thoughtSignature")
		assert.GreaterOrEqual(t, call.parts, 2, "the arguments stream over several parts")
		assert.True(t, call.ended)
		assert.JSONEq(t, wantThoughtsThenCallArgs, rebuildGeminiArgs(call.pieces))
		for _, chunk := range chunks {
			body, err := providerUtils.MarshalSorted(chunk)
			require.NoError(t, err)
			assert.NotContains(t, string(body), `"args"`)
		}
	})
	t.Run("parallel calls go out one after another", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks(replayGeminiResponsesStream(t, geminiStreamedArgsParallelCalls, ""), true))
		require.Len(t, calls, 2)
		assert.Equal(t, "YERkipbh", calls[0].start.FunctionCall.ID)
		assert.Equal(t, []byte("signature"), calls[0].start.ThoughtSignature)
		assert.Equal(t, "8iqlKFVR", calls[1].start.FunctionCall.ID)
		assert.Empty(t, calls[1].start.ThoughtSignature)
		assert.JSONEq(t, wantParallelFirstArgs, rebuildGeminiArgs(calls[0].pieces))
		assert.JSONEq(t, wantParallelSecondArgs, rebuildGeminiArgs(calls[1].pieces))
		assert.True(t, calls[0].ended && calls[1].ended)
	})
	t.Run("every value kind survives, null as nullValue null", func(t *testing.T) {
		chunks := geminiGenAIChunks(replayGeminiResponsesStream(t, geminiStreamedArgsLeafKinds, ""), true)
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 1)
		assert.JSONEq(t, wantLeafKindsArgs, rebuildGeminiArgs(calls[0].pieces))
		var wire strings.Builder
		for _, chunk := range chunks {
			body, err := providerUtils.MarshalSorted(chunk)
			require.NoError(t, err)
			wire.Write(body)
		}
		assert.Contains(t, wire.String(), `{"jsonPath":"$.note","nullValue":null}`)
		assert.Contains(t, wire.String(), `"functionCall":{}`)
	})
	t.Run("a call cut off gets no end part", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks(replayGeminiResponsesStream(t, geminiStreamedArgsMalformed, ""), true))
		require.Len(t, calls, 1)
		assert.False(t, calls[0].ended)
		assert.NotEmpty(t, calls[0].pieces)
	})
	t.Run("a client that did not ask gets the whole call and no streaming fields", func(t *testing.T) {
		for _, sse := range []string{geminiStreamedArgsThoughtsThenCall, geminiStreamedArgsParallelCalls, geminiStreamedArgsLeafKinds} {
			var calls int
			for _, chunk := range geminiGenAIChunks(replayGeminiResponsesStream(t, sse, ""), false) {
				body, err := providerUtils.MarshalSorted(chunk)
				require.NoError(t, err)
				assert.NotContains(t, string(body), "partialArgs")
				assert.NotContains(t, string(body), "willContinue")
				assert.NotContains(t, string(body), thoughtSignatureSeparator)
				calls += strings.Count(string(body), `"functionCall"`)
			}
			assert.Positive(t, calls)
		}
	})

	call := func(i int) *int { return &i }
	added := func(i int, name, callID string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: call(i), Item: &schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{Name: new(name), CallID: new(callID), Arguments: new("")},
		}}
	}
	delta := func(i int, d string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: call(i), Delta: new(d)}
	}
	done := func(i int, args string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, OutputIndex: call(i), Arguments: new(args)}
	}
	itemDone := func(i int, status, args string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputItemDone, OutputIndex: call(i), Item: &schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall), Status: new(status), ResponsesToolMessage: &schemas.ResponsesToolMessage{Arguments: new(args)},
		}}
	}
	textDelta := func(i int, d string) *schemas.BifrostResponsesStreamResponse {
		return &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeOutputTextDelta, OutputIndex: call(i), Delta: new(d)}
	}
	// wire lists each part of the chunks in order: start, piece, end or the text itself.
	wire := func(chunks []*GenerateContentResponse) []string {
		var out []string
		for _, chunk := range chunks {
			for _, p := range chunk.Candidates[0].Content.Parts {
				switch {
				case p.FunctionCall == nil:
					out = append(out, p.Text)
				case p.FunctionCall.Name != "":
					out = append(out, "start")
				case len(p.FunctionCall.PartialArgs) > 0:
					out = append(out, "piece")
				default:
					out = append(out, "end")
				}
			}
		}
		return out
	}
	t.Run("another upstream's argument deltas become partialArgs", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "call_1"), delta(0, `{"q":"light`), delta(0, `house","n":`), delta(0, `3}`), done(0, `{"q":"lighthouse","n":3}`), itemDone(0, "completed", `{"q":"lighthouse","n":3}`),
		}, true))
		require.Len(t, calls, 1)
		assert.Equal(t, "call_1", calls[0].start.FunctionCall.ID)
		assert.Nil(t, calls[0].start.ThoughtSignature)
		assert.Equal(t, 3, calls[0].parts)
		assert.True(t, calls[0].ended)
		assert.JSONEq(t, `{"q":"lighthouse","n":3}`, rebuildGeminiArgs(calls[0].pieces))
	})
	t.Run("a key the dot form would misread goes out bracketed and replays as the same key", func(t *testing.T) {
		args := `{"labels":{"service.name":"checkout"}}`
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "create_alert", "call_1"), delta(0, `{"labels":{"service.na`), delta(0, `me":"check`), delta(0, `out"}}`), done(0, args), itemDone(0, "completed", args),
		}, true)
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 1)
		require.NotEmpty(t, calls[0].pieces)
		for _, p := range calls[0].pieces {
			assert.Equal(t, `$.labels['service.name']`, p.JSONPath)
		}
		assert.JSONEq(t, args, rebuildGeminiArgs(calls[0].pieces))
		replayed, _ := geminiHistoryCalls(geminiSDKHistory(t, chunks, "call_1"))
		require.Len(t, replayed, 1)
		assert.JSONEq(t, args, *replayed[0].Arguments)
	})
	t.Run("arguments sent only on done still go out as pieces", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "c1"), done(0, `{"q":"x"}`),
		}, true))
		require.Len(t, calls, 1)
		assert.True(t, calls[0].ended)
		assert.JSONEq(t, `{"q":"x"}`, rebuildGeminiArgs(calls[0].pieces))
	})
	t.Run("interleaved calls are held so each goes out whole in turn", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "a", "ca"), added(1, "b", "cb"), delta(1, `{"y":`), delta(0, `{"x":1}`), delta(1, `2}`), done(1, `{"y":2}`), done(0, `{"x":1}`),
		}, true)
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 2)
		assert.Equal(t, "a", calls[0].start.FunctionCall.Name)
		assert.Equal(t, "b", calls[1].start.FunctionCall.Name)
		assert.JSONEq(t, `{"x":1}`, rebuildGeminiArgs(calls[0].pieces))
		assert.JSONEq(t, `{"y":2}`, rebuildGeminiArgs(calls[1].pieces))
		assert.True(t, calls[0].ended && calls[1].ended)
	})
	t.Run("an item closed incomplete gets no end part", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "c1"), delta(0, `{"q":"li`), itemDone(0, "incomplete", `{"q":"li`),
		}, true))
		require.Len(t, calls, 1)
		assert.False(t, calls[0].ended)
	})
	t.Run("a call cut off after arguments.done gets no end part, as a chat bridge sends it", func(t *testing.T) {
		// The chat-to-Responses bridge closes every open call with arguments.done, then
		// output_item.done carrying the finish status, also when the token limit cut it.
		calls := geminiGenAICalls(t, geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "c1"), delta(0, `{"q":"li`), delta(0, `ght`), done(0, `{"q":"light`), itemDone(0, "incomplete", `{"q":"light`),
		}, true))
		require.Len(t, calls, 1)
		assert.False(t, calls[0].ended)
		assert.JSONEq(t, `{"q":"light"}`, rebuildGeminiArgs(calls[0].pieces))
	})
	t.Run("a call cut off while held behind another goes out after it with no end part", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "a", "ca"), added(1, "b", "cb"), delta(0, `{"x":1`), delta(1, `{"y":"tr`),
			done(1, `{"y":"tr`), itemDone(1, "incomplete", `{"y":"tr`), done(0, `{"x":1}`), itemDone(0, "completed", `{"x":1}`),
		}, true)
		assert.Equal(t, []string{"start", "piece", "end", "start", "piece"}, wire(chunks), "B stays off the wire until A ends")
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 2)
		assert.True(t, calls[0].ended)
		assert.False(t, calls[1].ended)
		assert.JSONEq(t, `{"y":"tr"}`, rebuildGeminiArgs(calls[1].pieces))
	})
	t.Run("a call whose arguments are empty still ends", func(t *testing.T) {
		calls := geminiGenAICalls(t, geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "ping", "c1"), done(0, ""), itemDone(0, "completed", ""),
		}, true))
		require.Len(t, calls, 1)
		assert.True(t, calls[0].ended)
		assert.Empty(t, calls[0].pieces)
	})
	t.Run("a call whose arguments are only whitespace still ends, as the whole call sends {}", func(t *testing.T) {
		for name, events := range map[string][]*schemas.BifrostResponsesStreamResponse{
			"done only":             {added(0, "ping", "c1"), done(0, "   "), itemDone(0, "completed", "   ")},
			"whitespace delta":      {added(0, "ping", "c1"), delta(0, " \n"), done(0, " \n"), itemDone(0, "completed", " \n")},
			"held behind a call":    {added(0, "a", "ca"), added(1, "ping", "c1"), delta(0, `{"x":1`), done(1, "  "), done(0, `{"x":1}`)},
			"held whitespace delta": {added(0, "a", "ca"), added(1, "ping", "c1"), delta(1, "  "), delta(0, `{"x":1`), done(1, "  "), done(0, `{"x":1}`)},
		} {
			calls := geminiGenAICalls(t, geminiGenAIChunks(events, true))
			require.NotEmpty(t, calls, name)
			ping := calls[len(calls)-1]
			assert.Equal(t, "ping", ping.start.FunctionCall.Name, name)
			assert.True(t, ping.ended, name)
			assert.Empty(t, ping.pieces, name)
		}
	})
	t.Run("text that arrives while a call is on the wire goes out after its end part", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "c1"), delta(0, `{"q":"li`), textDelta(1, "Searching now."), delta(0, `ght"}`), done(0, `{"q":"light"}`), itemDone(0, "completed", `{"q":"light"}`),
		}, true)
		assert.Equal(t, []string{"start", "piece", "piece", "end", "Searching now."}, wire(chunks))
		calls, outputs := geminiHistoryCalls(geminiSDKHistory(t, chunks, "c1"))
		require.Len(t, calls, 1, "the replayed call stays whole")
		assert.JSONEq(t, `{"q":"light"}`, *calls[0].Arguments)
		require.Len(t, outputs, 1)
	})
	t.Run("text held behind a call that never ends goes out when the stream ends, and replay leaves the call out", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "search", "c1"), delta(0, `{"q":"li`), textDelta(1, "Searching now."),
			{Type: schemas.ResponsesStreamResponseTypeIncomplete, Response: &schemas.BifrostResponsesResponse{}},
		}, true)
		assert.Equal(t, []string{"start", "piece", "Searching now."}, wire(chunks))
		calls, _ := geminiHistoryCalls(geminiSDKHistory(t, chunks))
		assert.Empty(t, calls, "the cut-off call never ran, so it is not replayed as a finished one")
		var text []string
		for _, c := range mergeGeminiStreamedCalls(geminiSDKHistory(t, chunks)) {
			for _, p := range c.Parts {
				if p.Text != "" {
					text = append(text, p.Text)
				}
			}
		}
		assert.Equal(t, []string{"go", "Searching now."}, text)
	})
	t.Run("a call still open when the stream ends is cut off, and a finished call queued behind it still goes out", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			added(0, "a", "ca"), added(1, "b", "cb"), delta(0, `{"q":"li`), delta(1, `{"y":"two"}`), done(1, `{"y":"two"}`), itemDone(1, "completed", `{"y":"two"}`),
			{Type: schemas.ResponsesStreamResponseTypeIncomplete, Response: &schemas.BifrostResponsesResponse{}},
		}, true)
		assert.Equal(t, []string{"start", "piece", "start", "piece", "end"}, wire(chunks))
		calls := geminiGenAICalls(t, chunks)
		require.Len(t, calls, 2)
		assert.False(t, calls[0].ended)
		assert.JSONEq(t, `{"q":"li"}`, rebuildGeminiArgs(calls[0].pieces))
		assert.True(t, calls[1].ended)
		assert.JSONEq(t, `{"y":"two"}`, rebuildGeminiArgs(calls[1].pieces))
		replayed, _ := geminiHistoryCalls(geminiSDKHistory(t, chunks))
		require.Len(t, replayed, 1)
		assert.Equal(t, "cb", *replayed[0].CallID)
		assert.JSONEq(t, `{"y":"two"}`, *replayed[0].Arguments)
	})
	t.Run("text before any call goes out in place", func(t *testing.T) {
		chunks := geminiGenAIChunks([]*schemas.BifrostResponsesStreamResponse{
			textDelta(0, "Searching now."), added(1, "search", "c1"), delta(1, `{"q":"light"}`), done(1, `{"q":"light"}`), itemDone(1, "completed", `{"q":"light"}`),
		}, true)
		assert.Equal(t, []string{"Searching now.", "start", "piece", "end"}, wire(chunks))
	})
}

// geminiSDKHistory builds the history the SDK chat records for a streamed reply: the prompt,
// one model content per chunk, then a function response for each call id.
func geminiSDKHistory(t *testing.T, chunks []*GenerateContentResponse, callIDs ...string) []Content {
	t.Helper()
	contents := []Content{{Role: "user", Parts: []*Part{{Text: "go"}}}}
	for _, chunk := range chunks {
		if len(chunk.Candidates) > 0 && chunk.Candidates[0].Content != nil && len(chunk.Candidates[0].Content.Parts) > 0 {
			contents = append(contents, *chunk.Candidates[0].Content)
		}
	}
	var responses []*Part
	for _, id := range callIDs {
		responses = append(responses, &Part{FunctionResponse: &FunctionResponse{ID: id, Name: "write_note", Response: json.RawMessage(`{"ok":true}`)}})
	}
	return append(contents, Content{Role: "user", Parts: responses})
}

// geminiHistoryCalls converts history and returns its function calls and outputs.
func geminiHistoryCalls(contents []Content) (calls, outputs []*schemas.ResponsesToolMessage) {
	for _, msg := range convertGeminiContentsToResponsesMessages(contents) {
		switch {
		case msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCall:
			calls = append(calls, msg.ResponsesToolMessage)
		case msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeFunctionCallOutput:
			outputs = append(outputs, msg.ResponsesToolMessage)
		}
	}
	return calls, outputs
}

func TestMergeGeminiStreamedCalls(t *testing.T) {
	t.Run("a streamed call replayed chunk by chunk becomes one call", func(t *testing.T) {
		calls, outputs := geminiHistoryCalls(geminiSDKHistory(t, geminiSSEChunks(t, geminiStreamedArgsThoughtsThenCall), "0fcrVDvs"))
		require.Len(t, calls, 1)
		assert.Equal(t, "write_note", *calls[0].Name)
		assert.Equal(t, "0fcrVDvs"+geminiTestSignedSuffix, *calls[0].CallID, "the signature is joined onto the call id")
		assert.JSONEq(t, wantThoughtsThenCallArgs, *calls[0].Arguments)
		require.Len(t, outputs, 1)
		assert.Equal(t, *calls[0].CallID, *outputs[0].CallID)
	})
	t.Run("the signature stays on the merged call", func(t *testing.T) {
		merged := mergeGeminiStreamedCalls(geminiSDKHistory(t, geminiSSEChunks(t, geminiStreamedArgsThoughtsThenCall), "0fcrVDvs"))
		var found bool
		for _, c := range merged {
			for _, p := range c.Parts {
				if p.FunctionCall != nil {
					assert.Equal(t, []byte("signature"), p.ThoughtSignature)
					assert.Nil(t, p.FunctionCall.PartialArgs)
					assert.Nil(t, p.FunctionCall.WillContinue)
					found = true
				}
			}
		}
		assert.True(t, found)
	})
	t.Run("parallel calls and every value kind", func(t *testing.T) {
		calls, outputs := geminiHistoryCalls(geminiSDKHistory(t, geminiSSEChunks(t, geminiStreamedArgsParallelCalls), "YERkipbh", "8iqlKFVR"))
		require.Len(t, calls, 2)
		assert.JSONEq(t, wantParallelFirstArgs, *calls[0].Arguments)
		assert.JSONEq(t, wantParallelSecondArgs, *calls[1].Arguments)
		require.Len(t, outputs, 2)
		calls, _ = geminiHistoryCalls(geminiSDKHistory(t, geminiSSEChunks(t, geminiStreamedArgsLeafKinds), "pqSnxU4U"))
		require.Len(t, calls, 1)
		assert.JSONEq(t, wantLeafKindsArgs, *calls[0].Arguments)
	})
	t.Run("what the /genai egress sends replays as the same call", func(t *testing.T) {
		chunks := geminiGenAIChunks(replayGeminiResponsesStream(t, geminiStreamedArgsLeafKinds, ""), true)
		calls, _ := geminiHistoryCalls(geminiSDKHistory(t, chunks, "pqSnxU4U"))
		require.Len(t, calls, 1)
		assert.Equal(t, "record_event", *calls[0].Name)
		assert.JSONEq(t, wantLeafKindsArgs, *calls[0].Arguments)
	})
	start := func(name, id string) *Part {
		return &Part{FunctionCall: &FunctionCall{Name: name, ID: id, WillContinue: new(true)}, ThoughtSignature: []byte("sig")}
	}
	piece := func(path, value string, more bool) *Part {
		fc := &FunctionCall{PartialArgs: []*PartialArg{{JSONPath: path, StringValue: new(value), WillContinue: new(true)}}}
		if more {
			fc.WillContinue = new(true)
		}
		return &Part{FunctionCall: fc}
	}
	t.Run("a call cut off before its end part is left out", func(t *testing.T) {
		merged := mergeGeminiStreamedCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "find lighthouses"}}},
			{Role: "model", Parts: []*Part{start("search", "c1")}},
			{Role: "model", Parts: []*Part{piece("$.q", "light", true)}},
			{Role: "user", Parts: []*Part{{Text: "try again"}}},
		})
		require.Len(t, merged, 2)
		assert.Equal(t, "find lighthouses", merged[0].Parts[0].Text)
		assert.Equal(t, "try again", merged[1].Parts[0].Text)
	})
	t.Run("a call still open when history ends is left out", func(t *testing.T) {
		merged := mergeGeminiStreamedCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{{Text: "Searching."}}},
			{Role: "model", Parts: []*Part{start("search", "c1")}},
			{Role: "model", Parts: []*Part{piece("$.q", "light", true)}},
		})
		require.Len(t, merged, 2)
		assert.Equal(t, "Searching.", merged[1].Parts[0].Text)
	})
	// Only a call's own end completes it on replay; text or another call in between does not.
	response := Content{Role: "user", Parts: []*Part{{FunctionResponse: &FunctionResponse{Name: "search", ID: "c1", Response: json.RawMessage(`{"ok":true}`)}}}}
	t.Run("model text between a call's pieces and its end part keeps the call", func(t *testing.T) {
		calls, outputs := geminiHistoryCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{start("search", "c1")}},
			{Role: "model", Parts: []*Part{piece("$.q", "light", true)}},
			{Role: "model", Parts: []*Part{{Text: "Searching now."}}},
			{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{}}}},
			response,
		})
		require.Len(t, calls, 1)
		assert.Equal(t, "c1", providerUtils.StripThoughtSignature(*calls[0].CallID))
		assert.JSONEq(t, `{"q":"light"}`, *calls[0].Arguments)
		require.Len(t, outputs, 1)
		assert.Equal(t, *calls[0].CallID, *outputs[0].CallID)
	})
	t.Run("model text after a call's pieces with no end part leaves the call out, the text stays", func(t *testing.T) {
		merged := mergeGeminiStreamedCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{start("search", "c1")}},
			{Role: "model", Parts: []*Part{piece("$.q", "li", true)}},
			{Role: "model", Parts: []*Part{{Text: "Searching now."}}},
		})
		require.Len(t, merged, 2)
		require.Len(t, merged[1].Parts, 1)
		assert.Nil(t, merged[1].Parts[0].FunctionCall)
		assert.Equal(t, "Searching now.", merged[1].Parts[0].Text)
	})
	t.Run("another call after a call's pieces leaves the first out", func(t *testing.T) {
		calls, _ := geminiHistoryCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{start("search", "c1")}},
			{Role: "model", Parts: []*Part{piece("$.q", "light", true)}},
			{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{Name: "other", ID: "c2", Args: json.RawMessage(`{}`)}}}},
		})
		require.Len(t, calls, 1)
		assert.Equal(t, "c2", *calls[0].CallID)
	})
	t.Run("a finished call next to a cut-off one still merges", func(t *testing.T) {
		calls, _ := geminiHistoryCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{start("a", "ca")}},
			{Role: "model", Parts: []*Part{piece("$.x", "done", true)}},
			{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{}}}},
			{Role: "model", Parts: []*Part{start("b", "cb")}},
			{Role: "model", Parts: []*Part{piece("$.y", "cu", true)}},
		})
		require.Len(t, calls, 1)
		assert.Equal(t, "a", *calls[0].Name)
		assert.JSONEq(t, `{"x":"done"}`, *calls[0].Arguments)
	})
	t.Run("a call whose last piece part says no more follow is finished", func(t *testing.T) {
		calls, _ := geminiHistoryCalls([]Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{start("a", "ca")}},
			{Role: "model", Parts: []*Part{piece("$.x", "done", false)}},
		})
		require.Len(t, calls, 1)
		assert.JSONEq(t, `{"x":"done"}`, *calls[0].Arguments)
	})
	t.Run("history without streamed pieces is returned as it is", func(t *testing.T) {
		contents := []Content{
			{Role: "user", Parts: []*Part{{Text: "go"}}},
			{Role: "model", Parts: []*Part{{FunctionCall: &FunctionCall{Name: "f", ID: "c1", Args: json.RawMessage(`{"a":1}`)}}}},
		}
		merged := mergeGeminiStreamedCalls(contents)
		assert.Same(t, &contents[0], &merged[0])
	})
}

// genAIStreamEgressEvents is one function call whose arguments arrive in 40 deltas.
func genAIStreamEgressEvents() []*schemas.BifrostResponsesStreamResponse {
	outputIndex := 0
	events := []*schemas.BifrostResponsesStreamResponse{{Type: schemas.ResponsesStreamResponseTypeOutputItemAdded, OutputIndex: &outputIndex, Item: &schemas.ResponsesMessage{
		Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{Name: schemas.Ptr("write_note"), CallID: schemas.Ptr("call_1"), Arguments: schemas.Ptr("")},
	}}}
	args := `{"content":"` + strings.Repeat("Lighthouses guide ships past the rocks. ", 30) + `","tags":["maritime","history"],"pages":3,"draft":false}`
	for i := 0; i < len(args); i += len(args)/40 + 1 {
		d := args[i:min(i+len(args)/40+1, len(args))]
		events = append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, OutputIndex: &outputIndex, Delta: &d})
	}
	return append(events, &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone, OutputIndex: &outputIndex, Arguments: &args})
}

func BenchmarkGenAIStreamFunctionCallEgress(b *testing.B) {
	events := genAIStreamEgressEvents()
	for _, tc := range []struct {
		name       string
		streamArgs bool
	}{{"whole call", false}, {"partialArgs", true}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				state := NewBifrostToGeminiStreamState()
				state.StreamFunctionCallArguments = tc.streamArgs
				for _, ev := range events {
					_ = ToGeminiResponsesStreamResponse(ev, state)
				}
			}
		})
	}
}
