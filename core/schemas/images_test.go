package schemas

import "testing"

// An image source arrives either as the object form or as a bare string, so images: ["https://..."]
// reads the way input_images does on /v1/images/generations.
func TestImageInputUnmarshalJSON(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantURL string
		wantImg string
		wantErr bool
	}{
		{name: "bare string url", body: `"https://example.com/teapot.jpg"`, wantURL: "https://example.com/teapot.jpg"},
		{name: "bare string data uri", body: `"data:image/png;base64,aGVsbG8="`, wantURL: "data:image/png;base64,aGVsbG8="},
		{name: "object url", body: `{"url":"https://example.com/teapot.jpg"}`, wantURL: "https://example.com/teapot.jpg"},
		{name: "object image_url (OpenAI JSON edit shape)", body: `{"image_url":"https://example.com/teapot.jpg"}`, wantURL: "https://example.com/teapot.jpg"},
		{name: "object base64 bytes", body: `{"image":"aGVsbG8="}`, wantImg: "hello"},
		{name: "null clears both arms", body: `null`},
		{name: "number is neither form", body: `42`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got ImageInput
			err := Unmarshal([]byte(tc.body), &got)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.URL != tc.wantURL {
				t.Fatalf("url = %q, want %q", got.URL, tc.wantURL)
			}
			if string(got.Image) != tc.wantImg {
				t.Fatalf("image = %q, want %q", got.Image, tc.wantImg)
			}
		})
	}
}

// The two forms mix freely inside one images array, and decoding into a reused value must not
// leave the other arm populated.
func TestImageEditInputUnmarshalMixedImageForms(t *testing.T) {
	var input ImageEditInput
	if err := Unmarshal([]byte(
		`{"prompt":"blue","images":["https://example.com/a.jpg",{"image":"aGVsbG8="},{"url":"https://example.com/b.jpg"}]}`,
	), &input); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(input.Images) != 3 {
		t.Fatalf("images = %+v, want 3 entries", input.Images)
	}
	if input.Images[0].URL != "https://example.com/a.jpg" || input.Images[0].Image != nil {
		t.Fatalf("string form = %+v", input.Images[0])
	}
	if string(input.Images[1].Image) != "hello" || input.Images[1].URL != "" {
		t.Fatalf("bytes form = %+v", input.Images[1])
	}
	if input.Images[2].URL != "https://example.com/b.jpg" {
		t.Fatalf("object url form = %+v", input.Images[2])
	}

	// A second decode into the same value replaces both arms rather than merging them.
	reused := &input.Images[1]
	if err := Unmarshal([]byte(`"https://example.com/c.jpg"`), reused); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reused.URL != "https://example.com/c.jpg" || reused.Image != nil {
		t.Fatalf("reused decode = %+v, want only the url arm set", reused)
	}
}

// Marshalling stays on the object form; the string form is an input convenience only, so logged
// and replayed requests keep one shape.
func TestImageInputMarshalsObjectForm(t *testing.T) {
	out, err := Marshal(ImageInput{URL: "https://example.com/teapot.jpg"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(out) != `{"image":null,"url":"https://example.com/teapot.jpg"}` {
		t.Fatalf("marshalled = %s", out)
	}
}

// Image edit requests carry aspect_ratio too, so edit responses backfill it like generation responses.
func TestImageEditBackfillsAspectRatio(t *testing.T) {
	req := &BifrostRequest{ImageEditRequest: &BifrostImageEditRequest{
		Input:  &ImageEditInput{Images: []ImageInput{{Image: []byte("png")}}},
		Params: &ImageEditParameters{AspectRatio: new("3:2")},
	}}

	resp := &BifrostImageGenerationResponse{}
	resp.BackfillParams(req)
	if resp.ImageGenerationResponseParameters == nil || resp.ImageGenerationResponseParameters.AspectRatio != "3:2" {
		t.Fatalf("response params = %+v, want aspect_ratio 3:2", resp.ImageGenerationResponseParameters)
	}

	streamResp := &BifrostImageGenerationStreamResponse{}
	streamResp.BackfillParams(req)
	if streamResp.AspectRatio != "3:2" {
		t.Fatalf("stream aspect_ratio = %q, want 3:2", streamResp.AspectRatio)
	}
}

func TestImageDataEncryptedEditStateJSON(t *testing.T) {
	const state = "opaque+state/with=chars:123"
	raw := `{"created":1,"data":[{"b64_json":"aGk=","encrypted_edit_state":"` + state + `","index":0},{"b64_json":"bG8=","index":1}]}`
	var resp BifrostImageGenerationResponse
	if err := Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("data len = %d, want 2", len(resp.Data))
	}
	if resp.Data[0].EncryptedEditState != state {
		t.Fatalf("data[0].encrypted_edit_state = %q, want %q", resp.Data[0].EncryptedEditState, state)
	}
	if resp.Data[1].EncryptedEditState != "" {
		t.Fatalf("data[1].encrypted_edit_state = %q, want empty", resp.Data[1].EncryptedEditState)
	}

	out, err := Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decoded struct {
		Data []map[string]any `json:"data"`
	}
	if err := Unmarshal(out, &decoded); err != nil {
		t.Fatalf("unmarshal round-trip: %v", err)
	}
	if decoded.Data[0]["encrypted_edit_state"] != state {
		t.Fatalf("round-trip data[0].encrypted_edit_state = %#v, want %q", decoded.Data[0]["encrypted_edit_state"], state)
	}
	if _, exists := decoded.Data[1]["encrypted_edit_state"]; exists {
		t.Fatalf("empty encrypted_edit_state should be omitted: %#v", decoded.Data[1])
	}
}

func TestImageEditParametersEncryptedEditStateJSON(t *testing.T) {
	const state = "opaque+state/with=chars:456"
	var params ImageEditParameters
	if err := Unmarshal([]byte(`{"encrypted_edit_state":"`+state+`"}`), &params); err != nil {
		t.Fatalf("unmarshal params: %v", err)
	}
	if params.EncryptedEditState == nil || *params.EncryptedEditState != state {
		t.Fatalf("encrypted_edit_state = %v, want %q", params.EncryptedEditState, state)
	}

	out, err := Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if string(out) != `{"encrypted_edit_state":"`+state+`"}` {
		t.Fatalf("marshalled params = %s", out)
	}

	var empty ImageEditParameters
	out, err = Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty params: %v", err)
	}
	if string(out) != `{}` {
		t.Fatalf("marshalled empty params = %s", out)
	}

	var invalid ImageEditParameters
	if err := Unmarshal([]byte(`{"encrypted_edit_state":123}`), &invalid); err == nil {
		t.Fatal("expected error for non-string encrypted_edit_state")
	}
}
