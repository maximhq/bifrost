package server

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// failReadsAfterTeamWrite is a config store that arms read failures once a team update has
// written its row, so every read after the write, which is the reload's, fails as configured
// while the update's own reads and writes go through.
type failReadsAfterTeamWrite struct {
	configstore.ConfigStore
	reads *readFailures
	arm   int32 // reads to fail once armed; below zero, every read
}

// UpdateTeam writes the team, then arms the read failures.
func (s *failReadsAfterTeamWrite) UpdateTeam(ctx context.Context, team *configstoreTables.TableTeam, tx ...*gorm.DB) error {
	if err := s.ConfigStore.UpdateTeam(ctx, team, tx...); err != nil {
		return err
	}
	s.reads.left.Store(s.arm)
	return nil
}

// serveGovernanceRoute sends one request through the governance routes and returns its status and
// body.
func serveGovernanceRoute(t *testing.T, r *router.Router, method, path, body string) (int, []byte) {
	t.Helper()
	var req fasthttp.Request
	req.Header.SetMethod(method)
	req.SetRequestURI(path)
	req.Header.SetContentType("application/json")
	req.SetBodyString(body)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	r.Handler(ctx)
	return ctx.Response.StatusCode(), append([]byte(nil), ctx.Response.Body()...)
}

// TestTeamRateLimitFlagUpdateWhoseReloadFailsKeepsTheLiveRecord drives the team update route
// against the server's own reload: the governance handler's manager is the server, so the update's
// re-read is ReloadTeam reading the config store and refreshing the live store. Reads fail once
// the update has written. When they fail past the retries, the route answers saved_not_applied,
// the database holds the update, and the live record governance charges against keeps the previous
// cached read flag and caps, whether the update set the flag or omitted it. A read that fails once
// is retried and the update is applied.
func TestTeamRateLimitFlagUpdateWhoseReloadFailsKeepsTheLiveRecord(t *testing.T) {
	for _, tc := range []struct {
		name           string
		created        string
		update         string
		failures       int32
		wantStatus     int
		wantStoredFlag bool
		wantStoredCap  int64
		wantLiveFlag   bool
		wantLiveCap    int64
	}{
		{
			name:     "an update setting the flag whose re-read fails",
			created:  `{"token_max_limit":5000,"token_reset_duration":"1h"}`,
			update:   `{"token_max_limit":5000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`,
			failures: -1, wantStatus: fasthttp.StatusInternalServerError,
			wantStoredFlag: true, wantStoredCap: 5000, wantLiveFlag: false, wantLiveCap: 5000,
		},
		{
			name:     "an update omitting the flag whose re-read fails",
			created:  `{"token_max_limit":5000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`,
			update:   `{"token_max_limit":9000,"token_reset_duration":"1h"}`,
			failures: -1, wantStatus: fasthttp.StatusInternalServerError,
			wantStoredFlag: true, wantStoredCap: 9000, wantLiveFlag: true, wantLiveCap: 5000,
		},
		{
			name:     "a re-read failing once is retried",
			created:  `{"token_max_limit":5000,"token_reset_duration":"1h"}`,
			update:   `{"token_max_limit":5000,"token_reset_duration":"1h","exclude_cached_read_tokens":true}`,
			failures: 1, wantStatus: fasthttp.StatusOK,
			wantStoredFlag: true, wantStoredCap: 5000, wantLiveFlag: true, wantLiveCap: 5000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, gs := governedServer(t)
			ctx := context.Background()
			reads := &readFailures{}
			reads.install(t, server.Config.ConfigStore.DB())
			store := &failReadsAfterTeamWrite{ConfigStore: server.Config.ConfigStore, reads: reads, arm: tc.failures}
			server.Config.ConfigStore = store
			h, err := handlers.NewGovernanceHandler(server, store, server.Config.LiveStore, nil, nil, nil, nil)
			require.NoError(t, err)
			r := router.New()
			h.RegisterRoutes(r)

			status, body := serveGovernanceRoute(t, r, fasthttp.MethodPost, "/api/governance/teams", `{"name":"platform","rate_limit":`+tc.created+`}`)
			require.Equal(t, fasthttp.StatusOK, status, "%s", body)
			var created struct {
				Team struct {
					ID          string  `json:"id"`
					RateLimitID *string `json:"rate_limit_id"`
				} `json:"team"`
			}
			require.NoError(t, json.Unmarshal(body, &created))
			require.NotNil(t, created.Team.RateLimitID, "%s", body)
			rateLimitID := *created.Team.RateLimitID
			before, ok := server.Config.LiveStore.Collections.RateLimits.Get(rateLimitID)
			require.True(t, ok, "the created limit is live")

			status, body = serveGovernanceRoute(t, r, fasthttp.MethodPut, "/api/governance/teams/"+created.Team.ID, `{"rate_limit":`+tc.update+`}`)
			reads.left.Store(0)
			require.Equal(t, tc.wantStatus, status, "%s", body)
			if tc.wantStatus != fasthttp.StatusOK {
				require.Contains(t, string(body), handlers.SavedNotAppliedCode, "the answer says the update was saved but not applied")
			}

			stored, err := server.Config.ConfigStore.GetRateLimit(ctx, rateLimitID)
			require.NoError(t, err)
			require.Equal(t, tc.wantStoredFlag, stored.ExcludeCachedReadTokens, "the database holds the update's flag")
			require.NotNil(t, stored.TokenMaxLimit)
			require.Equal(t, tc.wantStoredCap, *stored.TokenMaxLimit, "the database holds the update's cap")

			live, ok := server.Config.LiveStore.Collections.RateLimits.Get(rateLimitID)
			require.True(t, ok)
			require.Equal(t, tc.wantLiveFlag, live.ExcludeCachedReadTokens, "the live record's flag")
			require.NotNil(t, live.TokenMaxLimit)
			require.Equal(t, tc.wantLiveCap, *live.TokenMaxLimit, "the live record's cap")
			if tc.wantStatus != fasthttp.StatusOK {
				require.Same(t, before, live, "a failed re-read keeps the previous live record")
			}
			charged := gs.LoadRateLimit(ctx, rateLimitID)
			require.NotNil(t, charged)
			require.Equal(t, tc.wantLiveFlag, charged.ExcludeCachedReadTokens, "governance charges against the live record's flag")
		})
	}
}
