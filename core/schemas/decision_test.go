package schemas

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDecisionRequestJSON pins the normalized request's wire shape: every
// field under its own key, list-only details (an unnamed question, boolean
// choices, labelled levels) kept, and Typesafe-only ones (predicate criteria,
// structured instructions) carried as given.
func TestDecisionRequestJSON(t *testing.T) {
	body := `{
		"provider": "typesafe",
		"model": "jev-1.13.0",
		"input": "I was charged twice.",
		"questions": [
			{"type": "predicate", "instructions": {"goal": "judge"}, "criteria": {"true": "upset"}},
			{"type": "choice", "name": "refund", "instructions": "Refund?", "choices": [{"value": true, "description": "yes"}, {"value": false}]},
			{"type": "score", "name": "severity", "instructions": "Rate", "levels": [{"label": "Low"}, {"label": "High", "description": ["urgent", "blocked"]}]}
		],
		"safety_identifier": "user-1"
	}`
	var request BifrostDecisionRequest
	require.NoError(t, Unmarshal([]byte(body), &request))
	require.NotNil(t, request.Input.Text)
	require.Len(t, request.Questions, 3)
	assert.Nil(t, request.Questions[0].Name)
	assert.Equal(t, &DecisionCriteria{True: NewDecisionText("upset")}, request.Questions[0].Criteria)
	assert.Equal(t, map[string]any{"goal": "judge"}, request.Questions[0].Instructions.Structured)
	assert.True(t, *request.Questions[1].Choices[0].Value.Bool)
	assert.Equal(t, "High", request.Questions[2].Levels[1].Label)

	out, err := Marshal(request)
	require.NoError(t, err)
	assert.JSONEq(t, body, string(out))
}

// TestDecisionInputJSON pins each input form: a string is text, an array is
// messages, an object is structured input, and null is an empty input; any
// other value is rejected.
func TestDecisionInputJSON(t *testing.T) {
	var text, messages, structured, null DecisionInput
	require.NoError(t, Unmarshal([]byte(`"hello"`), &text))
	assert.Equal(t, "hello", *text.Text)

	require.NoError(t, Unmarshal([]byte(`[{"role":"user","content":"hi"}]`), &messages))
	require.Len(t, messages.Messages, 1)
	assert.Equal(t, "hi", *messages.Messages[0].Content.Text)

	require.NoError(t, Unmarshal([]byte(`{"ticket":{"id":42}}`), &structured))
	assert.Equal(t, map[string]interface{}{"ticket": map[string]interface{}{"id": float64(42)}}, structured.Structured)

	require.NoError(t, Unmarshal([]byte(`null`), &null))
	assert.True(t, null.IsEmpty())

	var number DecisionInput
	assert.Error(t, Unmarshal([]byte(`7`), &number))
	var notMessages DecisionInput
	assert.Error(t, Unmarshal([]byte(`["a","b"]`), &notMessages), "an array is always read as messages")

	for in, input := range map[string]DecisionInput{`"hello"`: text, `{"ticket":{"id":42}}`: structured, `null`: null} {
		out, err := Marshal(input)
		require.NoError(t, err)
		assert.JSONEq(t, in, string(out))
	}
	structuredArray, err := Marshal(DecisionInput{Structured: []any{map[string]any{"role": "user"}}})
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user"}]`, string(structuredArray))
}

// TestDecisionTextJSON pins the text forms: a string is text, an object or
// array is a structured value, null is none, and a number or boolean is
// rejected. Value hands each to a provider as a plain JSON value.
func TestDecisionTextJSON(t *testing.T) {
	var text, object, array, null DecisionText
	require.NoError(t, Unmarshal([]byte(`"Is it urgent?"`), &text))
	assert.Equal(t, "Is it urgent?", text.Value())
	require.NoError(t, Unmarshal([]byte(`{"goal":"judge"}`), &object))
	assert.Equal(t, map[string]interface{}{"goal": "judge"}, object.Value())
	require.NoError(t, Unmarshal([]byte(`["read","decide"]`), &array))
	assert.Equal(t, []interface{}{"read", "decide"}, array.Value())
	require.NoError(t, Unmarshal([]byte(`null`), &null))
	assert.Nil(t, null.Value())
	var nilText *DecisionText
	assert.Nil(t, nilText.Value())

	var number, boolean DecisionText
	assert.Error(t, Unmarshal([]byte(`7`), &number))
	assert.Error(t, Unmarshal([]byte(`true`), &boolean))

	for in, value := range map[string]DecisionText{`"Is it urgent?"`: text, `{"goal":"judge"}`: object, `["read","decide"]`: array} {
		out, err := Marshal(value)
		require.NoError(t, err)
		assert.JSONEq(t, in, string(out))
	}
	_, err := Marshal(DecisionText{Text: Ptr("a"), Structured: map[string]any{}})
	assert.Error(t, err, "text and a structured value together are ambiguous")
}

