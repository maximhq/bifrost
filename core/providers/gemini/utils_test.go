package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusedAudioURL is a link-local metadata address. The real fetcher (no stub) refuses it at
// dial time without any network traffic, which is what the 400-mapping tests rely on.
const refusedAudioURL = "https://169.254.169.254/latest/audio.wav"

func chatAudioURLRequest(urls ...string) *schemas.BifrostChatRequest {
	format := "wav"
	blocks := make([]schemas.ChatContentBlock, 0, len(urls))
	for _, url := range urls {
		blocks = append(blocks, schemas.ChatContentBlock{
			Type:       schemas.ChatContentBlockTypeInputAudio,
			InputAudio: &schemas.ChatInputAudio{URL: url, Format: &format},
		})
	}
	return &schemas.BifrostChatRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: blocks},
		}},
	}
}

func chatTextRequest() *schemas.BifrostChatRequest {
	text := "hello"
	return &schemas.BifrostChatRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
				{Type: schemas.ChatContentBlockTypeText, Text: &text},
			}},
		}},
	}
}

func batchAudioBody(url string) map[string]interface{} {
	return map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{
						"type":        "input_audio",
						"input_audio": map[string]interface{}{"url": url, "format": "wav"},
					},
				},
			},
		},
	}
}

func TestResolveChatAudioURLsDownloadsAudioForConverter(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := chatAudioURLRequest("https://audio.example/sample.wav")
	resolved, err := ResolveChatAudioURLs(ctx, request)
	require.NoError(t, err)
	require.Empty(t, request.Input[0].Content.ContentBlocks[0].InputAudio.Data, "the original request must survive for a retry")

	result, err := ToGeminiChatCompletionRequest(ctx, resolved)
	require.NoError(t, err)
	require.Len(t, result.Contents, 1)
	require.Len(t, result.Contents[0].Parts, 1)
	require.NotNil(t, result.Contents[0].Parts[0].InlineData)
	require.Equal(t, "audio/wav", result.Contents[0].Parts[0].InlineData.MIMEType)
	require.Equal(t, "YXVkaW8tYnl0ZXM=", result.Contents[0].Parts[0].InlineData.Data, "base64 of audio-bytes")
	require.Equal(t, int32(1), fetches.Load())
}

func TestToGeminiChatCompletionRequestDoesNotDownloadAudio(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ToGeminiChatCompletionRequest(ctx, chatAudioURLRequest("https://audio.example/sample.wav"))
	require.ErrorIs(t, err, errUnresolvedAudioURL)
	require.Zero(t, fetches.Load(), "converters must make no HTTP calls")
}

// Without a client format, the converter labels audio audio/mpeg. A URL download knows the real
// type from Content-Type, so an audio/* answer fills the missing format; an explicit format and a
// non-audio Content-Type are left as they are.
func TestResolveChatAudioURLsTakesFormatFromContentType(t *testing.T) {
	cases := []struct {
		name        string
		format      *string
		contentType string
		wantMIME    string
	}{
		{name: "no format, audio content type", contentType: "audio/wav", wantMIME: "audio/wav"},
		{name: "no format, non-audio content type", contentType: "application/octet-stream", wantMIME: "audio/mpeg"},
		{name: "no format, no content type", contentType: "", wantMIME: "audio/mpeg"},
		{name: "explicit format wins", format: schemas.Ptr("mp3"), contentType: "audio/wav", wantMIME: "audio/mp3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubAudioFetch(t, func(context.Context, string, int) (string, string, error) {
				return tc.contentType, base64.StdEncoding.EncodeToString([]byte("audio-bytes")), nil
			})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := chatAudioURLRequest("https://audio.example/clip")
			request.Input[0].Content.ContentBlocks[0].InputAudio.Format = tc.format

			resolved, err := ResolveChatAudioURLs(ctx, request)
			require.NoError(t, err)
			require.Equal(t, tc.format, request.Input[0].Content.ContentBlocks[0].InputAudio.Format, "the caller's block must not change")
			result, err := ToGeminiChatCompletionRequest(ctx, resolved)
			require.NoError(t, err)
			require.Equal(t, tc.wantMIME, result.Contents[0].Parts[0].InlineData.MIMEType)
		})
	}
}

func TestResolveChatAudioURLsSkipsToolResultAudio(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	request := chatAudioURLRequest("https://audio.example/gone.wav")
	request.Input[0].Role = schemas.ChatMessageRoleTool
	request.Input[0].ChatToolMessage = &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resolved, err := ResolveChatAudioURLs(ctx, request)
	require.NoError(t, err, "tool result audio is flattened to text, so its URL must not be fetched")
	require.Same(t, request, resolved)
	require.Zero(t, fetches.Load())
}

func TestResolveChatAudioURLsSkipsSystemMessageAudio(t *testing.T) {
	for _, role := range []schemas.ChatMessageRole{schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleDeveloper} {
		t.Run(string(role), func(t *testing.T) {
			fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

			request := chatAudioURLRequest("https://audio.example/gone.wav")
			request.Input[0].Role = role
			request.Input[0].Content.ContentBlocks = append([]schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeText,
				Text: schemas.Ptr("be brief"),
			}}, request.Input[0].Content.ContentBlocks...)
			request.Input = append(request.Input, schemas.ChatMessage{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
			})

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resolved, err := ResolveChatAudioURLs(ctx, request)
			require.NoError(t, err, "system and developer audio is dropped by the converter, so its URL must not be fetched")
			require.Same(t, request, resolved)
			require.Zero(t, fetches.Load())
		})
	}
}

