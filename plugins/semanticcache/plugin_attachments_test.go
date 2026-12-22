package semanticcache

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/vectorstore"
)

func chatBlock(blocks ...schemas.ChatContentBlock) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: blocks},
			}},
		},
	}
}

func responsesBlock(blocks ...schemas.ResponsesMessageContentBlock) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4o-mini",
			Input: []schemas.ResponsesMessage{{
				Role:    bifrost.Ptr(schemas.ResponsesInputMessageRoleUser),
				Type:    bifrost.Ptr(schemas.ResponsesMessageTypeMessage),
				Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks},
			}},
		},
	}
}

func chatText(text string) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: bifrost.Ptr(text)}
}

func chatImage(url string) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: url}}
}

func chatImageFileID(id string) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{FileID: bifrost.Ptr(id)}}
}

func chatImageDetail(url, detail string) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: url, Detail: bifrost.Ptr(detail)}}
}

func respImageDetail(url, detail string) schemas.ResponsesMessageContentBlock {
	block := respImage(bifrost.Ptr(url), nil)
	block.Detail = bifrost.Ptr(detail)
	return block
}

func withURL(url string, mutate func(*schemas.ResponsesMessageContentBlock)) schemas.ResponsesMessageContentBlock {
	block := respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr(url)}, nil)
	mutate(&block)
	return block
}

func chatFile(file schemas.ChatInputFile) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeFile, File: &file}
}

func chatFileData(data string) schemas.ChatContentBlock {
	return chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr(data), Filename: bifrost.Ptr("doc.pdf")})
}

func chatAudio(data, format string) schemas.ChatContentBlock {
	return schemas.ChatContentBlock{
		Type:       schemas.ChatContentBlockTypeInputAudio,
		InputAudio: &schemas.ChatInputAudio{Data: data, Format: bifrost.Ptr(format)},
	}
}

func respText(text string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: bifrost.Ptr(text)}
}

func respFile(file schemas.ResponsesInputMessageContentBlockFile, fileID *string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
		FileID:                                fileID,
		ResponsesInputMessageContentBlockFile: &file,
	}
}

func respFileData(data string) schemas.ResponsesMessageContentBlock {
	return respFile(schemas.ResponsesInputMessageContentBlockFile{FileData: bifrost.Ptr(data)}, nil)
}

func respFileID(id string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeFile, FileID: bifrost.Ptr(id)}
}

func respImage(url *string, fileID *string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:                                   schemas.ResponsesInputMessageContentBlockTypeImage,
		FileID:                                 fileID,
		ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{ImageURL: url},
	}
}

func respAudio(data, format string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:  schemas.ResponsesInputMessageContentBlockTypeAudio,
		Audio: &schemas.ResponsesInputMessageContentBlockAudio{Data: data, Format: format},
	}
}

func respAudioURL(url string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeAudio, AudioURL: bifrost.Ptr(url)}
}

func respAudioFileID(id string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeAudio, FileID: bifrost.Ptr(id)}
}

func withExecution(mode string) schemas.ResponsesMessageContentBlock {
	block := respVideo(bifrost.Ptr("file-aaa"), nil)
	block.Execution = bifrost.Ptr(mode)
	return block
}

func respVideo(fileID, videoID *string) schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:    schemas.ResponsesInputMessageContentBlockTypeVideoReference,
		FileID:  fileID,
		VideoID: videoID,
	}
}

