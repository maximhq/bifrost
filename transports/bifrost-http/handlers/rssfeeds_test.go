package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/rssfeed"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type memoryRSSFeedStore struct {
	feeds        []tables.TableRSSFeed
	nextID       uint
	newsDisabled bool
	writeErr     error // returned by UpdateRSSFeed and DeleteRSSFeed when set
}

func (s *memoryRSSFeedStore) GetRSSNewsEnabled(context.Context) (bool, error) {
	return !s.newsDisabled, nil
}

func (s *memoryRSSFeedStore) SetRSSNewsEnabled(_ context.Context, enabled bool) error {
	s.newsDisabled = !enabled
	return nil
}

func (s *memoryRSSFeedStore) ListRSSFeeds(context.Context) ([]tables.TableRSSFeed, error) {
	return append([]tables.TableRSSFeed(nil), s.feeds...), nil
}

func (s *memoryRSSFeedStore) GetRSSFeed(_ context.Context, id uint) (*tables.TableRSSFeed, error) {
	for i := range s.feeds {
		if s.feeds[i].ID == id {
			feed := s.feeds[i]
			return &feed, nil
		}
	}
	return nil, configstore.ErrRSSFeedNotFound
}

func (s *memoryRSSFeedStore) CreateRSSFeed(_ context.Context, feed *tables.TableRSSFeed) error {
	s.nextID++
	feed.ID = s.nextID
	s.feeds = append(s.feeds, *feed)
	return nil
}

func (s *memoryRSSFeedStore) UpdateRSSFeed(_ context.Context, feed *tables.TableRSSFeed) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for i := range s.feeds {
		if s.feeds[i].ID == feed.ID {
			s.feeds[i] = *feed
			return nil
		}
	}
	return configstore.ErrRSSFeedNotFound
}

func (s *memoryRSSFeedStore) DeleteRSSFeed(_ context.Context, id uint) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for i := range s.feeds {
		if s.feeds[i].ID == id {
			s.feeds = append(s.feeds[:i], s.feeds[i+1:]...)
			return nil
		}
	}
	return configstore.ErrRSSFeedNotFound
}

func (s *memoryRSSFeedStore) SeedBuiltinRSSFeeds(context.Context) error { return nil }

const testRSSFeedBody = `<rss version="2.0"><channel>
<item><title>Old</title><link>https://example.com/old</link><guid>old</guid><pubDate>Mon, 01 Jan 2024 00:00:00 GMT</pubDate></item>
<item><title>Script link</title><link>javascript:alert(1)</link><guid>bad</guid><pubDate>Mon, 01 Jan 2024 00:00:00 GMT</pubDate></item>
</channel></rss>`

const testAtomFeedBody = `<feed xmlns="http://www.w3.org/2005/Atom">
<entry><id>new</id><title>New</title><link href="https://example.com/new"/><updated>2025-01-01T00:00:00Z</updated></entry>
</feed>`

const testRDFFeedBody = `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/">
<channel><title>RDF</title></channel>
<item><title>RDF item</title><link>https://example.com/rdf</link></item>
</rdf:RDF>`

const testListingPageBody = `<!DOCTYPE html><html><body>
<a href="/news/one"><h2>One</h2><time datetime="2026-10-01T00:00:00Z">Oct 1</time></a>
<a href="/news/two"><h2>Two</h2><time datetime="2026-10-02T00:00:00Z">Oct 2</time></a>
<a href="/news/three"><h2>Three</h2><time datetime="2026-10-03T00:00:00Z">Oct 3</time></a>
</body></html>`

func newRSSFeedTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/rss", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(testRSSFeedBody)) })
	mux.HandleFunc("/atom", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(testAtomFeedBody)) })
	mux.HandleFunc("/rdf", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(testRDFFeedBody)) })
	mux.HandleFunc("/listing", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(testListingPageBody)) })
	mux.HandleFunc("/html", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html><body>hi</body></html>")) })
	mux.HandleFunc("/down", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newTestRSSFeedsHandler(t testing.TB, srv *httptest.Server, feeds ...tables.TableRSSFeed) (*RSSFeedsHandler, *memoryRSSFeedStore) {
	t.Helper()
	store := &memoryRSSFeedStore{feeds: feeds, nextID: uint(len(feeds))}
	manager, err := rssfeed.NewManagerWithClient(liveStoreForTest(t), srv.Client())
	require.NoError(t, err)
	return &RSSFeedsHandler{store: store, runtime: manager}, store
}

func rssRequest(body string, id uint) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	if body != "" {
		ctx.Request.SetBody([]byte(body))
	}
	if id != 0 {
		ctx.SetUserValue("id", strconv.FormatUint(uint64(id), 10))
	}
	return ctx
}

func TestRSSItemsMergesEnabledFeedsAndReportsFailures(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, _ := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 1, Slug: "rss", Name: "RSS", URL: srv.URL + "/rss", Icon: "openai", Source: tables.RSSFeedSourceBuiltin, Enabled: true},
		tables.TableRSSFeed{ID: 2, Slug: "atom", Name: "Atom", URL: srv.URL + "/atom", IconURL: "https://example.com/atom.png", Source: tables.RSSFeedSourceCustom, Enabled: true},
		tables.TableRSSFeed{ID: 3, Slug: "down", Name: "Down", URL: srv.URL + "/down", Source: tables.RSSFeedSourceCustom, Enabled: true},
		tables.TableRSSFeed{ID: 4, Slug: "off", Name: "Off", URL: srv.URL + "/atom", Source: tables.RSSFeedSourceCustom, Enabled: false},
		tables.TableRSSFeed{ID: 5, Slug: configstore.BifrostAnnouncementsFeedSlug, Name: "Bifrost", URL: srv.URL + "/down", Source: tables.RSSFeedSourceBuiltin, Enabled: true},
	)
	ctx := rssRequest("", 0)
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	var response rssItemsResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
	require.Len(t, response.Items, 2, "disabled feed skipped, javascript: link dropped")
	require.Equal(t, "atom:new", response.Items[0].ID, "newest first across feeds")
	require.Equal(t, "Atom", response.Items[0].FeedName)
	require.Equal(t, "rss:old", response.Items[1].ID)
	require.Equal(t, "openai", response.Items[1].FeedIcon)
	require.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), response.Items[1].PublishedAt)

	require.Len(t, response.Errors, 1, "the Bifrost announcements feed failing is not reported")
	require.Equal(t, uint(3), response.Errors[0].FeedID)
	require.Equal(t, rssFeedUnavailableMessage, response.Errors[0].Message, "upstream detail must not leak")
}

// TestRSSItemsReturnsEachItemsOwnFields pins that media:, itunes: and atom:
// elements inside a feed item do not replace its own title, link or summary in
// the GET /api/rss/items response.
func TestRSSItemsReturnsEachItemsOwnFields(t *testing.T) {
	const namespaces = `xmlns:media="http://search.yahoo.com/mrss/" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:atom="http://www.w3.org/2005/Atom"`
	for name, feed := range map[string]string{
		"rss": `<rss version="2.0" ` + namespaces + `><channel><item>
			<title>Own title</title><link>https://example.com/own</link><description>Own summary</description>
			<itunes:title>Short title</itunes:title><atom:link href="https://example.com/own.json" rel="alternate"/>
			<media:title>photo.jpg</media:title><media:description>A photo</media:description>
		</item></channel></rss>`,
		"atom": `<feed xmlns="http://www.w3.org/2005/Atom" ` + namespaces + `><entry>
			<media:link href="https://example.com/photo"/><link href="https://example.com/own"/>
			<title>Own title</title><content>Own summary</content>
			<media:title>photo.jpg</media:title><media:content url="https://example.com/photo.jpg"/>
		</entry></feed>`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(feed)) }))
			t.Cleanup(srv.Close)
			h, _ := newTestRSSFeedsHandler(t, srv,
				tables.TableRSSFeed{ID: 1, Slug: name, Name: name, URL: srv.URL, Source: tables.RSSFeedSourceCustom, Enabled: true},
			)
			r := router.New()
			h.RegisterRoutes(r)

			ctx := rssRequest("", 0)
			ctx.Request.Header.SetMethod(fasthttp.MethodGet)
			ctx.Request.SetRequestURI("/api/rss/items")
			r.Handler(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			var response rssItemsResponse
			require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
			require.Empty(t, response.Errors)
			require.Len(t, response.Items, 1)
			item := response.Items[0]
			require.Equal(t,
				[]string{"Own title", "https://example.com/own", "Own summary"},
				[]string{item.Title, item.Link, item.Summary},
			)
		})
	}
}