func TestResolveChatAudioURLsSkipsTrailingAssistantPrefill(t *testing.T) {
	audioBlock := func(url string) schemas.ChatContentBlock {
		format := "wav"
		return schemas.ChatContentBlock{
			Type:       schemas.ChatContentBlockTypeInputAudio,
			InputAudio: &schemas.ChatInputAudio{URL: url, Format: &format},
		}
	}
	userText := func(text string) schemas.ChatMessage {
		return schemas.ChatMessage{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(text)},
		}
	}

	t.Run("trailing assistant prefill audio URL is skipped and request converts", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		request := &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-2.5-flash",
			Input: []schemas.ChatMessage{
				userText("hello"),
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock(refusedAudioURL)}},
				},
			},
		}

		resolved, err := ResolveChatAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Same(t, request, resolved)
		require.Zero(t, fetches.Load())
		require.Empty(t, request.Input[1].Content.ContentBlocks[0].InputAudio.Data)

		converted, err := ToGeminiChatCompletionRequest(ctx, resolved)
		require.NoError(t, err)
		require.Len(t, converted.Contents, 1)
		require.Equal(t, "user", converted.Contents[0].Role)
	})

	t.Run("retained user audio is resolved while trailing assistant prefill stays untouched", func(t *testing.T) {
		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		request := &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-2.5-flash",
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock("https://audio.example/user.wav")}},
				},
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock(refusedAudioURL)}},
				},
			},
		}

		resolved, err := ResolveChatAudioURLs(ctx, request)
		require.NoError(t, err)
		require.NotSame(t, request, resolved)
		require.Equal(t, int32(1), fetches.Load())
		require.Empty(t, request.Input[0].Content.ContentBlocks[0].InputAudio.Data, "original request must not be mutated")
		require.NotEmpty(t, resolved.Input[0].Content.ContentBlocks[0].InputAudio.Data)
		require.Empty(t, resolved.Input[1].Content.ContentBlocks[0].InputAudio.Data, "trailing assistant turn must stay unmodified")

		converted, err := ToGeminiChatCompletionRequest(ctx, resolved)
		require.NoError(t, err)
		require.Len(t, converted.Contents, 1)
		require.NotNil(t, converted.Contents[0].Parts[0].InlineData)
	})

	t.Run("non-trailing assistant history is still resolved and preserves original error index", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		request := &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-2.5-flash",
			Input: []schemas.ChatMessage{
				userText("first"),
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock(refusedAudioURL)}},
				},
				userText("second"),
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock(refusedAudioURL)}},
				},
			},
		}

		_, err := ResolveChatAudioURLs(ctx, request)
		require.Error(t, err)
		require.True(t, providerUtils.IsInvalidRequestError(err))
		require.Contains(t, err.Error(), "messages[1].content[0]")
	})

	t.Run("trailing assistant turn with tool calls, reasoning, or audio is still resolved", func(t *testing.T) {
		cases := []struct {
			name string
			msg  *schemas.ChatAssistantMessage
		}{
			{
				name: "tool calls",
				msg: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:       schemas.Ptr("call_1"),
						Type:     schemas.Ptr("function"),
						Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("fn"), Arguments: "{}"},
					}},
				},
			},
			{
				name: "reasoning",
				msg:  &schemas.ChatAssistantMessage{Reasoning: schemas.Ptr("thinking")},
			},
			{
				name: "audio",
				msg:  &schemas.ChatAssistantMessage{Audio: &schemas.ChatAudioMessageAudio{ID: "aud_1"}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				request := &schemas.BifrostChatRequest{
					Provider: schemas.Gemini,
					Model:    "gemini-2.5-flash",
					Input: []schemas.ChatMessage{
						userText("hello"),
						{
							Role:                 schemas.ChatMessageRoleAssistant,
							Content:              &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock("https://audio.example/sample.wav")}},
							ChatAssistantMessage: tc.msg,
						},
					},
				}

				resolved, err := ResolveChatAudioURLs(ctx, request)
				require.NoError(t, err)
				require.Equal(t, int32(1), fetches.Load())
				require.NotEmpty(t, resolved.Input[1].Content.ContentBlocks[0].InputAudio.Data)
			})
		}
	})

	t.Run("prefill-capable model still resolves trailing assistant turn", func(t *testing.T) {
		const model = "gemini-prefill-capable-test"
		schemas.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if p == schemas.Gemini && m == model {
				return &schemas.ModelCapabilities{SupportsAssistantPrefill: schemas.Ptr(true)}
			}
			return nil
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

		fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		request := &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    model,
			Input: []schemas.ChatMessage{
				userText("hello"),
				{
					Role:    schemas.ChatMessageRoleAssistant,
					Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{audioBlock("https://audio.example/sample.wav")}},
				},
			},
		}

		resolved, err := ResolveChatAudioURLs(ctx, request)
		require.NoError(t, err)
		require.Equal(t, int32(1), fetches.Load())
		require.NotEmpty(t, resolved.Input[1].Content.ContentBlocks[0].InputAudio.Data)
	})
}

