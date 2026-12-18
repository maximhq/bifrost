package gemini

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression tests for the Vertex "empty mimeType parameter in fileData" 400.
//
// The harness sent BYTE-IDENTICAL bodies to gemini/gemini-2.5-flash and vertex/gemini-2.5-flash -
// a PDF referenced by URL through the /openai dialect - and only vertex failed:
//
//	"Unable to submit request because it has an empty mimeType parameter in fileData."
//
// Bifrost synthesises the fileData part itself here, and left mimeType unset because the OpenAI
// dialect carries no explicit file type. The Gemini API infers it; Vertex refuses to.
//
// The fix reads the type the URI already states, and ONLY that. It is deliberately not a default:
// filedata_mime_test.go pins an earlier bug where Bifrost stamped every typeless fileData as
// application/pdf, which then propagated upstream as a lie about the content. An extensionless URI
// (the Files API form, https://.../v1beta/files/abc) still yields no mimeType, which is what that
// test asserts and what these tests re-check from the other direction.

func TestMimeTypeFromURI_DerivesOnlyFromAKnownExtension(t *testing.T) {
	cases := []struct {
		uri  string
		want string
		why  string
	}{
		{"https://www.berkshirehathaway.com/letters/2024ltr.pdf", "application/pdf", "the failing harness row"},
		{"https://example.com/a/b/report.PDF", "application/pdf", "extension match is case-insensitive"},
		{"https://example.com/img.png", "image/png", ""},
		{"https://example.com/img.jpg", "image/jpeg", ""},
		{"https://example.com/clip.mp3", "audio/mpeg", ""},
		{"gs://bucket/audio/clip.m4a", "audio/m4a", "Vertex lists audio/m4a as a supported audio type"},
		{"https://example.com/data.csv", "text/csv", "no charset parameter on the wire"},
		{"https://example.com/notes.txt", "text/plain", ""},
		{"https://example.com/movie.mp4", "video/mp4", ""},
		{"https://example.com/report.pdf?sig=abc&x=1", "application/pdf", "a query string must not defeat the match"},
		{"https://example.com/report.pdf#page=2", "application/pdf", "nor a fragment"},

		// Everything below must stay empty: guessing here is the bug this fix must not reintroduce.
		{"https://generativelanguage.googleapis.com/v1beta/files/abc", "", "Files API URI has no extension"},
		{"https://example.com/download", "", "no extension at all"},
		{"https://example.com/archive.xyz", "", "unknown extension is not a licence to guess"},
		{"gs://bucket/object", "", "GCS URI without an extension"},
		{"", "", "empty URI"},
		{"https://example.com/v1.2/files/abc", "", "a dot in a path segment is not an extension"},
	}

	for _, c := range cases {
		got := mimeTypeFromURI(c.uri)
		assert.Equal(t, c.want, got, "uri=%q %s", c.uri, c.why)
	}
}

// The chat-completions synthesis site (utils.go) - the /openai/v1/chat/completions -> vertex path.
func TestConvertBifrostMessagesToGemini_DerivesFileMimeFromURL(t *testing.T) {
	pdf := "https://www.berkshirehathaway.com/letters/2024ltr.pdf"
	msgs := []schemas.ChatMessage{{
		Role: schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{
			ContentBlocks: []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeFile,
				File: &schemas.ChatInputFile{FileURL: &pdf},
			}},
		},
	}}

	contents, _, err := convertBifrostMessagesToGemini(msgs)
	require.NoError(t, err)
	require.NotEmpty(t, contents)
	require.NotEmpty(t, contents[0].Parts)
	require.NotNil(t, contents[0].Parts[0].FileData)
	assert.Equal(t, "application/pdf", contents[0].Parts[0].FileData.MIMEType,
		"a .pdf URL must reach Vertex with its mimeType set")
	assert.Equal(t, pdf, contents[0].Parts[0].FileData.FileURI)
}

// An explicit FileType from the caller always wins over anything derived from the URI.
func TestConvertBifrostMessagesToGemini_CallerFileTypeWins(t *testing.T) {
	pdf := "https://example.com/report.pdf"
	declared := "application/x-custom"
	msgs := []schemas.ChatMessage{{
		Role: schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{
			ContentBlocks: []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeFile,
				File: &schemas.ChatInputFile{FileURL: &pdf, FileType: &declared},
			}},
		},
	}}

	contents, _, err := convertBifrostMessagesToGemini(msgs)
	require.NoError(t, err)
	require.NotEmpty(t, contents)
	require.NotNil(t, contents[0].Parts[0].FileData)
	assert.Equal(t, declared, contents[0].Parts[0].FileData.MIMEType)
}

// The responses synthesis site (responses.go) - the /openai/v1/responses -> vertex path.
func TestConvertContentBlockToGeminiPart_DerivesFileMimeFromURL(t *testing.T) {
	pdf := "https://www.berkshirehathaway.com/letters/2024ltr.pdf"
	part, err := convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesInputMessageContentBlockTypeFile,
		ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
			FileURL: &pdf,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, part.FileData)
	assert.Equal(t, "application/pdf", part.FileData.MIMEType)
}

// The extensionless Files API URI must still produce no mimeType, which is the invariant
// filedata_mime_test.go exists to protect.
func TestConvertContentBlockToGeminiPart_StillOmitsMimeForExtensionlessURI(t *testing.T) {
	part, err := convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesInputMessageContentBlockTypeFile,
		ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{
			FileURL: sptr(testFileURI),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, part.FileData)
	assert.Empty(t, part.FileData.MIMEType, "no extension means no guess")
}