// TestDecisionCriteriaJSON pins a predicate's criteria: only the "true" and
// "false" outcomes, each optional, with a side sent as null kept apart from an
// absent one so it is forwarded as null.
func TestDecisionCriteriaJSON(t *testing.T) {
	var criteria DecisionCriteria
	require.NoError(t, Unmarshal([]byte(`{"true":"upset","false":{"meaning":"calm"}}`), &criteria))
	assert.Equal(t, "upset", criteria.True.Value())
	assert.Equal(t, map[string]interface{}{"meaning": "calm"}, criteria.False.Value())
	out, err := Marshal(DecisionCriteria{True: NewDecisionText("upset")})
	require.NoError(t, err)
	assert.JSONEq(t, `{"true":"upset"}`, string(out))

	var withNull DecisionCriteria
	require.NoError(t, Unmarshal([]byte(`{"true":"upset","false":null}`), &withNull))
	require.NotNil(t, withNull.False, "a side sent as null is not dropped")
	assert.Nil(t, withNull.False.Value())
	out, err = Marshal(withNull)
	require.NoError(t, err)
	assert.JSONEq(t, `{"true":"upset","false":null}`, string(out))

	var absent DecisionCriteria
	require.NoError(t, Unmarshal([]byte(`{"true":"upset"}`), &absent))
	assert.Nil(t, absent.False, "an absent side stays unset")

	assert.ErrorContains(t, Unmarshal([]byte(`{"true":7}`), &absent), `criteria "true"`)
}

// TestDecisionInputValidateAndImages pins that at most one input member may be
// set and that only an image part counts as an image.
func TestDecisionInputValidateAndImages(t *testing.T) {
	assert.NoError(t, DecisionInput{}.Validate())
	assert.NoError(t, DecisionInput{Structured: map[string]any{"a": 1}}.Validate())
	assert.Error(t, DecisionInput{Text: Ptr("a"), Structured: []any{"b"}}.Validate())
	_, err := Marshal(DecisionInput{Text: Ptr("a"), Messages: []DecisionInputMessage{}})
	assert.Error(t, err)

	withImage := DecisionInput{Messages: []DecisionInputMessage{{Role: "user", Content: DecisionInputContent{Parts: []DecisionInputPart{
		{Type: DecisionInputPartTypeText, Text: NewDecisionText("look")},
		{Type: DecisionInputPartTypeImage, ImageURL: Ptr("data:image/png;base64,AAAA")},
	}}}}}
	assert.Equal(t, DecisionInputPartTypeImage, withImage.NonTextPartType())
	var withAudio DecisionInput
	require.NoError(t, Unmarshal([]byte(`[{"role":"user","content":[{"type":"input_text","text":"listen"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]`), &withAudio))
	assert.Equal(t, "input_audio", withAudio.NonTextPartType(), "a part Bifrost does not model is not text either")
	var untyped DecisionInput
	require.NoError(t, Unmarshal([]byte(`[{"role":"user","content":[{"image_url":"data:image/png;base64,AAAA"}]}]`), &untyped))
	assert.Equal(t, "untyped", untyped.NonTextPartType(), "a part without a type is not text")
	assert.Empty(t, DecisionInput{Messages: []DecisionInputMessage{{Role: "user", Content: DecisionInputContent{Text: Ptr("hi")}}}}.NonTextPartType())
	assert.Empty(t, DecisionInput{Structured: []any{map[string]any{"type": "input_image"}}}.NonTextPartType())
}