func TestResolveChatAudioURLsSkipsInactiveBlockAudio(t *testing.T) {
	cases := []struct {
		name           string
		blocks         []schemas.ChatContentBlock
		wantFetches    int32
		wantFetchedURL string
		wantSameReq    bool
		checkParts     func(t *testing.T, parts []*Part)
	}{
		{
			name: "text block with inactive https audio url",
			blocks: []schemas.ChatContentBlock{{
				Type:       schemas.ChatContentBlockTypeText,
				Text:       schemas.Ptr("describe the weather"),
				InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/inactive.wav", Format: schemas.Ptr("wav")},
			}},
			wantFetches: 0,
			wantSameReq: true,
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 1)
				require.Equal(t, "describe the weather", parts[0].Text)
				require.Nil(t, parts[0].InlineData)
				require.Nil(t, parts[0].FileData)
			},
		},
		{
			name: "text block with inactive gs audio url without extension",
			blocks: []schemas.ChatContentBlock{{
				Type:       schemas.ChatContentBlockTypeText,
				Text:       schemas.Ptr("describe the weather"),
				InputAudio: &schemas.ChatInputAudio{URL: "gs://bucket/clip"},
			}},
			wantFetches: 0,
			wantSameReq: true,
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 1)
				require.Equal(t, "describe the weather", parts[0].Text)
				require.Nil(t, parts[0].InlineData)
				require.Nil(t, parts[0].FileData)
			},
		},
		{
			name: "file block with inactive audio url",
			blocks: []schemas.ChatContentBlock{{
				Type:       schemas.ChatContentBlockTypeFile,
				File:       &schemas.ChatInputFile{FileURL: schemas.Ptr("gs://bucket/doc.pdf"), FileType: schemas.Ptr("application/pdf")},
				InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/inactive.wav"},
			}},
			wantFetches: 0,
			wantSameReq: true,
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 1)
				require.NotNil(t, parts[0].FileData)
				require.Equal(t, "gs://bucket/doc.pdf", parts[0].FileData.FileURI)
				require.Equal(t, "application/pdf", parts[0].FileData.MIMEType)
				require.Nil(t, parts[0].InlineData)
			},
		},
		{
			name: "image block with inactive audio url",
			blocks: []schemas.ChatContentBlock{{
				Type:           schemas.ChatContentBlockTypeImage,
				ImageURLStruct: &schemas.ChatInputImage{URL: "https://images.example/pic.png"},
				InputAudio:     &schemas.ChatInputAudio{URL: "https://audio.example/inactive.wav"},
			}},
			wantFetches: 0,
			wantSameReq: true,
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 1)
				require.NotNil(t, parts[0].FileData)
				require.Equal(t, "https://images.example/pic.png", parts[0].FileData.FileURI)
				require.Nil(t, parts[0].InlineData)
			},
		},
		{
			name: "audio-only block still downloaded",
			blocks: []schemas.ChatContentBlock{{
				Type:       schemas.ChatContentBlockTypeInputAudio,
				InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/sample.wav", Format: schemas.Ptr("wav")},
			}},
			wantFetches:    1,
			wantFetchedURL: "https://audio.example/sample.wav",
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 1)
				require.NotNil(t, parts[0].InlineData)
				require.Equal(t, "audio/wav", parts[0].InlineData.MIMEType)
				require.Equal(t, base64.StdEncoding.EncodeToString([]byte("audio-bytes")), parts[0].InlineData.Data)
			},
		},
		{
			name: "text with inactive audio alongside active audio block",
			blocks: []schemas.ChatContentBlock{
				{
					Type:       schemas.ChatContentBlockTypeText,
					Text:       schemas.Ptr("listen"),
					InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/inactive.wav"},
				},
				{
					Type:       schemas.ChatContentBlockTypeInputAudio,
					InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/sample.wav", Format: schemas.Ptr("wav")},
				},
			},
			wantFetches:    1,
			wantFetchedURL: "https://audio.example/sample.wav",
			checkParts: func(t *testing.T, parts []*Part) {
				require.Len(t, parts, 2)
				require.Equal(t, "listen", parts[0].Text)
				require.Nil(t, parts[0].InlineData)
				require.NotNil(t, parts[1].InlineData)
				require.Equal(t, "audio/wav", parts[1].InlineData.MIMEType)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fetchedURL string
			var fetches atomic.Int32
			stubAudioFetch(t, func(_ context.Context, rawURL string, _ int) (string, string, error) {
				fetches.Add(1)
				fetchedURL = rawURL
				return "audio/wav", base64.StdEncoding.EncodeToString([]byte("audio-bytes")), nil
			})

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			request := &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentBlocks: tc.blocks},
				}},
			}
			resolved, err := ResolveChatAudioURLs(ctx, request)
			require.NoError(t, err)
			require.Equal(t, tc.wantFetches, fetches.Load())
			if tc.wantFetchedURL != "" {
				require.Equal(t, tc.wantFetchedURL, fetchedURL)
			}
			if tc.wantSameReq {
				require.Same(t, request, resolved)
			}

			result, err := ToGeminiChatCompletionRequest(ctx, resolved)
			require.NoError(t, err)
			require.Len(t, result.Contents, 1)
			tc.checkParts(t, result.Contents[0].Parts)
		})
	}
}