// TestRSSItemsBoundsConcurrentFetches pins that a gateway with many enabled
// feeds fetches at most rssItemsMaxConcurrentFetches of them at once, while
// still returning every feed's items.
func TestRSSItemsBoundsConcurrentFetches(t *testing.T) {
	var inFlight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		now := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte(testAtomFeedBody))
	}))
	t.Cleanup(srv.Close)

	const feedCount = 12
	feeds := make([]tables.TableRSSFeed, 0, feedCount)
	for i := 1; i <= feedCount; i++ {
		id := strconv.Itoa(i)
		feeds = append(feeds, tables.TableRSSFeed{ID: uint(i), Slug: "f" + id, Name: "F" + id, URL: srv.URL + "/" + id, Source: tables.RSSFeedSourceCustom, Enabled: true})
	}
	h, _ := newTestRSSFeedsHandler(t, srv, feeds...)
	ctx := rssRequest("", 0)
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	var response rssItemsResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
	require.Len(t, response.Items, feedCount, "every feed still contributes its item")
	require.Empty(t, response.Errors)
	require.LessOrEqual(t, peak.Load(), int32(rssItemsMaxConcurrentFetches), "fetches must be capped in flight")
}

// TestRSSItemsHonorsFetchDeadline pins that a request with more hanging feeds
// than fetch slots returns at the deadline, reporting every unfinished feed as
// failed, instead of waiting out each fetch's own timeout in turn.
func TestRSSItemsHonorsFetchDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(testAtomFeedBody))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	previous := rssItemsFetchTimeout
	rssItemsFetchTimeout = 300 * time.Millisecond
	t.Cleanup(func() { rssItemsFetchTimeout = previous })

	const feedCount = rssItemsMaxConcurrentFetches + 1
	feeds := make([]tables.TableRSSFeed, 0, feedCount)
	for i := 1; i <= feedCount; i++ {
		id := strconv.Itoa(i)
		feeds = append(feeds, tables.TableRSSFeed{ID: uint(i), Slug: "f" + id, Name: "F" + id, URL: srv.URL + "/" + id, Source: tables.RSSFeedSourceCustom, Enabled: true})
	}
	h, _ := newTestRSSFeedsHandler(t, srv, feeds...)
	ctx := rssRequest("", 0)
	start := time.Now()
	h.listItems(ctx)
	elapsed := time.Since(start)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Less(t, elapsed, 2*time.Second, "the request must return at the deadline")

	var response rssItemsResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
	require.Empty(t, response.Items)
	require.Len(t, response.Errors, feedCount, "every unfinished feed is reported as failed")
}