// TestDecisionInputPartTextAndAssets pins that a part's text is a string, object,
// or array on the wire, and that only an image with an ID is an asset.
func TestDecisionInputPartTextAndAssets(t *testing.T) {
	var input DecisionInput
	body := `[{"role":"user","content":[{"type":"input_text","text":"plain"},{"type":"input_text","text":{"camera":"r-cam"}},{"type":"input_text","text":["a","b"]},{"type":"input_image","id":"r-cam","name":"door","data":"QUFBQQ=="},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]`
	require.NoError(t, Unmarshal([]byte(body), &input))
	parts := input.Messages[0].Content.Parts
	assert.Equal(t, "plain", parts[0].Text.Value())
	assert.Equal(t, map[string]any{"camera": "r-cam"}, parts[1].Text.Value())
	assert.Equal(t, []any{"a", "b"}, parts[2].Text.Value())
	assert.True(t, parts[3].IsAsset())
	assert.Equal(t, "door", *parts[3].Name)
	assert.Equal(t, []byte("AAAA"), parts[3].Data.File, "data is base64 on the wire")
	assert.False(t, parts[4].IsAsset(), "an image without an ID is inline evidence")
	assert.True(t, input.HasAssetParts())
	assert.False(t, DecisionInput{Messages: []DecisionInputMessage{{Role: "user", Content: DecisionInputContent{Parts: parts[4:]}}}}.HasAssetParts())

	out, err := Marshal(input)
	require.NoError(t, err)
	var again DecisionInput
	require.NoError(t, Unmarshal(out, &again))
	assert.Equal(t, input, again, "parts round-trip unchanged")
}

// TestDecisionInputMessagesKeepUnknownPartType pins that a message part of a
// type Bifrost does not model keeps its type, by which providers reject it.
// The payload is synthetic.
func TestDecisionInputMessagesKeepUnknownPartType(t *testing.T) {
	body := `[{"role":"user","content":[
		{"type":"input_text","text":"Inspect the product."},
		{"type":"input_audio","audio":{"data":"BBBB"}}
	]}]`
	var messages []DecisionInputMessage
	require.NoError(t, Unmarshal([]byte(body), &messages))
	assert.Equal(t, "input_audio", messages[0].Content.Parts[1].Type)
}

// TestDecisionInputMessagesKeepOpenAIFields pins that the fields of OpenAI's
// input messages survive decoding and re-encoding: the message's optional item
// type and an image part's detail level, for an HTTP(S) image URL as well as a
// data URL.
func TestDecisionInputMessagesKeepOpenAIFields(t *testing.T) {
	body := `[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"Compare the two photos."},
		{"type":"input_image","image_url":"https://example.com/front.png","detail":"high"},
		{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"low"}
	]}]`
	var messages []DecisionInputMessage
	require.NoError(t, Unmarshal([]byte(body), &messages))
	require.Len(t, messages, 1)
	assert.Equal(t, "message", *messages[0].Type)
	assert.Equal(t, "high", *messages[0].Content.Parts[1].Detail)
	out, err := Marshal(messages)
	require.NoError(t, err)
	assert.JSONEq(t, body, string(out))
}

// TestDecisionInputFileParts pins the input_file part: its bytes read from
// base64 data into the same field an asset's do, its url and mime_type are
// kept and written back. Images can also carry a MIME type. A bad data
// value fails with its reason.
func TestDecisionInputFileParts(t *testing.T) {
	body := `[{"role":"user","content":[
		{"type":"input_text","text":"Inspect the evidence.","url":"https://example.com/x","mime_type":"text/plain"},
		{"type":"input_image","image_url":"https://example.com/box.png","mime_type":"image/png"},
		{"type":"input_file","data":"JVBERi0xLjcK","mime_type":"application/pdf"},
		{"type":"input_file","url":"https://example.com/call.mp3","mime_type":"audio/mpeg"},
		{"type":"input_file","name":"clip","mime_type":"video/mp4","detail":"low"}
	]}]`
	var input DecisionInput
	require.NoError(t, Unmarshal([]byte(body), &input))
	parts := input.Messages[0].Content.Parts
	assert.Nil(t, parts[0].URL, "url belongs to input_file only")
	assert.Nil(t, parts[0].MimeType)
	assert.Equal(t, new("image/png"), parts[1].MimeType)
	assert.Equal(t, "%PDF-1.7\n", string(parts[2].Data.File), "data is base64 on the wire")
	assert.Equal(t, "application/pdf", *parts[2].MimeType)
	assert.Equal(t, "https://example.com/call.mp3", *parts[3].URL)
	assert.Equal(t, "clip", *parts[4].Name)
	assert.Equal(t, "low", *parts[4].Detail)
	textAndFile := DecisionInput{Messages: []DecisionInputMessage{{Role: "user", Content: DecisionInputContent{Parts: []DecisionInputPart{parts[0], parts[2]}}}}}
	assert.Equal(t, DecisionInputPartTypeFile, textAndFile.NonTextPartType(), "text-only providers reject a file by its type")

	out, err := Marshal(input.Messages[0].Content.Parts[2:4])
	require.NoError(t, err)
	assert.Equal(t, `[{"type":"input_file","data":"JVBERi0xLjcK","mime_type":"application/pdf"},{"type":"input_file","url":"https://example.com/call.mp3","mime_type":"audio/mpeg"}]`, string(out))

	var bad DecisionInput
	err = Unmarshal([]byte(`[{"role":"user","content":[{"type":"input_file","data":"data:application/pdf;base64,JVBERg==","mime_type":"application/pdf"}]}]`), &bad)
	assert.ErrorContains(t, err, "not a data URL", "the reason reaches the caller")
}