func TestAttachmentsChangeCacheKey(t *testing.T) {
	plugin := &Plugin{config: &Config{}}
	big := strings.Repeat("QUFB", 2<<20)
	withFile := func(mutate func(*schemas.ChatContentBlock)) schemas.ChatContentBlock {
		block := chatFileData("QUFB")
		mutate(&block)
		return block
	}
	withMediaResolution := func(level string) schemas.ResponsesMessageContentBlock {
		block := respFileID("file-aaa")
		block.MediaResolution = &schemas.MediaResolution{Level: level}
		return block
	}

	tests := []struct {
		name string
		a, b *schemas.BifrostRequest
		same bool
	}{
		{"chat file_data differs", chatBlock(chatText("summarize this"), chatFileData("QUFB")), chatBlock(chatText("summarize this"), chatFileData("QkJC")), false},
		{"chat file_id differs", chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileID: bifrost.Ptr("file-aaa")})), chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileID: bifrost.Ptr("file-bbb")})), false},
		{"chat file_url differs", chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileURL: bifrost.Ptr("https://x/a.pdf")})), chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileURL: bifrost.Ptr("https://x/b.pdf")})), false},
		{"chat file_type differs", chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("QUFB"), FileType: bifrost.Ptr("application/pdf")})), chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("QUFB"), FileType: bifrost.Ptr("text/plain")})), false},
		{"chat file citations differ", chatBlock(chatText("summarize this"), chatFileData("QUFB")), chatBlock(chatText("summarize this"), withFile(func(b *schemas.ChatContentBlock) { b.Citations = &schemas.Citations{Enabled: bifrost.Ptr(true)} })), false},
		{"chat file same twice", chatBlock(chatText("summarize this"), chatFileData("QUFB")), chatBlock(chatText("summarize this"), chatFileData("QUFB")), true},
		{"chat file filename is not part of the key", chatBlock(chatText("summarize this"), chatFileData("QUFB")), chatBlock(chatText("summarize this"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("QUFB"), Filename: bifrost.Ptr("other.pdf")})), true},
		{"chat file cache_control is not part of the key", chatBlock(chatText("summarize this"), chatFileData("QUFB")), chatBlock(chatText("summarize this"), withFile(func(b *schemas.ChatContentBlock) { b.CacheControl = &schemas.CacheControl{Type: "ephemeral"} })), true},
		{"chat file_data and file_id are different fields", chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("X")})), chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileID: bifrost.Ptr("X")})), false},
		{"chat file fields do not run together", chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("ab"), FileID: bifrost.Ptr("c")})), chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("a"), FileID: bifrost.Ptr("bc")})), false},
		{"chat empty file block adds nothing", chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileData: bifrost.Ptr("")})), chatBlock(chatText("hi")), true},
		{"chat large file differs in the last byte", chatBlock(chatText("hi"), chatFileData(big)), chatBlock(chatText("hi"), chatFileData(big[:len(big)-1]+"C")), false},
		{"chat two files in a different order", chatBlock(chatText("hi"), chatFileData("QUFB"), chatFileData("QkJC")), chatBlock(chatText("hi"), chatFileData("QkJC"), chatFileData("QUFB")), false},
		{"chat two files, second differs", chatBlock(chatText("hi"), chatFileData("QUFB"), chatFileData("QkJC")), chatBlock(chatText("hi"), chatFileData("QUFB"), chatFileData("Q0ND")), false},
		{"chat image then file keeps both", chatBlock(chatText("hi"), chatImage("https://x/a.png"), chatFileData("QUFB")), chatBlock(chatText("hi"), chatImage("https://x/a.png"), chatFileData("QkJC")), false},
		{"chat input_audio data differs", chatBlock(chatText("transcribe"), chatAudio("AAAA", "wav")), chatBlock(chatText("transcribe"), chatAudio("BBBB", "wav")), false},
		{"chat input_audio format differs", chatBlock(chatText("transcribe"), chatAudio("AAAA", "wav")), chatBlock(chatText("transcribe"), chatAudio("AAAA", "mp3")), false},
		{"chat input_audio same twice", chatBlock(chatText("transcribe"), chatAudio("AAAA", "wav")), chatBlock(chatText("transcribe"), chatAudio("AAAA", "wav")), true},
		{"chat image file_id differs", chatBlock(chatText("hi"), chatImageFileID("file-aaa")), chatBlock(chatText("hi"), chatImageFileID("file-bbb")), false},
		{"chat image file_id same twice", chatBlock(chatText("hi"), chatImageFileID("file-aaa")), chatBlock(chatText("hi"), chatImageFileID("file-aaa")), true},
		{"chat image_url still differs", chatBlock(chatText("hi"), chatImage("https://x/a.png")), chatBlock(chatText("hi"), chatImage("https://x/b.png")), false},
		{"chat text holding the base64 string is not an attachment", chatBlock(chatText("hi")), chatBlock(chatText("hi"), chatText("QUFB")), true},

		{"responses input_file file_data differs", responsesBlock(respText("summarize this"), respFileData("QUFB")), responsesBlock(respText("summarize this"), respFileData("QkJC")), false},
		{"responses input_file file_id differs", responsesBlock(respText("summarize this"), respFileID("file-aaa")), responsesBlock(respText("summarize this"), respFileID("file-bbb")), false},
		{"responses input_file file_url differs", responsesBlock(respText("summarize this"), respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr("https://x/a.pdf")}, nil)), responsesBlock(respText("summarize this"), respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr("https://x/b.pdf")}, nil)), false},
		{"responses input_file same twice", responsesBlock(respText("summarize this"), respFileData("QUFB")), responsesBlock(respText("summarize this"), respFileData("QUFB")), true},
		{"responses input_file with a nil file struct does not panic", responsesBlock(respText("hi"), schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeFile}), responsesBlock(respText("hi")), true},
		{"responses input_image file_id differs", responsesBlock(respText("describe"), respImage(nil, bifrost.Ptr("file-aaa"))), responsesBlock(respText("describe"), respImage(nil, bifrost.Ptr("file-bbb"))), false},
		{"responses input_image url differs", responsesBlock(respText("describe"), respImage(bifrost.Ptr("https://x/a.png"), nil)), responsesBlock(respText("describe"), respImage(bifrost.Ptr("https://x/b.png"), nil)), false},
		{"responses media_resolution differs", responsesBlock(respText("hi"), withMediaResolution("MEDIA_RESOLUTION_LOW")), responsesBlock(respText("hi"), withMediaResolution("MEDIA_RESOLUTION_HIGH")), false},
		{"responses file_url with another media_resolution", responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "LOW"}
		})), responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), false},
		{"responses file_url with and without media_resolution", responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(*schemas.ResponsesMessageContentBlock) {})), responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), false},
		{"responses file_url with citations on and off", responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.Citations = &schemas.Citations{Enabled: bifrost.Ptr(true)}
		})), responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.Citations = &schemas.Citations{Enabled: bifrost.Ptr(false)}
		})), false},
		{"responses file_url with video_metadata differing", responsesBlock(respText("hi"), withURL("https://x/a.mp4", func(b *schemas.ResponsesMessageContentBlock) {
			b.VideoMetadata = &schemas.VideoMetadata{StartOffset: bifrost.Ptr("1s")}
		})), responsesBlock(respText("hi"), withURL("https://x/a.mp4", func(b *schemas.ResponsesMessageContentBlock) {
			b.VideoMetadata = &schemas.VideoMetadata{StartOffset: bifrost.Ptr("2s")}
		})), false},
		{"responses file_url with another url and the same qualifier", responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), responsesBlock(respText("hi"), withURL("https://x/b.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), false},
		{"responses image_url with another detail", responsesBlock(respText("hi"), respImageDetail("https://x/a.png", "low")), responsesBlock(respText("hi"), respImageDetail("https://x/a.png", "high")), false},
		{"responses image_url with detail and without", responsesBlock(respText("hi"), respImageDetail("https://x/a.png", "high")), responsesBlock(respText("hi"), respImage(bifrost.Ptr("https://x/a.png"), nil)), false},
		{"chat image_url with another detail", chatBlock(chatText("hi"), chatImageDetail("https://x/a.png", "low")), chatBlock(chatText("hi"), chatImageDetail("https://x/a.png", "high")), false},
		{"chat image_url with detail and without", chatBlock(chatText("hi"), chatImageDetail("https://x/a.png", "high")), chatBlock(chatText("hi"), chatImage("https://x/a.png")), false},
		{"chat image_url with an empty detail keeps its key", chatBlock(chatText("hi"), chatImageDetail("https://x/a.png", "")), chatBlock(chatText("hi"), chatImage("https://x/a.png")), true},
		{"responses input_audio data differs", responsesBlock(respText("transcribe"), respAudio("AAAA", "wav")), responsesBlock(respText("transcribe"), respAudio("BBBB", "wav")), false},
		{"responses input_audio audio_url differs", responsesBlock(respText("transcribe"), respAudioURL("data:audio/wav;base64,AAAA")), responsesBlock(respText("transcribe"), respAudioURL("data:audio/wav;base64,BBBB")), false},
		{"responses input_audio file_id differs", responsesBlock(respText("transcribe"), respAudioFileID("file-aaa")), responsesBlock(respText("transcribe"), respAudioFileID("file-bbb")), false},
		{"responses video file_id differs", responsesBlock(respText("watch"), respVideo(bifrost.Ptr("file-aaa"), nil)), responsesBlock(respText("watch"), respVideo(bifrost.Ptr("file-bbb"), nil)), false},
		{"responses video execution differs", responsesBlock(respText("watch"), withExecution("server")), responsesBlock(respText("watch"), withExecution("client")), false},
		{"responses video video_id differs", responsesBlock(respText("watch"), respVideo(nil, bifrost.Ptr("vid-aaa"))), responsesBlock(respText("watch"), respVideo(nil, bifrost.Ptr("vid-bbb"))), false},
		{"responses two files in a different order", responsesBlock(respText("hi"), respFileData("QUFB"), respFileData("QkJC")), responsesBlock(respText("hi"), respFileData("QkJC"), respFileData("QUFB")), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := paramsHashFor(t, plugin, tc.a) == paramsHashFor(t, plugin, tc.b)
			if got != tc.same {
				t.Fatalf("same params hash = %v, want %v", got, tc.same)
			}
		})
	}
}

