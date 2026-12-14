package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

// A provider's prompt_progress object survives parse -> re-marshal verbatim:
// members present stay present (even as zero), members absent stay absent.
func TestPromptProgressRoundTrip(t *testing.T) {
	chunkJSON := `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","system_fingerprint":"mlx-serve","choices":[],"prompt_progress":{"total":27300,"cache":11715,"processed":17859,"time_ms":3400}}`

	var resp BifrostChatResponse
	if err := json.Unmarshal([]byte(chunkJSON), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.PromptProgress == nil {
		t.Fatal("PromptProgress not parsed")
	}
	pp := resp.PromptProgress
	if pp.Total == nil || *pp.Total != 27300 || pp.Cache == nil || *pp.Cache != 11715 ||
		pp.Processed == nil || *pp.Processed != 17859 || pp.TimeMs == nil || *pp.TimeMs != 3400 {
		t.Fatalf("values lost in parse: total=%v cache=%v processed=%v time_ms=%v", pp.Total, pp.Cache, pp.Processed, pp.TimeMs)
	}

	out, err := json.Marshal(&resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	got, ok := back["prompt_progress"].(map[string]any)
	if !ok {
		t.Fatalf("prompt_progress missing from re-marshal: %s", out)
	}
	for field, want := range map[string]float64{"total": 27300, "cache": 11715, "processed": 17859, "time_ms": 3400} {
		if got[field] != want {
			t.Errorf("field %s = %v, want %v", field, got[field], want)
		}
	}

	// Absent upstream stays absent — the gateway never invents progress.
	var plain BifrostChatResponse
	if err := json.Unmarshal([]byte(`{"id":"x","choices":[]}`), &plain); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	plainOut, err := json.Marshal(&plain)
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	if strings.Contains(string(plainOut), "prompt_progress") {
		t.Errorf("invented prompt_progress: %s", plainOut)
	}

	// A reported zero survives as a zero, not as an omission.
	var zero BifrostChatResponse
	if err := json.Unmarshal([]byte(`{"prompt_progress":{"total":0,"cache":0,"processed":0,"time_ms":0}}`), &zero); err != nil {
		t.Fatalf("unmarshal zero: %v", err)
	}
	zeroOut, err := json.Marshal(&zero)
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	if !strings.Contains(string(zeroOut), `"total":0`) || !strings.Contains(string(zeroOut), `"time_ms":0`) {
		t.Errorf("zero-valued progress members dropped: %s", zeroOut)
	}
}

// The downstream chunk wrapper — what the transport marshals per SSE frame —
// carries the field too.
func TestStreamChunkPreservesPromptProgress(t *testing.T) {
	total := int64(5)
	chunk := BifrostStreamChunk{BifrostChatResponse: &BifrostChatResponse{
		ID:             "chatcmpl-9",
		Object:         "chat.completion.chunk",
		Model:          "m",
		Choices:        []BifrostResponseChoice{},
		PromptProgress: &BifrostChatPromptProgress{Total: &total},
	}}
	out, err := chunk.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	if !strings.Contains(string(out), `"prompt_progress":{"total":5}`) {
		t.Errorf("stream chunk lost prompt_progress: %s", out)
	}
}

// return_progress parses from and marshals to the wire under its own name.
func TestChatParametersReturnProgress(t *testing.T) {
	var cp ChatParameters
	if err := json.Unmarshal([]byte(`{"return_progress":true,"temperature":0.5}`), &cp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cp.ReturnProgress == nil || !*cp.ReturnProgress {
		t.Fatalf("ReturnProgress not parsed: %v", cp.ReturnProgress)
	}
	out, err := json.Marshal(&cp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"return_progress":true`) {
		t.Errorf("return_progress missing from wire form: %s", out)
	}

	var off ChatParameters
	if err := json.Unmarshal([]byte(`{"temperature":0}`), &off); err != nil {
		t.Fatalf("unmarshal off: %v", err)
	}
	if off.ReturnProgress != nil {
		t.Errorf("ReturnProgress invented: %v", *off.ReturnProgress)
	}
	offOut, err := json.Marshal(&off)
	if err != nil {
		t.Fatalf("marshal off: %v", err)
	}
	if strings.Contains(string(offOut), "return_progress") {
		t.Errorf("invented return_progress on the wire: %s", offOut)
	}
}