func TestDecisionMediaProcessing(t *testing.T) {
	var input DecisionInput
	require.NoError(t, Unmarshal([]byte(`[{"role":"user","content":[
		{"type":"input_text","text":"check","processing":{"type":"static"},"channels":2,"video_name":"clip"},
		{"type":"input_file","mime_type":"video/mp4","url":"https://example.org/clip","processing":"agentic"},
		{"type":"input_file","mime_type":"application/pdf","url":"https://example.org/form","processing":{"page_options":{"start_page":1}}}
	]}]`), &input))
	parts := input.Messages[0].Content.Parts
	require.Len(t, parts, 3)
	assert.Nil(t, parts[0].Processing)
	assert.Nil(t, parts[0].Channels)
	assert.Nil(t, parts[0].VideoName)
	require.NotNil(t, parts[1].Processing)
	assert.Equal(t, "agentic", parts[1].Processing.Type)
	require.NotNil(t, parts[2].Processing)
	assert.Equal(t, &DecisionPageOptions{StartPage: new(1)}, parts[2].Processing.PageOptions)
	raw, err := Marshal(input)
	require.NoError(t, err)
	var roundtrip DecisionInput
	require.NoError(t, Unmarshal(raw, &roundtrip))
	assert.Equal(t, input, roundtrip)
}

// TestDecisionInputPartValidateFile pins the input_file rules every provider
// that reads files shares: a media type that is not an image, and exactly one
// source of bytes.
func TestDecisionInputPartValidateFile(t *testing.T) {
	file := func(edit func(*DecisionInputPart)) DecisionInputPart {
		part := DecisionInputPart{Type: DecisionInputPartTypeFile, MimeType: Ptr("application/pdf"), Data: DecisionData{File: []byte("%PDF")}}
		edit(&part)
		return part
	}
	assert.NoError(t, file(func(*DecisionInputPart) {}).ValidateFile())
	assert.NoError(t, file(func(p *DecisionInputPart) { p.Data.File, p.URL = nil, Ptr("https://example.com/a.pdf") }).ValidateFile())
	assert.NoError(t, file(func(p *DecisionInputPart) { p.Name = Ptr("doc") }).ValidateFile(), "a multipart file part already moved into data")
	for name, tc := range map[string]struct {
		edit func(*DecisionInputPart)
		want string
	}{
		"no media type":    {func(p *DecisionInputPart) { p.MimeType = nil }, "requires mime_type"},
		"blank media type": {func(p *DecisionInputPart) { p.MimeType = Ptr(" ") }, "requires mime_type"},
		"image":            {func(p *DecisionInputPart) { p.MimeType = Ptr("Image/PNG") }, "send images as input_image"},
		"structured data":  {func(p *DecisionInputPart) { p.Data = DecisionData{Structured: map[string]any{}} }, "base64-encoded"},
		"data and url":     {func(p *DecisionInputPart) { p.URL = Ptr("https://example.com/a.pdf") }, "both data and url"},
		"nothing":          {func(p *DecisionInputPart) { p.Data.File = nil }, "requires data, url"},
		"empty data":       {func(p *DecisionInputPart) { p.Data.File = []byte{} }, "requires data, url"},
		"unattached name":  {func(p *DecisionInputPart) { p.Data.File, p.Name = nil, Ptr("doc") }, "needs a multipart request"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorContains(t, file(tc.edit).ValidateFile(), tc.want)
		})
	}
}