// A refused URL goes through the real fetcher (core/network SSRF dialer) and must come back as
// a caller error naming the block, not a conversion fault.
// The CGNAT and IPv6-transition cases are the ones a stdlib-predicate guard lets through.
func TestResolveChatAudioURLsRefusedURLIsBadRequest(t *testing.T) {
	for _, audioURL := range []string{
		refusedAudioURL,                      // link-local metadata
		"https://100.100.100.200/audio.wav",  // Alibaba metadata, CGNAT 100.64.0.0/10
		"https://100.64.0.1/audio.wav",       // CGNAT, EKS pod space
		"https://[64:ff9b::a9fe:a9fe]/a.wav", // NAT64-wrapped 169.254.169.254
		"https://[2002:a9fe:a9fe::1]/a.wav",  // 6to4-wrapped 169.254.169.254
		"https://127.0.0.1/audio.wav",        // loopback
	} {
		t.Run(audioURL, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest(audioURL))
			require.Error(t, err)
			require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
			require.Contains(t, err.Error(), "messages[0].content[0]")
		})
	}
}

// The 400 must survive the provider method: CheckContextAndGetRequestBody used to turn every
// resolver error into a 500, and the upstream must never be called.
func TestChatCompletionRefusedAudioURLReturns400(t *testing.T) {
	var upstreamHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	provider := NewGeminiProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
	}, testNoopLogger{})
	key := schemas.Key{Value: *schemas.NewSecretVar("dummy-key")}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bErr := provider.ChatCompletion(ctx, key, chatAudioURLRequest(refusedAudioURL))
	require.NotNil(t, bErr)
	require.NotNil(t, bErr.StatusCode)
	require.Equal(t, http.StatusBadRequest, *bErr.StatusCode, "message: %s", bErr.Error.Message)
	require.Contains(t, bErr.Error.Message, "messages[0].content[0]")
	require.NotContains(t, bErr.Error.Message, "latest/audio.wav?", "no query string may be echoed")
	require.Zero(t, upstreamHits.Load())
}

func TestResolveChatAudioURLsCancelledContextIsNotBadRequest(t *testing.T) {
	stubAudioFetch(t, func(ctx context.Context, _ string, _ int) (string, string, error) {
		return "", "", errors.New("connection reset")
	})
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)

	_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest("https://audio.example/sample.wav"))
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, providerUtils.IsInvalidRequestError(err), "a cancelled request is not the caller's bad input")
}

// A deadline or cancellation that interrupts an audio URL download must reach the client as a
// timeout or cancellation, not as a 500 conversion fault, and the upstream must never be called.
func TestChatCompletionInterruptedAudioDownloadKeepsContextError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newCtx    func(fetchStarted <-chan struct{}) (context.Context, context.CancelFunc)
		wantType  string
		wantCode  *int
		wantCause error
	}{
		{
			name: "deadline",
			// Long enough for the request to reach the fetch; the stub then blocks until it fires.
			newCtx: func(<-chan struct{}) (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 250*time.Millisecond)
			},
			wantType:  schemas.RequestTimedOut,
			wantCode:  schemas.Ptr(http.StatusGatewayTimeout),
			wantCause: context.DeadlineExceeded,
		},
		{
			name: "cancellation",
			newCtx: func(fetchStarted <-chan struct{}) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				go func() {
					select {
					case <-fetchStarted:
						cancel()
					case <-ctx.Done():
					}
				}()
				return ctx, cancel
			},
			wantType:  schemas.RequestCancelled,
			wantCause: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetchStarted := make(chan struct{})
			var fetches atomic.Int32
			stubAudioFetch(t, func(ctx context.Context, _ string, _ int) (string, string, error) {
				if fetches.Add(1) == 1 {
					close(fetchStarted)
				}
				<-ctx.Done()
				return "", "", ctx.Err()
			})
			var upstreamHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			provider := NewGeminiProvider(&schemas.ProviderConfig{
				NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
			}, testNoopLogger{})
			key := schemas.Key{Value: *schemas.NewSecretVar("dummy-key")}

			parent, cancel := tc.newCtx(fetchStarted)
			defer cancel()
			ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
			_, bErr := provider.ChatCompletion(ctx, key, chatAudioURLRequest("https://audio.example/sample.wav"))
			require.NotNil(t, bErr)
			require.NotNil(t, bErr.Error)
			require.NotNil(t, bErr.Error.Type, "message: %s", bErr.Error.Message)
			require.Equal(t, tc.wantType, *bErr.Error.Type)
			require.Equal(t, tc.wantCode, bErr.StatusCode)
			require.ErrorIs(t, bErr.Error.Error, tc.wantCause)
			require.Equal(t, int32(1), fetches.Load(), "the context must interrupt a download that had started")
			require.Zero(t, upstreamHits.Load())
		})
	}
}