func TestImageURLAttachmentsKeepTheirKey(t *testing.T) {
	plugin := &Plugin{config: &Config{}}
	chat := chatBlock(chatText("hi"), chatImage("https://x/a.png"))
	if got := plugin.extractAttachmentsForCaching(nil, chat); len(got) != 1 || got[0] != "https://x/a.png" {
		t.Fatalf("chat image attachments = %q, want the raw URL only", got)
	}
	responses := responsesBlock(respText("hi"), respImage(bifrost.Ptr("https://x/a.png"), nil), respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr("https://x/a.pdf")}, nil))
	got := plugin.extractAttachmentsForCaching(nil, responses)
	if len(got) != 2 || got[0] != "https://x/a.png" || got[1] != "https://x/a.pdf" {
		t.Fatalf("responses url attachments = %q, want both raw URLs in order", got)
	}
}

func TestAttachmentsRespectExcludeSystemPrompt(t *testing.T) {
	plugin := &Plugin{config: &Config{ExcludeSystemPrompt: bifrost.Ptr(true)}}
	build := func(system string) *schemas.BifrostRequest {
		req := chatBlock(chatText("hi"))
		req.ChatRequest.Input = append([]schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleSystem,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{chatFileData(system)}},
		}}, req.ChatRequest.Input...)
		return req
	}
	if paramsHashFor(t, plugin, build("QUFB")) != paramsHashFor(t, plugin, build("QkJC")) {
		t.Fatal("a file in an excluded system message changed the key")
	}
}

