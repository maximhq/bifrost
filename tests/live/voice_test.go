package live

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestVoiceDirectoryManagement drives the actual HTTP gateway and the fake provider.
// 中文：经过真实网关的鉴权、路由、数据库及透传，使用模拟上游，不产生 API 费用。
func TestVoiceDirectoryManagement(t *testing.T) {
	requireFake(t)
	owner := createVirtualKey(t, virtualKeySpec{})
	other := createVirtualKey(t, virtualKeySpec{})
	send := func(method, path string, body any, key virtualKey, want int) gjson.Result {
		t.Helper()
		status, raw, err := apiCall(method, path, body, map[string]string{"x-bf-vk": key.Value})
		require.NoError(t, err)
		require.Equal(t, want, status, "%s %s: %s", method, path, raw)
		return gjson.ParseBytes(raw)
	}
	created := send(http.MethodPost, "/openai_passthrough/v1/audio/voices", map[string]any{
		"type": "prompt", "name": "Tutor", "prompt": "Warm", "stream": true,
	}, owner, 200)
	id := created.Get("id").String()
	require.NotEmpty(t, id)
	list := func(key virtualKey) gjson.Result {
		return send(http.MethodGet, "/bifrost/live/voices", nil, key, 200)
	}
	require.Equal(t, id, list(owner).Get("custom.0.id").String())
	require.Empty(t, list(other).Get("custom").Array())
	for _, prefix := range []string{"/openai/v1", "/openai_passthrough/v1"} {
		send(http.MethodDelete, prefix+"/audio/voices/"+id, nil, other, 404)
	}
	send(http.MethodPost, "/bifrost/live/voices", map[string]string{"id": id, "name": "Other"}, other, 404)
	deleteResult := send(http.MethodDelete, "/openai_passthrough/v1/audio/voices/"+id, nil, owner, 200)
	require.True(t, deleteResult.Get("deleted").Bool())
	require.Empty(t, list(owner).Get("custom").Array())
	send(http.MethodPost, "/bifrost/live/voices", map[string]string{"id": "voice_imported_" + id, "name": "Imported"}, owner, 200)
	require.Equal(t, "voice_imported_"+id, list(owner).Get("custom.0.id").String())
}