// Three 10 MiB clips pass the 25 MiB per-URL cap one by one, but not the per-request total.
func TestResolveChatAudioURLsEnforcesPerRequestTotal(t *testing.T) {
	fetches := stubAudioFetchBytes(t, make([]byte, 10*1024*1024))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest(
		"https://audio.example/a.wav", "https://audio.example/b.wav", "https://audio.example/c.wav",
	))
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.Contains(t, err.Error(), "messages[0].content[2]")
	require.Equal(t, int32(3), fetches.Load(), "the fetch that crosses the budget is the last one")
}

// Once the per-request byte budget hits 0, any further audio URL is refused before fetching.
func TestAudioURLBudgetRefusesBeforeFetchingWhenExhausted(t *testing.T) {
	fetches := stubAudioFetchBytes(t, make([]byte, maxAudioURLBytesPerRequest))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest(
		"https://audio.example/full.wav", "https://audio.example/extra.wav",
	))
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.Contains(t, err.Error(), "messages[0].content[1]")
	require.Contains(t, err.Error(), "total allowed per request")
	require.Equal(t, int32(1), fetches.Load(), "second URL must not be fetched when remaining budget is 0")
}

// Each fetch receives the remaining request budget so a second URL over the remaining
// budget is cut off at b.remaining instead of downloading up to 25 MiB. The 400 message
// distinguishes exceeding the per-request total from hitting the 25 MiB per-URL cap.
func TestAudioURLBudgetPassesRemainingLimitAndPreservesErrorMessages(t *testing.T) {
	t.Run("second URL is cut off at remaining budget with per-request total error", func(t *testing.T) {
		const firstSize = 20 * 1024 * 1024
		const wantSecondLimit = maxAudioURLBytesPerRequest - firstSize
		var seenLimits []int
		stubAudioFetch(t, func(_ context.Context, url string, maxBytes int) (string, string, error) {
			seenLimits = append(seenLimits, maxBytes)
			if url == "https://audio.example/first.wav" {
				return "audio/wav", base64.StdEncoding.EncodeToString(make([]byte, firstSize)), nil
			}
			// Simulate the fetcher cutting off a 10 MiB clip at maxBytes.
			return "", "", errors.Join(errors.New("resource exceeds limit"), providerUtils.ErrFetchedBodyTooLarge)
		})

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest(
			"https://audio.example/first.wav", "https://audio.example/second.wav",
		))
		require.Error(t, err)
		require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
		require.Equal(t, []int{maxAudioURLBytesPerRequest, wantSecondLimit}, seenLimits)
		require.Contains(t, err.Error(), "exceeds the 26214400-byte total allowed per request")
		require.Contains(t, err.Error(), "messages[0].content[1]")
	})

	t.Run("first URL hitting the 25 MiB per-URL cap keeps the per-URL limit message", func(t *testing.T) {
		var seenLimit int
		stubAudioFetch(t, func(_ context.Context, _ string, maxBytes int) (string, string, error) {
			seenLimit = maxBytes
			return "", "", errors.Join(
				errors.New(`resource at "https://audio.example/huge.wav" exceeds 26214400-byte limit`),
				providerUtils.ErrFetchedBodyTooLarge,
			)
		})

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest("https://audio.example/huge.wav"))
		require.Error(t, err)
		require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
		require.Equal(t, maxAudioURLBytesPerRequest, seenLimit)
		require.Contains(t, err.Error(), "exceeds 26214400-byte limit")
		require.NotContains(t, err.Error(), "total allowed per request")
		require.Contains(t, err.Error(), "messages[0].content[0]")
	})
}

// One-byte clips never reach the byte total, so the number of fetches has its own cap.
func TestResolveChatAudioURLsCapsFetchCount(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("a"))
	urls := make([]string, maxAudioURLFetchesPerRequest+1)
	for i := range urls {
		urls[i] = "https://audio.example/a.wav"
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest(urls[:maxAudioURLFetchesPerRequest]...))
	require.NoError(t, err, "a request at the cap must be accepted")
	require.EqualValues(t, maxAudioURLFetchesPerRequest, fetches.Load())

	fetches.Store(0)
	_, err = ResolveChatAudioURLs(ctx, chatAudioURLRequest(urls...))
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.EqualValues(t, maxAudioURLFetchesPerRequest, fetches.Load(), "the URL past the cap must not be fetched")
}

func TestResolveChatAudioURLsLeavesTextRequestUntouched(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := chatTextRequest()
	var resolved *schemas.BifrostChatRequest
	allocs := testing.AllocsPerRun(100, func() {
		resolved, _ = ResolveChatAudioURLs(ctx, request)
	})
	require.Same(t, request, resolved)
	require.Zero(t, allocs)
}

func TestResolveBatchAudioURLsLeavesBodyWithoutAudioUntouched(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	body := map[string]interface{}{
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}
	resolved, err := ResolveBatchAudioURLs(context.Background(), body, NewAudioURLBudget())
	require.NoError(t, err)
	require.Equal(t, reflect.ValueOf(body).Pointer(), reflect.ValueOf(resolved).Pointer(), "a body with no audio URL must be returned as-is")
	require.Zero(t, fetches.Load())
}