func TestAttachmentInEarlierTurnChangesCacheKey(t *testing.T) {
	plugin := &Plugin{config: &Config{}}
	build := func(data, newest string) *schemas.BifrostRequest {
		req := chatBlock(chatText("summarize this"), chatFileData(data))
		req.ChatRequest.Input = append(req.ChatRequest.Input,
			schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr("a summary")}},
			schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr(newest)}},
		)
		return req
	}
	if paramsHashFor(t, plugin, build("QUFB", "and the title?")) == paramsHashFor(t, plugin, build("QkJC", "and the title?")) {
		t.Fatal("a different file in an earlier turn shares the key")
	}
	if paramsHashFor(t, plugin, build("QUFB", "and the title?")) != paramsHashFor(t, plugin, build("QUFB", "what is the title?")) {
		t.Fatal("rewording only the newest message must keep the key, so it can still match by meaning")
	}
}

func newAttachmentTestPlugin(t *testing.T, namespace string, semantic bool) *Plugin {
	t.Helper()
	store, err := vectorstore.NewVectorStore(context.Background(), &vectorstore.Config{
		Enabled: true,
		Type:    vectorstore.VectorStoreTypeChromem,
		Config:  vectorstore.ChromemConfig{},
	}, bifrost.NewNoOpLogger())
	if err != nil {
		t.Fatalf("failed to create chromem store: %v", err)
	}
	plugin := newTestPlugin(t, store)
	plugin.config.Dimension = 3
	plugin.config.TTL = 5 * time.Minute
	plugin.config.VectorStoreNamespace = namespace
	if !semantic {
		plugin.config.Provider = ""
		plugin.config.EmbeddingModel = ""
		plugin.config.Dimension = 1
	}
	if err := store.CreateNamespace(context.Background(), namespace, plugin.config.Dimension, nil); err != nil {
		t.Fatalf("CreateNamespace failed: %v", err)
	}
	// Every request embeds to the same vector, so semantic search scores any two requests at 1.0.
	plugin.SetEmbeddingRequestExecutor(func(_ *schemas.BifrostContext, _ *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
		return &schemas.BifrostEmbeddingResponse{
			Data: []schemas.EmbeddingData{{Embedding: schemas.EmbeddingStruct{EmbeddingArray: []float64{1, 0, 0}}}},
		}, nil
	})
	return plugin
}