// YouTube is the one host-based type: Gemini reads the video itself, and Vertex rejects a typeless
// fileData ("empty mimeType parameter in fileData"). video/mp4 is what LiteLLM sends and what both
// backends accept; every other extensionless URI still gets no guess.
func TestMimeTypeFromURI_YouTubeURLIsVideo(t *testing.T) {
	cases := []struct {
		uri  string
		want string
		why  string
	}{
		{"https://www.youtube.com/watch?v=jNQXAC9IVRw", "video/mp4", "the reported request"},
		{"https://youtube.com/watch?v=abc", "video/mp4", ""},
		{"https://m.youtube.com/watch?v=abc", "video/mp4", ""},
		{"https://youtu.be/abc", "video/mp4", ""},
		{"https://www.youtube.com/shorts/abc", "video/mp4", ""},
		{"https://WWW.YouTube.com/watch?v=abc", "video/mp4", "host match ignores case"},
		{"https://www.youtube.com:443/watch?v=abc", "video/mp4", "a port is not part of the host"},
		{"https://user@youtu.be/abc", "video/mp4", "nor is userinfo"},
		{"https://youtube.com@example.com/watch?v=abc", "", "userinfo naming YouTube does not make the host YouTube"},
		{"youtube.com/watch?v=abc", "", "no scheme, so no host"},
		{"https://youtube.com.example.com/watch?v=abc", "", "a lookalike host is not YouTube"},
		{"https://example.com/youtube.com/watch?v=abc", "", "YouTube in the path is not YouTube"},
		{"https://i.ytimg.com/vi/abc/hqdefault", "", "the thumbnail host serves images, not videos"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, mimeTypeFromURI(c.uri), "uri=%q %s", c.uri, c.why)
	}
	// Vertex forwards every host in this list instead of fetching it, so each one must get a type.
	for host := range youTubeHosts {
		assert.Equal(t, "video/mp4", mimeTypeFromURI("https://"+host+"/watch?v=abc"), "host=%q", host)
	}
}

// The YouTube check runs on every untyped URL with no known extension, Files API links included,
// so it must not allocate.
func TestMimeTypeFromURI_ExtensionlessURIDoesNotAllocate(t *testing.T) {
	for _, uri := range []string{"https://generativelanguage.googleapis.com/v1beta/files/abc", "https://www.youtube.com/watch?v=abc"} {
		if allocs := testing.AllocsPerRun(100, func() { _ = mimeTypeFromURI(uri) }); allocs != 0 {
			t.Errorf("mimeTypeFromURI(%q) allocates %.0f times, want 0", uri, allocs)
		}
	}
}

// Every converter that builds a Gemini fileData from a URL: a YouTube link sent without a type
// must reach Vertex as video/mp4, and a type the caller set still wins.
func TestYouTubeURLWithoutTypeReachesGeminiAsVideo(t *testing.T) {
	youtube := "https://www.youtube.com/watch?v=jNQXAC9IVRw"

	t.Run("chat file block", func(t *testing.T) {
		contents, _, err := convertBifrostMessagesToGemini([]schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
				Type: schemas.ChatContentBlockTypeFile,
				File: &schemas.ChatInputFile{FileURL: &youtube},
			}}},
		}})
		require.NoError(t, err)
		require.NotEmpty(t, contents)
		require.NotNil(t, contents[0].Parts[0].FileData)
		assert.Equal(t, "video/mp4", contents[0].Parts[0].FileData.MIMEType)
	})

	t.Run("responses input_file", func(t *testing.T) {
		part, err := convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
			Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
			ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &youtube},
		})
		require.NoError(t, err)
		require.NotNil(t, part.FileData)
		assert.Equal(t, "video/mp4", part.FileData.MIMEType)
	})

	t.Run("responses input_file keeps the caller's type", func(t *testing.T) {
		declared := "video/webm"
		part, err := convertContentBlockToGeminiPart(schemas.ResponsesMessageContentBlock{
			Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
			ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &youtube, FileType: &declared},
		})
		require.NoError(t, err)
		require.NotNil(t, part.FileData)
		assert.Equal(t, declared, part.FileData.MIMEType)
	})

	t.Run("interactions input_file", func(t *testing.T) {
		item, err := toGeminiInteractionsFile(schemas.ResponsesMessageContentBlock{
			Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
			ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{FileURL: &youtube},
		})
		require.NoError(t, err)
		assert.Equal(t, GeminiContentTypeVideo, item.Type, "a YouTube link is a video, not a PDF document")
		require.NotNil(t, item.MimeType)
		assert.Equal(t, "video/mp4", *item.MimeType)
	})
}

// BenchmarkMimeTypeFromURI covers a known extension (the unchanged path), an extensionless URI
// (now one url.Parse to rule out YouTube), and a YouTube URL.
func BenchmarkMimeTypeFromURI(b *testing.B) {
	for _, c := range []struct{ name, uri string }{
		{"pdf_extension", "https://example.com/letters/2024ltr.pdf?sig=abc"},
		{"files_api_no_extension", "https://generativelanguage.googleapis.com/v1beta/files/abc"},
		{"youtube", "https://www.youtube.com/watch?v=jNQXAC9IVRw"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = mimeTypeFromURI(c.uri)
			}
		})
	}
}