// A Go caller may mix decoded JSON and typed messages in one []interface{}; the typed
// message's URL-only audio must still be downloaded rather than reach the converter as
// errUnresolvedAudioURL.
func TestResolveBatchAudioURLsResolvesMixedShapeMessages(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("audio-bytes"))

	body := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "be brief"},
			schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{URL: "https://audio.example/sample.wav", Format: schemas.Ptr("wav")},
			}}}},
		},
	}
	resolved, err := ResolveBatchAudioURLs(context.Background(), body, NewAudioURLBudget())
	require.NoError(t, err)
	require.EqualValues(t, 1, fetches.Load())

	req, err := ToGeminiBatchGenerateContentRequest(resolved)
	require.NoError(t, err)
	require.Len(t, req.Contents, 1)
	require.NotNil(t, req.Contents[0].Parts[0].InlineData)
	require.Equal(t, "YXVkaW8tYnl0ZXM=", req.Contents[0].Parts[0].InlineData.Data, "base64 of audio-bytes")
}

func TestResolveBatchAudioURLsResolvesIntoCopy(t *testing.T) {
	stubAudioFetchBytes(t, []byte("audio-bytes"))

	body := batchAudioBody("https://audio.example/sample.wav")
	resolved, err := ResolveBatchAudioURLs(context.Background(), body, NewAudioURLBudget())
	require.NoError(t, err)

	req, err := ToGeminiBatchGenerateContentRequest(resolved)
	require.NoError(t, err)
	require.Len(t, req.Contents, 1)
	require.NotNil(t, req.Contents[0].Parts[0].InlineData)
	require.Equal(t, "YXVkaW8tYnl0ZXM=", req.Contents[0].Parts[0].InlineData.Data, "base64 of audio-bytes")

	_, err = ToGeminiBatchGenerateContentRequest(body)
	require.ErrorIs(t, err, errUnresolvedAudioURL, "the caller's body must not be mutated")
}

// A 10 MiB clip encodes with two padding characters; the budget charges its decoded size, so
// 10 MiB plus 15 MiB fits the 25 MiB budget exactly.
func TestAudioURLBudgetChargesDecodedSizeNotPadding(t *testing.T) {
	payloads := map[string][]byte{
		"https://audio.example/a.wav": make([]byte, 10*1024*1024),
		"https://audio.example/b.wav": make([]byte, 15*1024*1024),
	}
	stubAudioFetch(t, func(_ context.Context, url string, _ int) (string, string, error) {
		encoded := base64.StdEncoding.EncodeToString(payloads[url])
		if strings.HasSuffix(encoded, "==") {
			encoded = encoded[:72] + "\r\n" + encoded[72:len(encoded)-1] + "\r\n=\n"
		}
		return "audio/wav", encoded, nil
	})
	require.True(t, strings.HasSuffix(base64.StdEncoding.EncodeToString(payloads["https://audio.example/a.wav"]), "=="))

	budget := NewAudioURLBudget()
	_, err := ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/a.wav"), budget)
	require.NoError(t, err)
	_, err = ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/b.wav"), budget)
	require.NoError(t, err, "10 MiB + 15 MiB equals the budget and must be accepted")
	require.Zero(t, budget.remaining)
}

// One budget is shared by every item of an inline batch, so a batch cannot hold N x 25 MiB.
func TestResolveBatchAudioURLsSharesBudgetAcrossItems(t *testing.T) {
	stubAudioFetchBytes(t, make([]byte, 15*1024*1024))

	budget := NewAudioURLBudget()
	_, err := ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/a.wav"), budget)
	require.NoError(t, err)
	_, err = ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/b.wav"), budget)
	require.Error(t, err)

	bErr := BatchAudioURLError(1, "item-b", err)
	require.NotNil(t, bErr.StatusCode)
	require.Equal(t, http.StatusBadRequest, *bErr.StatusCode)
	require.True(t, strings.HasPrefix(bErr.Error.Message, `batch request item 1 (custom_id "item-b"): `), bErr.Error.Message)
}

// The fetch cap is shared the same way, so splitting URLs over batch items does not raise it.
func TestResolveBatchAudioURLsSharesFetchCapAcrossItems(t *testing.T) {
	fetches := stubAudioFetchBytes(t, []byte("a"))

	budget := NewAudioURLBudget()
	for range maxAudioURLFetchesPerRequest {
		_, err := ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/a.wav"), budget)
		require.NoError(t, err)
	}
	_, err := ResolveBatchAudioURLs(context.Background(), batchAudioBody("https://audio.example/a.wav"), budget)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.EqualValues(t, maxAudioURLFetchesPerRequest, fetches.Load())
}

// A request that ended after its last allowed fetch reports how it ended, not the cap.
func TestResolveBatchAudioURLsReportsContextErrorOverFetchCap(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	for name, tc := range map[string]struct {
		ctx  context.Context
		want error
	}{
		"cancelled": {cancelled, context.Canceled},
		"expired":   {expired, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			fetches := stubAudioFetchBytes(t, []byte("a"))
			budget := NewAudioURLBudget()
			budget.remainingFetches = 0

			_, err := ResolveBatchAudioURLs(tc.ctx, batchAudioBody("https://audio.example/a.wav"), budget)
			require.ErrorIs(t, err, tc.want)
			require.False(t, providerUtils.IsInvalidRequestError(err), "want no 400-class error, got %v", err)
			require.Zero(t, fetches.Load())
		})
	}
}