func attachmentChatResponse(text string) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Object: "chat.completion",
		Model:  "gpt-4o-mini",
		Choices: []schemas.BifrostResponseChoice{{
			Index: 0,
			ChatNonStreamResponseChoice: &schemas.ChatNonStreamResponseChoice{
				Message: &schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant, Content: &schemas.ChatMessageContent{ContentStr: bifrost.Ptr(text)}},
			},
		}},
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o-mini"},
	}}
}

// servedAnswer sends req through the hooks and returns the cached answer it was served, or "" on a miss.
// On a miss it stores answer as the response, as the upstream provider's reply would be.
func servedAnswer(t *testing.T, plugin *Plugin, req *schemas.BifrostRequest, answer string) string {
	t.Helper()
	ctx := scopedTestContext(t, "attachments")
	_, sc, err := plugin.PreLLMHook(ctx, req)
	if err != nil {
		t.Fatalf("PreLLMHook failed: %v", err)
	}
	if sc != nil && sc.Response != nil && sc.Response.ChatResponse != nil {
		return *sc.Response.ChatResponse.Choices[0].ChatNonStreamResponseChoice.Message.Content.ContentStr
	}
	if _, _, err := plugin.PostLLMHook(ctx, attachmentChatResponse(answer), nil); err != nil {
		t.Fatalf("PostLLMHook failed: %v", err)
	}
	plugin.WaitForPendingOperations()
	return ""
}

func TestCacheDoesNotServeAnswerForAnotherAttachment(t *testing.T) {
	modes := []struct {
		name     string
		semantic bool
	}{
		{"semantic", true},
		{"direct only", false},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			plugin := newAttachmentTestPlugin(t, "AttachmentKey"+strings.ReplaceAll(mode.name, " ", ""), mode.semantic)
			docA := chatBlock(chatText("Summarize this document"), chatFileData("JVBERi1BQUFB"))
			docB := chatBlock(chatText("Summarize this document"), chatFileData("JVBERi1CQkJC"))

			if got := servedAnswer(t, plugin, docA, "summary of document A"); got != "" {
				t.Fatalf("first request was served %q, want a miss", got)
			}
			if got := servedAnswer(t, plugin, docB, "summary of document B"); got != "" {
				t.Fatalf("a different PDF with the same text was served %q, want a miss", got)
			}
			if got := servedAnswer(t, plugin, docA, ""); got != "summary of document A" {
				t.Fatalf("the same PDF was served %q, want its own summary", got)
			}
			if got := servedAnswer(t, plugin, docB, ""); got != "summary of document B" {
				t.Fatalf("the second PDF was served %q, want its own summary", got)
			}
		})
	}
}