// TestDecisionInputWireUnchanged pins that messages and parts that existed
// before conversation items and JSON parts are written byte for byte as they
// were, so a request that already worked reaches every provider unchanged: a
// message's type, role, and content in that order, an image's detail, and a
// Typesafe asset's base64 data between its id and name.
func TestDecisionInputWireUnchanged(t *testing.T) {
	for _, body := range []string{
		`[{"role":"user","content":"I was charged twice."}]`,
		`[{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect the box."},{"type":"input_image","image_url":"https://example.com/box.png","detail":"high"},{"type":"input_image","id":"r-cam","data":"QUFBQQ==","name":"door"}]}]`,
	} {
		var input DecisionInput
		require.NoError(t, Unmarshal([]byte(body), &input))
		out, err := Marshal(input)
		require.NoError(t, err)
		assert.Equal(t, body, string(out))
	}
	built, err := Marshal(DecisionInputMessage{Role: "user", Content: DecisionInputContent{Text: Ptr("hi")}})
	require.NoError(t, err)
	assert.Equal(t, `{"role":"user","content":"hi"}`, string(built), "a message built in Go, as the routing plugin builds one")
}

// TestDecisionDataJSON pins a part's data, which two part types send under one
// key: a Typesafe asset's base64 file reads into File and is written back as
// the same base64, and an input_json object or array reads into Structured,
// keeps every number exactly (an ID above 2^53 is not rounded), and is written
// with sorted keys so the same value is always sent as the same bytes. Data of
// any other kind is rejected.
func TestDecisionDataJSON(t *testing.T) {
	for name, tc := range map[string]struct{ in, out, file string }{
		"asset file":       {in: `"QUFBQQ=="`, out: `"QUFBQQ=="`, file: "AAAA"},
		"object":           {in: `{"order":"A-1","charges":[49,49]}`, out: `{"charges":[49,49],"order":"A-1"}`},
		"array of objects": {in: `[{"sku":"B","qty":0},{"sku":"A","qty":2}]`, out: `[{"qty":0,"sku":"B"},{"qty":2,"sku":"A"}]`},
		"big integer":      {in: `{"order_id":12345678901234567890}`, out: `{"order_id":12345678901234567890}`},
	} {
		t.Run(name, func(t *testing.T) {
			var data DecisionData
			require.NoError(t, Unmarshal([]byte(tc.in), &data))
			assert.Equal(t, tc.file, string(data.File))
			assert.Equal(t, tc.file == "", data.Structured != nil)
			out, err := Marshal(data)
			require.NoError(t, err)
			assert.Equal(t, tc.out, string(out))
		})
	}

	var number DecisionData
	assert.Error(t, Unmarshal([]byte(`7`), &number))
	var dataURL DecisionData
	assert.ErrorContains(t, Unmarshal([]byte(`"data:application/pdf;base64,JVBERg=="`), &dataURL), "not a data URL", "the media type has a field of its own")
	_, err := Marshal(DecisionData{File: []byte("x"), Structured: map[string]any{}})
	assert.Error(t, err, "at most one member is set")
}

// TestDecisionQuestionNames pins the names map-shaped providers send questions
// under: a question's own name, or a generated one that avoids every real
// name, and an error for a repeated name.
func TestDecisionQuestionNames(t *testing.T) {
	names, err := DecisionQuestionNames([]DecisionQuestion{
		{Type: DecisionTypePredicate},
		{Type: DecisionTypePredicate, Name: Ptr("question_1")},
		{Type: DecisionTypePredicate, Name: Ptr("refund")},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"question_1_2", "question_1", "refund"}, names)

	_, err = DecisionQuestionNames([]DecisionQuestion{{Name: Ptr("q")}, {Name: Ptr("q")}})
	assert.ErrorContains(t, err, "used more than once")

	assert.Equal(t, []string{"question_1", "q", "question_3"},
		DecisionAnswerNames([]DecisionAnswer{{}, {Name: Ptr("q")}, {Name: Ptr("q")}}),
		"a repeated answer name is renamed rather than rejected")
}