func TestBatchAudioURLErrorKeepsInternalFaultsAs500(t *testing.T) {
	bErr := BatchAudioURLError(0, "x", errors.New("failed to marshal messages"))
	require.Nil(t, bErr.StatusCode, "a non-caller fault keeps the operation-error default")
}

// An interrupted inline-batch download must classify like the converter path: a deadline is a
// 504 RequestTimedOut and a cancellation is RequestCancelled, not a typeless 500.
func TestBatchAudioURLErrorMapsContextErrorsLikeConverter(t *testing.T) {
	deadline := BatchAudioURLError(0, "x", errors.Join(errors.New("download"), context.DeadlineExceeded))
	require.NotNil(t, deadline.StatusCode)
	require.Equal(t, 504, *deadline.StatusCode)
	require.NotNil(t, deadline.Error.Type)
	require.Equal(t, schemas.RequestTimedOut, *deadline.Error.Type)

	cancelled := BatchAudioURLError(0, "x", errors.Join(errors.New("download"), context.Canceled))
	require.NotNil(t, cancelled.Error.Type)
	require.Equal(t, schemas.RequestCancelled, *cancelled.Error.Type)
}

// The check runs on every Gemini chat request, so a request with no audio URL must
// pay for a scan and nothing else.
func BenchmarkResolveChatAudioURLs(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	request := chatTextRequest()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ResolveChatAudioURLs(ctx, request); err != nil {
			b.Fatal(err)
		}
	}
}

// Gemini 3.x occasionally ends a tool-using turn with MALFORMED_RESPONSE (or
// MALFORMED_FUNCTION_CALL) and a candidate holding only its role: the model tried
// to emit a function call it could not encode. Mapped to "stop", that reached
// Anthropic-shaped clients as end_turn with empty content, and Claude Code stopped
// mid-task. It must instead fail as a retryable 502.
const malformedResponseBody = `{"candidates":[{"content":{"role":"model"},"finishReason":"MALFORMED_RESPONSE"}],` +
	`"usageMetadata":{"promptTokenCount":30,"totalTokenCount":111,"thoughtsTokenCount":81},` +
	`"modelVersion":"gemini-3.1-pro-preview","responseId":"HzkEa9eBCNyRvfIPuK6LKA"}`

func TestMalformedOutputError(t *testing.T) {
	t.Run("MalformedResponseIsRetryable502", func(t *testing.T) {
		var response GenerateContentResponse
		require.NoError(t, json.Unmarshal([]byte(malformedResponseBody), &response))

		err := response.MalformedOutputError()
		require.NotNil(t, err)
		require.NotNil(t, err.StatusCode)
		assert.Equal(t, 502, *err.StatusCode)
		assert.False(t, err.IsBifrostError)
		require.NotNil(t, err.Type)
		assert.Equal(t, "malformed_response", *err.Type)
		assert.Contains(t, err.Error.Message, "MALFORMED_RESPONSE")
	})

	t.Run("MalformedFunctionCallIncludesFinishMessage", func(t *testing.T) {
		response := &GenerateContentResponse{
			Candidates: []*Candidate{{
				FinishReason:  FinishReasonMalformedFunctionCall,
				FinishMessage: "Malformed function call: get_weather(",
			}},
		}

		err := response.MalformedOutputError()
		require.NotNil(t, err)
		assert.Equal(t, "malformed_function_call", *err.Type)
		assert.Contains(t, err.Error.Message, "get_weather(")
	})

	t.Run("OtherFinishReasonsPassThrough", func(t *testing.T) {
		for _, reason := range []FinishReason{
			FinishReasonStop,
			FinishReasonMaxTokens,
			FinishReasonSafety,
		} {
			response := &GenerateContentResponse{
				Candidates: []*Candidate{{FinishReason: reason}},
			}
			assert.Nil(t, response.MalformedOutputError(), reason)
		}
		assert.Nil(t, (&GenerateContentResponse{}).MalformedOutputError())
		assert.Nil(t, (*GenerateContentResponse)(nil).MalformedOutputError())
	})
}

// An empty successful download is the caller's input, not an unresolved URL: it must come back
// as a 400 naming the block.
func TestResolveChatAudioURLsEmptyDownloadIsBadRequest(t *testing.T) {
	fetches := stubAudioFetchBytes(t, nil)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, err := ResolveChatAudioURLs(ctx, chatAudioURLRequest("https://audio.example/empty.wav"))
	require.Error(t, err)
	require.True(t, providerUtils.IsInvalidRequestError(err), "want a 400-class error, got %v", err)
	require.Contains(t, err.Error(), "messages[0].content[0]")
	require.NotErrorIs(t, err, errUnresolvedAudioURL)
	require.Equal(t, int32(1), fetches.Load())
}