func TestMediaTheKeyCannotSeeIsServedOnlyExactRepeats(t *testing.T) {
	plugin := &Plugin{config: &Config{}}
	tests := []struct {
		name string
		req  *schemas.BifrostRequest
		want bool
	}{
		{"chat text only", chatBlock(chatText("hi")), false},
		{"chat file with data", chatBlock(chatText("hi"), chatFileData("QUFB")), false},
		{"chat file with only a name", chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{Filename: bifrost.Ptr("doc.pdf")})), true},
		{"chat file with only a type", chatBlock(chatText("hi"), chatFile(schemas.ChatInputFile{FileType: bifrost.Ptr("application/pdf")})), true},
		{"chat file block with no file", chatBlock(chatText("hi"), schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeFile}), true},
		{"chat audio with data", chatBlock(chatText("hi"), chatAudio("AAAA", "wav")), false},
		{"chat audio with no data", chatBlock(chatText("hi"), chatAudio("", "wav")), true},
		{"chat image with a url", chatBlock(chatText("hi"), chatImage("https://x/a.png")), false},
		{"chat image with a file id", chatBlock(chatText("hi"), chatImageFileID("file-aaa")), false},
		{"chat image with nothing", chatBlock(chatText("hi"), chatImage("")), true},
		{"responses text only", responsesBlock(respText("hi")), false},
		{"responses file with data", responsesBlock(respText("hi"), respFileData("QUFB")), false},
		{"responses file with a url", responsesBlock(respText("hi"), respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr("https://x/a.pdf")}, nil)), false},
		{"responses file with only a type", responsesBlock(respText("hi"), respFile(schemas.ResponsesInputMessageContentBlockFile{FileType: bifrost.Ptr("application/pdf")}, nil)), true},
		{"responses file block with no file", responsesBlock(respText("hi"), schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesInputMessageContentBlockTypeFile}), true},
		{"responses file with an empty url", responsesBlock(respText("hi"), respFile(schemas.ResponsesInputMessageContentBlockFile{FileURL: bifrost.Ptr("")}, nil)), true},
		{"responses image with an empty url", responsesBlock(respText("hi"), respImage(bifrost.Ptr(""), nil)), true},
		{"responses file with an empty url and a media_resolution", responsesBlock(respText("hi"), withURL("", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), true},
		{"responses file_url with a media_resolution", responsesBlock(respText("hi"), withURL("https://x/a.pdf", func(b *schemas.ResponsesMessageContentBlock) {
			b.MediaResolution = &schemas.MediaResolution{Level: "HIGH"}
		})), false},
		{"chat image with an empty url and a detail", chatBlock(chatText("hi"), chatImageDetail("", "high")), true},
		{"responses image with a file id", responsesBlock(respText("hi"), respImage(nil, bifrost.Ptr("file-aaa"))), false},
		{"responses audio with data", responsesBlock(respText("hi"), respAudio("AAAA", "wav")), false},
		{"responses video with a video id", responsesBlock(respText("hi"), respVideo(nil, bifrost.Ptr("vid-aaa"))), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := plugin.hasUnkeyedMedia(nil, tc.req); got != tc.want {
				t.Fatalf("hasUnkeyedMedia = %v, want %v", got, tc.want)
			}
		})
	}
}

// A file block the key cannot read (here one that differs only in a field the key leaves out) must not
// be matched by meaning: the embedded text is the same, so a semantic search would serve the first answer.
func TestCacheDoesNotMatchByMeaningWhenMediaIsNotKeyed(t *testing.T) {
	plugin := newAttachmentTestPlugin(t, "AttachmentUnkeyed", true)
	named := func(name string) *schemas.BifrostRequest {
		return chatBlock(chatText("Summarize this document"), chatFile(schemas.ChatInputFile{Filename: bifrost.Ptr(name)}))
	}
	if got := servedAnswer(t, plugin, named("a.pdf"), "first"); got != "" {
		t.Fatalf("first request was served %q, want a miss", got)
	}
	if got := servedAnswer(t, plugin, named("b.pdf"), "second"); got != "" {
		t.Fatalf("a request with different unkeyed media was served %q, want a miss", got)
	}
	if got := servedAnswer(t, plugin, named("a.pdf"), ""); got != "first" {
		t.Fatalf("the exact repeat was served %q, want a direct hit", got)
	}
}

// hasUnreadFields is how a field this build cannot name, such as the file_content that newer core
// versions add to a file block, sends its block to exact matching. A stand-in struct plays that field.
func TestHasUnreadFields(t *testing.T) {
	type fileWithContent struct {
		FileURL     *string         `json:"file_url,omitempty"`
		FileContent json.RawMessage `json:"file_content,omitempty"`
	}
	if hasUnreadFields(fileWithContent{}) {
		t.Fatal("an empty struct has no unread field")
	}
	if !hasUnreadFields(fileWithContent{FileContent: json.RawMessage(`"custom text"`)}) {
		t.Fatal("a populated field the key does not read must be reported")
	}
	if !hasUnreadFields(fileWithContent{FileURL: bifrost.Ptr("https://x/a.pdf"), FileContent: json.RawMessage(`["a"]`)}) {
		t.Fatal("a populated field next to a shared file_url must still be reported")
	}
}
