package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// userAgentMappingLogManager returns fixed mappings and an optional write error.
type userAgentMappingLogManager struct {
	dashboardLogManager
	mappings []logstore.UserAgentMapping
	writeErr error
}

func (m *userAgentMappingLogManager) CreateUserAgentMapping(_ context.Context, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if m.writeErr != nil {
		return nil, m.writeErr
	}
	mapping.ID = "created"
	return mapping, nil
}

func (m *userAgentMappingLogManager) UpdateUserAgentMapping(_ context.Context, id string, mapping *logstore.UserAgentMapping) (*logstore.UserAgentMapping, error) {
	if m.writeErr != nil {
		return nil, m.writeErr
	}
	mapping.ID = id
	return mapping, nil
}

func (m *userAgentMappingLogManager) DeleteUserAgentMapping(context.Context, string) error {
	return m.writeErr
}

func (m *userAgentMappingLogManager) ListUserAgentMappings(context.Context) ([]logstore.UserAgentMapping, error) {
	return m.mappings, nil
}

type countingUserAgentMappingReloader struct{ calls int }

func (r *countingUserAgentMappingReloader) ReloadUserAgentMappings(context.Context) error {
	r.calls++
	return nil
}

func TestUserAgentMappingWritesReloadMatcher(t *testing.T) {
	body := []byte(`{"pattern":"phareos-lint","match_type":"contains","app":"phareos lint","is_active":true}`)
	cases := []struct {
		name   string
		invoke func(h *LoggingHandler, ctx *fasthttp.RequestCtx)
		body   []byte
	}{
		{"create", (*LoggingHandler).createUserAgentMapping, body},
		{"update", (*LoggingHandler).updateUserAgentMapping, body},
		{"delete", (*LoggingHandler).deleteUserAgentMapping, nil},
	}
	for _, tc := range cases {
		for _, writeErr := range []error{nil, errors.New("db down")} {
			name := tc.name
			if writeErr != nil {
				name += "/write fails"
			}
			t.Run(name, func(t *testing.T) {
				reloader := &countingUserAgentMappingReloader{}
				h := &LoggingHandler{logManager: &userAgentMappingLogManager{writeErr: writeErr}, userAgentMappingReloader: reloader}
				ctx := &fasthttp.RequestCtx{}
				ctx.SetUserValue("id", "mapping-1")
				ctx.Request.SetBody(tc.body)
				tc.invoke(h, ctx)
				if writeErr != nil {
					require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
					require.Zero(t, reloader.calls, "a failed write must not reload")
					return
				}
				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
				require.Equal(t, 1, reloader.calls)
			})
		}
	}
}

func TestListAppIconsOmitsPatternsAndDuplicates(t *testing.T) {
	png := "image/png"
	h := &LoggingHandler{logManager: &userAgentMappingLogManager{mappings: []logstore.UserAgentMapping{
		{ID: "1", Pattern: "secret-pattern", App: "phareos lint", Logo: []byte{1, 2}, LogoMime: &png},
		{ID: "2", Pattern: "other", App: "phareos lint", Logo: []byte{3}, LogoMime: &png},
		{ID: "3", Pattern: "no-logo", App: "Pi"},
	}}}
	ctx := &fasthttp.RequestCtx{}
	h.listAppIcons(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), "secret-pattern")

	var resp struct {
		Icons []AppIcon `json:"icons"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	require.Equal(t, []AppIcon{{App: "phareos lint", Logo: []byte{1, 2}, LogoMime: png}}, resp.Icons)
}