// TestRSSItemsSendsEachFeedLogoOnce pins that a feed's logo (up to 128 KB as a
// data: URI) is returned once in feed_icons rather than copied into every item.
func TestRSSItemsSendsEachFeedLogoOnce(t *testing.T) {
	var body strings.Builder
	body.WriteString(`<rss version="2.0"><channel>`)
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&body, `<item><title>t%d</title><link>https://example.com/%d</link></item>`, i, i)
	}
	body.WriteString(`</channel></rss>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body.String())) }))
	t.Cleanup(srv.Close)
	const logo = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
	h, _ := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 7, Slug: "custom-logo", Name: "Logo", URL: srv.URL + "/feed", IconURL: logo, Source: tables.RSSFeedSourceCustom, Enabled: true},
		tables.TableRSSFeed{ID: 8, Slug: "custom-plain", Name: "Plain", URL: srv.URL + "/plain", Source: tables.RSSFeedSourceCustom, Enabled: true},
	)
	ctx := rssRequest("", 0)
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	raw := string(ctx.Response.Body())
	require.Equal(t, 1, strings.Count(raw, logo), "the logo must appear once, not once per item")
	var decoded struct {
		Items     []map[string]any  `json:"items"`
		FeedIcons map[string]string `json:"feed_icons"`
	}
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &decoded))
	require.Len(t, decoded.Items, 10)
	require.Equal(t, map[string]string{"7": logo}, decoded.FeedIcons, "only feeds with a logo are listed, keyed by feed id")
}

// TestRSSItemsClampsLimit pins the documented limit contract: values above
// rssItemsMaxLimit are clamped rather than rejected, and non-positive values
// are a 400.
func TestRSSItemsClampsLimit(t *testing.T) {
	var body strings.Builder
	body.WriteString(`<rss version="2.0"><channel>`)
	for i := 0; i < rssfeed.MaxItemsPerFeed; i++ {
		fmt.Fprintf(&body, `<item><title>t%d</title><link>https://example.com/%d</link></item>`, i, i)
	}
	body.WriteString(`</channel></rss>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body.String())) }))
	t.Cleanup(srv.Close)
	var feeds []tables.TableRSSFeed
	for i := 1; i <= 6; i++ {
		id := strconv.Itoa(i)
		feeds = append(feeds, tables.TableRSSFeed{ID: uint(i), Slug: "f" + id, Name: "F" + id, URL: srv.URL + "/" + id, Source: tables.RSSFeedSourceCustom, Enabled: true})
	}
	h, _ := newTestRSSFeedsHandler(t, srv, feeds...)

	ctx := rssRequest("", 0)
	ctx.Request.SetRequestURI("/api/rss/items?limit=101")
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var response rssItemsResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
	require.Len(t, response.Items, rssItemsMaxLimit, "limit above the max is clamped, not rejected")

	ctx = rssRequest("", 0)
	ctx.Request.SetRequestURI("/api/rss/items?limit=0")
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
}

func TestRSSFeedCreateValidatesAndProbes(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv)

	for name, body := range map[string]string{
		"missing name": `{"name":"  ","url":"` + srv.URL + `/rss"}`,
		"bad scheme":   `{"name":"x","url":"ftp://example.com/feed"}`,
		"not a feed":   `{"name":"x","url":"` + srv.URL + `/html"}`,
		"unreachable":  `{"name":"x","url":"` + srv.URL + `/down"}`,
	} {
		ctx := rssRequest(body, 0)
		h.createFeed(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), name)
	}
	require.Empty(t, store.feeds, "rejected feeds must not be stored")

	ctx := rssRequest(`{"name":"x","url":"`+srv.URL+`/atom","icon_url":"javascript:alert(1)"}`, 0)
	h.createFeed(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "non-image icon_url rejected")

	ctx = rssRequest(`{"name":" My Releases ","url":"`+srv.URL+`/atom","icon_url":"https://example.com/logo.png"}`, 0)
	h.createFeed(ctx)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Len(t, store.feeds, 1)
	created := store.feeds[0]
	require.Equal(t, "My Releases", created.Name)
	require.Equal(t, tables.RSSFeedSourceCustom, created.Source)
	require.True(t, created.Enabled, "custom feeds default to enabled")
	require.Equal(t, "https://example.com/logo.png", created.IconURL)
	require.Regexp(t, `^custom-my-releases-`, created.Slug)
}

// TestRSSFeedCreateAcceptsRDFAndListingPages pins the url contract documented
// in the OpenAPI schema: RSS 1.0 feeds and news listing pages are accepted too.
func TestRSSFeedCreateAcceptsRDFAndListingPages(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv)
	for _, path := range []string{"/rdf", "/listing"} {
		ctx := rssRequest(`{"name":"feed `+path+`","url":"`+srv.URL+path+`"}`, 0)
		h.createFeed(ctx)
		require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), "%s: %s", path, ctx.Response.Body())
	}
	require.Len(t, store.feeds, 2)
}

// TestRSSFeedCreateProbesWhileNewsIsOff pins what the docs say about the news
// switch: it stops item fetching, but adding a feed still fetches its URL once.
func TestRSSFeedCreateProbesWhileNewsIsOff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(testAtomFeedBody))
	}))
	t.Cleanup(srv.Close)
	h, store := newTestRSSFeedsHandler(t, srv)
	store.newsDisabled = true

	ctx := rssRequest(`{"name":"x","url":"`+srv.URL+`/atom"}`, 0)
	h.createFeed(ctx)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, int32(1), hits.Load(), "the probe runs even while news is off")
}

func TestRSSFeedBuiltinGuards(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 1, Slug: "openai", Name: "OpenAI", URL: srv.URL + "/rss", Source: tables.RSSFeedSourceBuiltin},
	)

	ctx := rssRequest(`{"url":"`+srv.URL+`/atom"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "builtin URL is fixed")

	ctx = rssRequest(`{"icon_url":"https://example.com/logo.png"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "builtin logo is fixed")

	ctx = rssRequest("", 1)
	h.deleteFeed(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "builtin cannot be deleted")

	ctx = rssRequest(`{"enabled":true}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.True(t, store.feeds[0].Enabled)

	ctx = rssRequest(`{"enabled":true}`, 99)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
}

func TestRSSFeedCustomUpdateAndDelete(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 1, Slug: "custom-x", Name: "X", URL: srv.URL + "/rss", Source: tables.RSSFeedSourceCustom, Enabled: true},
	)
	// Warm the cache so a URL change has an entry to drop.
	_, err := h.runtime.Get(context.Background(), srv.URL+"/rss")
	require.NoError(t, err)

	ctx := rssRequest(`{"url":"`+srv.URL+`/html"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "new URL is probed")
	require.Equal(t, srv.URL+"/rss", store.feeds[0].URL)

	ctx = rssRequest(`{"name":"Renamed","url":"`+srv.URL+`/atom"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, "Renamed", store.feeds[0].Name)
	require.Equal(t, srv.URL+"/atom", store.feeds[0].URL)

	const pngLogo = "data:image/png;base64,iVBORw0KGgo="
	ctx = rssRequest(`{"icon_url":"`+pngLogo+`"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.Equal(t, pngLogo, store.feeds[0].IconURL)

	ctx = rssRequest(`{"icon_url":""}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.Empty(t, store.feeds[0].IconURL, "empty icon_url clears the logo")

	ctx = rssRequest("", 1)
	h.deleteFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.Empty(t, store.feeds)
}

// TestRSSFeedWriteStoreFailureIs500 pins the documented 500 response for
// update and delete when the config store write fails.
func TestRSSFeedWriteStoreFailureIs500(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 1, Slug: "custom-x", Name: "X", URL: srv.URL + "/rss", Source: tables.RSSFeedSourceCustom, Enabled: true},
	)
	store.writeErr = errors.New("database is locked")

	ctx := rssRequest(`{"enabled":false}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	ctx = rssRequest("", 1)
	h.deleteFeed(ctx)
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
}

// TestRSSFeedRoutesAnswer503WhenTheConfigStoreLacksFeedStorage pins that every feed route answers
// 503 instead of panicking when the config store is set but does not provide RSS feed storage. The
// store embeds the ConfigStore interface, as a store that wraps another does, so the optional
// RSSFeedStore methods are not promoted and the handler's store is nil, while
// RequireConfigStoreMiddleware lets the request through. The items route comes first: the
// dashboard's notification tray polls it from every signed-in page.
func TestRSSFeedRoutesAnswer503WhenTheConfigStoreLacksFeedStorage(t *testing.T) {
	var store configstore.ConfigStore = struct{ configstore.ConfigStore }{}
	r := router.New()
	feeds, err := rssfeed.NewManager(liveStoreForTest(t))
	require.NoError(t, err)
	h, err := NewRSSFeedsHandler(store, feeds)
	require.NoError(t, err)
	h.RegisterRoutes(r, RequireConfigStoreMiddleware(store))
	for _, route := range []struct{ method, uri, body string }{
		{fasthttp.MethodGet, "/api/rss/items?limit=50", ""},
		{fasthttp.MethodGet, "/api/rss/feeds", ""},
		{fasthttp.MethodPost, "/api/rss/feeds", "{}"},
		{fasthttp.MethodPut, "/api/rss/feeds/1", `{"enabled":false}`},
		{fasthttp.MethodDelete, "/api/rss/feeds/1", ""},
		{fasthttp.MethodGet, "/api/rss/settings", ""},
		{fasthttp.MethodPut, "/api/rss/settings", `{"enabled":false}`},
	} {
		t.Run(route.method+" "+route.uri, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(route.method)
			ctx.Request.SetRequestURI(route.uri)
			ctx.Request.SetBodyString(route.body)
			r.Handler(ctx)
			require.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Contains(t, string(ctx.Response.Body()), "rss feed storage is unavailable")
		})
	}
}

func TestRSSNewsSwitchStopsFetching(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(testRSSFeedBody))
	}))
	t.Cleanup(srv.Close)
	h, store := newTestRSSFeedsHandler(t, srv,
		tables.TableRSSFeed{ID: 1, Slug: "rss", Name: "RSS", URL: srv.URL + "/rss", Source: tables.RSSFeedSourceCustom, Enabled: true},
	)

	ctx := rssRequest(`{}`, 0)
	h.updateSettings(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "enabled is required")

	ctx = rssRequest(`{"enabled":false}`, 0)
	h.updateSettings(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	require.True(t, store.newsDisabled)

	ctx = rssRequest("", 0)
	h.getSettings(ctx)
	require.JSONEq(t, `{"enabled":false}`, string(ctx.Response.Body()))

	ctx = rssRequest("", 0)
	h.listItems(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.JSONEq(t, `{"enabled":false,"items":[],"errors":[]}`, string(ctx.Response.Body()))
	require.Zero(t, hits, "no feed is fetched while news is off")

	ctx = rssRequest(`{"enabled":true}`, 0)
	h.updateSettings(ctx)
	ctx = rssRequest("", 0)
	h.listItems(ctx)
	var response rssItemsResponse
	require.NoError(t, sonic.Unmarshal(ctx.Response.Body(), &response))
	require.True(t, response.Enabled)
	require.Len(t, response.Items, 1)
	require.Equal(t, 1, hits)
}

// TestRSSFeedWritesRecordAuditEvents pins a typed audit event for every feed and news-switch
// write, none for a write the store refused, and no inline logo in a snapshot.
func TestRSSFeedWritesRecordAuditEvents(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, store := newTestRSSFeedsHandler(t, srv)

	ctx := rssRequest(`{"name":"Releases","url":"`+srv.URL+`/atom"}`, 0)
	h.createFeed(ctx)
	require.Equal(t, fasthttp.StatusCreated, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	created := requireSingleAuditChange(t, ctx, "rss_feed.created")
	require.Contains(t, string(created.After), `"name":"Releases"`)
	id := store.feeds[0].ID

	ctx = rssRequest(`{"name":"Renamed","icon_url":"data:image/png;base64,iVBORw0KGgo="}`, id)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	updated := requireSingleAuditChange(t, ctx, "rss_feed.updated")
	require.Contains(t, string(updated.Before), `"name":"Releases"`)
	require.Contains(t, string(updated.After), `"name":"Renamed"`)
	require.NotContains(t, string(updated.After), "iVBORw0KGgo", "an inline logo is not copied into the audit log")

	ctx = rssRequest(`{"enabled":false}`, 0)
	h.updateSettings(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	settings := requireSingleAuditChange(t, ctx, "rss_settings.updated")
	require.JSONEq(t, `{"enabled":true}`, string(settings.Before))
	require.JSONEq(t, `{"enabled":false}`, string(settings.After))

	store.writeErr = errors.New("database is locked")
	ctx = rssRequest(`{"enabled":false}`, id)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.Empty(t, liveAuditChanges(ctx), "a refused write records nothing")
	store.writeErr = nil

	ctx = rssRequest("", id)
	h.deleteFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	requireSingleAuditChange(t, ctx, "rss_feed.deleted")
}

// TestRSSFeedAuditKeepsOnlyTheURLOrigin pins that a private feed's token, which a feed URL can
// carry in its path as well as in userinfo or the query, never reaches the audit log: the
// snapshots record the scheme and host only, and a URL that does not parse not at all.
func TestRSSFeedAuditKeepsOnlyTheURLOrigin(t *testing.T) {
	srv := newRSSFeedTestServer(t)
	h, _ := newTestRSSFeedsHandler(t, srv, tables.TableRSSFeed{
		ID: 1, Slug: "private", Name: "Private", Source: "custom", Enabled: true,
		URL:     "https://feeds.example.com/private/tok-feed-4f9a/rss?key=q-secret",
		IconURL: "https://cdn.example.com/logos/tok-icon-77c1/logo.png",
	})

	ctx := rssRequest(`{"name":"Renamed"}`, 1)
	h.updateFeed(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	updated := requireSingleAuditChange(t, ctx, "rss_feed.updated")
	for _, snap := range []string{string(updated.Before), string(updated.After)} {
		for _, secret := range []string{"tok-feed-4f9a", "q-secret", "/private", "tok-icon-77c1"} {
			require.NotContains(t, snap, secret, "the audit snapshot carries part of a private feed URL")
		}
	}
	require.Contains(t, string(updated.After), `"url":"https://feeds.example.com"`)
	require.Contains(t, string(updated.After), `"icon_url":"https://cdn.example.com"`)

	require.Equal(t, "<redacted: unparseable url>", auditRSSFeed(&tables.TableRSSFeed{URL: "https://user:p%zztok@feeds.example.com/rss"})["url"])
}