// TestDecisionChoiceAndScalarKeys pins how choices and distribution values are
// keyed for providers that key them by name.
func TestDecisionChoiceAndScalarKeys(t *testing.T) {
	key, err := DecisionChoice{Value: DecisionScalar{Bool: Ptr(false)}}.Key()
	require.NoError(t, err)
	assert.Equal(t, "false", key)
	_, err = DecisionChoice{Value: DecisionScalar{Num: Ptr(1.0)}}.Key()
	assert.Error(t, err, "a choice value is a string or a boolean")

	number, ok := DecisionScalar{Num: Ptr(2.0)}.Key()
	assert.True(t, ok)
	assert.Equal(t, "2", number)
	_, ok = DecisionScalar{}.Key()
	assert.False(t, ok)
}

// TestDecisionAnswersKeepOrderAndVariants pins answer decoding: a boolean
// choice stays a boolean, and a refusal is a modelled answer with no value.
// The payloads are synthetic.
func TestDecisionAnswersKeepOrderAndVariants(t *testing.T) {
	body := `[
		{"type":"predicate","name":"damaged","probability":0.92},
		{"type":"choice","choice":true,"probabilities":[{"value":true,"probability":0.7},{"value":false,"probability":0.3}],"confidence":0.7},
		{"type":"score","name":"severity","score":1.1,"probabilities":[{"value":1,"label":"Workaround","probability":1}],"legend":{"1":"Workaround"},"answer_confidence":0.9},
		{"type":"refusal","name":"declined"}
	]`
	var answers []DecisionAnswer
	require.NoError(t, Unmarshal([]byte(body), &answers))
	require.Len(t, answers, 4)
	assert.Equal(t, 0.92, *answers[0].Probability)
	assert.True(t, *answers[1].Choice.Bool)
	assert.Nil(t, answers[1].Name)
	assert.Equal(t, "Workaround", *answers[2].Probabilities[0].Label)
	assert.Equal(t, DecisionTypeRefusal, answers[3].Type)
	assert.Nil(t, answers[3].Probability)
	assert.Nil(t, answers[3].Choice)

	out, err := Marshal(answers)
	require.NoError(t, err)
	assert.JSONEq(t, body, string(out))
}

// TestSupportsDecisions pins the decisions capability: a datasheet row decides
// in either direction, and with no row the name-based fallback serves OpenAI's
// decisions families (dated snapshots and the openai/ prefix included).
func TestSupportsDecisions(t *testing.T) {
	assert.True(t, DefaultSupportsDecisions("gpt-6-luna"))
	assert.True(t, DefaultSupportsDecisions("openai/gpt-6-luna-2026-09-01"))
	assert.False(t, DefaultSupportsDecisions("gpt-4o-mini"))

	yes, no := true, false
	SetCapabilityResolver(func(_ ModelProvider, model string) *ModelCapabilities {
		switch model {
		case "gpt-7-decider":
			return &ModelCapabilities{SupportsDecisions: &yes}
		case "gpt-6-luna":
			return &ModelCapabilities{SupportsDecisions: &no}
		}
		return nil
	})
	t.Cleanup(func() { SetCapabilityResolver(nil) })

	assert.True(t, ResolveModelCaps(OpenAI, "gpt-7-decider").SupportsDecisions(DefaultSupportsDecisions("gpt-7-decider")))
	assert.False(t, ResolveModelCaps(OpenAI, "gpt-6-luna").SupportsDecisions(DefaultSupportsDecisions("gpt-6-luna")))
	assert.True(t, ResolveModelCaps(OpenAI, "gpt-6-luna-2026-09-01").SupportsDecisions(DefaultSupportsDecisions("gpt-6-luna-2026-09-01")), "no row: the fallback decides")
}

// BenchmarkDecisionInputMessagesJSON measures decoding and encoding a typical
// message input (a user message with text and an image, and an assistant's
// reply), which every decision request with messages pays on the route and
// again on the provider's wire.
func BenchmarkDecisionInputMessagesJSON(b *testing.B) {
	data := []byte(`[
		{"role":"user","content":[{"type":"input_text","text":"Is the box in this photo damaged?"},{"type":"input_image","image_url":"https://example.com/box.png","detail":"high"}]},
		{"role":"assistant","content":"The corner looks dented."}
	]`)
	b.ReportAllocs()
	for b.Loop() {
		var input DecisionInput
		if err := Unmarshal(data, &input); err != nil {
			b.Fatal(err)
		}
		if _, err := Marshal(input); err != nil {
			b.Fatal(err)
		}
	}
}