// TestRawBodyServiceTier pins that a key or alias service tier reaches a raw-body request (the
// /genai route sends the client's bytes as-is when Gemini is named explicitly): the attempt's tier
// is written as service_tier, default removes the field since an omitted tier is Standard, the
// camelCase spelling is replaced, and a request with no tier keeps its bytes.
func TestRawBodyServiceTier(t *testing.T) {
	rawCtx := func() *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		return ctx
	}
	priority, standard := schemas.BifrostServiceTierPriority, schemas.BifrostServiceTierDefault
	const plain = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	t.Run("helper", func(t *testing.T) {
		cases := []struct {
			name, body string
			tier       *schemas.BifrostServiceTier
			want       string // expected service_tier, "" for absent
		}{
			{"key tier written when the client sent none", plain, &priority, "priority"},
			{"key tier overrides the client tier", `{"service_tier":"flex","contents":[]}`, &priority, "priority"},
			{"default removes the field", `{"service_tier":"flex","contents":[]}`, &standard, ""},
			{"camelCase spelling is replaced", `{"serviceTier":"flex","contents":[]}`, &priority, "priority"},
		}
		for _, tc := range cases {
			out := setRawServiceTier(rawCtx(), []byte(tc.body), tc.tier)
			assert.Equal(t, tc.want, providerUtils.GetJSONField(out, "service_tier").String(), tc.name+": "+string(out))
			assert.False(t, providerUtils.JSONFieldExists(out, "serviceTier"), tc.name+": serviceTier must not remain: "+string(out))
		}
		for _, body := range []string{`{"serviceTier":"flex","contents":[]}`, plain} {
			assert.Equal(t, body, string(setRawServiceTier(rawCtx(), []byte(body), nil)), "no tier must keep the bytes")
		}
		same := `{"service_tier":"priority","contents":[]}`
		assert.Equal(t, same, string(setRawServiceTier(rawCtx(), []byte(same), &priority)), "a matching client tier must keep the bytes")
		typed := `{"contents":[]}`
		assert.Equal(t, typed, string(setRawServiceTier(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), []byte(typed), &priority)), "the typed path is left to the converter")
	})

	t.Run("every_chat_and_responses_route", func(t *testing.T) {
		var mu sync.Mutex
		var sent []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			sent = append(sent, string(raw))
			mu.Unlock()
			reply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"gemini-3.8-flash"}`
			if strings.Contains(r.URL.Path, ":streamGenerateContent") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+reply+"\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reply)
		}))
		defer server.Close()

		provider := NewGeminiProvider(&schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL + "/v1beta"}}, testNoopLogger{})
		key := schemas.Key{Value: schemas.SecretVar{Val: "test-key"}, Models: []string{"*"}}
		postHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			return result, err
		}
		chatReq := func() *schemas.BifrostChatRequest {
			return &schemas.BifrostChatRequest{Provider: schemas.Gemini, Model: "gemini-3.8-flash", RawRequestBody: []byte(plain), Params: &schemas.ChatParameters{ServiceTier: &priority}}
		}
		respReq := func() *schemas.BifrostResponsesRequest {
			return &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-3.8-flash", RawRequestBody: []byte(plain), Params: &schemas.ResponsesParameters{ServiceTier: &priority}}
		}
		drain := func(stream chan *schemas.BifrostStreamChunk, err *schemas.BifrostError) {
			require.Nil(t, err)
			for range stream {
			}
		}

		_, err := provider.ChatCompletion(rawCtx(), key, chatReq())
		require.Nil(t, err)
		drain(provider.ChatCompletionStream(rawCtx(), postHook, func(context.Context) {}, key, chatReq()))
		_, err = provider.Responses(rawCtx(), key, respReq())
		require.Nil(t, err)
		drain(provider.ResponsesStream(rawCtx(), postHook, func(context.Context) {}, key, respReq()))

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, sent, 4)
		for i, body := range sent {
			assert.Equal(t, "priority", providerUtils.GetJSONField([]byte(body), "service_tier").String(), "route %d: %s", i, body)
		}
	})
}

func TestBatchMessagesMayCarryInputAudio(t *testing.T) {
	audioURL := "https://audio.example/a.wav"
	cases := []struct {
		name     string
		messages interface{}
		want     bool
	}{
		{"nil", nil, false},
		{"decoded text only", []interface{}{
			map[string]interface{}{"role": "user", "content": "hi"},
			map[string]interface{}{"role": "user", "content": []interface{}{map[string]interface{}{"type": "text", "text": "input_audio"}}},
		}, false},
		{"decoded input_audio key", batchAudioBody(audioURL)["messages"], true},
		{"decoded input_audio type only", []interface{}{
			map[string]interface{}{"role": "user", "content": []interface{}{map[string]interface{}{"type": "input_audio"}}},
		}, true},
		{"typed text only", []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}}, false},
		{"typed audio", []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
			Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{URL: audioURL},
		}}}}}, true},
		{"unknown shape falls back", "raw", true},
		{"decoded with typed text message falls back", []interface{}{
			map[string]interface{}{"role": "user", "content": "hi"},
			schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		}, true},
		{"decoded with typed audio message", []interface{}{
			map[string]interface{}{"role": "user", "content": "hi"},
			schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{URL: audioURL},
			}}}},
		}, true},
		{"decoded with typed content value", []interface{}{
			map[string]interface{}{"role": "user", "content": &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, BatchMessagesMayCarryInputAudio(tc.messages))
		})
	}
}
