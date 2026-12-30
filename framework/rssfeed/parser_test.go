package rssfeed

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const rss2Fixture = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:dc="http://purl.org/dc/elements/1.1/">
<channel>
  <title>Example</title>
  <item>
    <title>Older post</title>
    <link>https://example.com/older</link>
    <guid isPermaLink="false">older-1</guid>
    <description>&lt;p&gt;Hello &amp;amp; &lt;b&gt;welcome&lt;/b&gt;&lt;/p&gt;</description>
    <pubDate>Mon, 02 Jan 2006 15:04:05 GMT</pubDate>
  </item>
  <item>
    <title><![CDATA[Newer <em>post</em>]]></title>
    <link>https://example.com/newer</link>
    <content:encoded><![CDATA[<p>Body only in content</p>]]></content:encoded>
    <dc:date>2024-05-01T10:00:00Z</dc:date>
  </item>
  <item>
    <title>No link is dropped</title>
  </item>
</channel>
</rss>`

const atomFixture = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Releases</title>
  <entry>
    <id>tag:github.com,2008:v1</id>
    <title>v1.0.0</title>
    <link rel="alternate" type="text/html" href="https://example.com/v1"/>
    <updated>2024-01-01T00:00:00Z</updated>
    <content type="html">&lt;h2&gt;Changes&lt;/h2&gt;</content>
  </entry>
  <entry>
    <id>tag:github.com,2008:v2</id>
    <title>v2.0.0</title>
    <link rel="self" href="https://example.com/self"/>
    <link href="https://example.com/v2"/>
    <published>2024-06-01T00:00:00+02:00</published>
    <summary>Second release</summary>
  </entry>
</feed>`

func TestParseRSS2(t *testing.T) {
	items, err := Parse([]byte(rss2Fixture))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items (linkless one dropped), got %d", len(items))
	}
	newer, older := items[0], items[1]
	if newer.Title != "Newer post" || newer.Link != "https://example.com/newer" || newer.GUID != "https://example.com/newer" {
		t.Errorf("newer item not normalized: %+v", newer)
	}
	if newer.Summary != "Body only in content" {
		t.Errorf("expected content:encoded fallback, got %q", newer.Summary)
	}
	if !newer.PublishedAt.Equal(time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("dc:date not parsed: %v", newer.PublishedAt)
	}
	if older.GUID != "older-1" || older.Summary != "Hello & welcome" {
		t.Errorf("older item not normalized: %+v", older)
	}
	if !older.PublishedAt.Equal(time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)) {
		t.Errorf("pubDate not parsed: %v", older.PublishedAt)
	}
}

func TestParseAtom(t *testing.T) {
	items, err := Parse([]byte(atomFixture))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].Title != "v2.0.0" || items[0].Link != "https://example.com/v2" || items[0].Summary != "Second release" {
		t.Errorf("v2 entry not normalized (self link must be skipped): %+v", items[0])
	}
	if items[1].Link != "https://example.com/v1" || items[1].Summary != "Changes" || items[1].GUID != "tag:github.com,2008:v1" {
		t.Errorf("v1 entry not normalized: %+v", items[1])
	}
	if !items[0].PublishedAt.Equal(time.Date(2024, 5, 31, 22, 0, 0, 0, time.UTC)) {
		t.Errorf("published offset not normalized to UTC: %v", items[0].PublishedAt)
	}
}

// Podcast and media feeds repeat title, link and description under their own
// namespaces inside each item. Those must not replace the item's own values.
func TestParseIgnoresExtensionElementsWithTheSameName(t *testing.T) {
	const namespaces = `xmlns:media="http://search.yahoo.com/mrss/" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:atom="http://www.w3.org/2005/Atom"`
	for _, tc := range []struct {
		name, feed string
		want       Item
	}{
		{
			name: "rss 2.0",
			feed: `<rss version="2.0" ` + namespaces + `><channel><item>
				<title>Own title</title><link>https://example.com/a</link><description>Own text</description>
				<itunes:title>Short title</itunes:title><atom:link href="https://example.com/a.json" rel="alternate"/>
				<media:title>photo.jpg</media:title><media:description>A photo</media:description>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Own title", Link: "https://example.com/a", Summary: "Own text"},
		},
		{
			name: "extension element first",
			feed: `<rss version="2.0" ` + namespaces + `><channel><item>
				<media:title>photo.jpg</media:title><title>Own title</title><link>https://example.com/a</link>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Own title", Link: "https://example.com/a"},
		},
		{
			name: "rss 1.0",
			feed: `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/" ` + namespaces + `><item>
				<title>Own title</title><link>https://example.com/a</link><media:title>photo.jpg</media:title>
			</item></rdf:RDF>`,
			want: Item{GUID: "https://example.com/a", Title: "Own title", Link: "https://example.com/a"},
		},
		{
			name: "atom",
			feed: `<feed xmlns="http://www.w3.org/2005/Atom" ` + namespaces + `><entry>
				<id>1</id><title>Own title</title><media:link href="https://example.com/photo"/>
				<link href="https://example.com/a"/><content>Own text</content>
				<media:title>photo.jpg</media:title><media:content url="https://example.com/photo.jpg"/>
			</entry></feed>`,
			want: Item{GUID: "1", Title: "Own title", Link: "https://example.com/a", Summary: "Own text"},
		},
		{
			name: "own body before an extension summary",
			feed: `<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" ` + namespaces + `><channel><item>
				<title>Own title</title><link>https://example.com/a</link>
				<content:encoded>Own text</content:encoded><media:description>A photo</media:description>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Own title", Link: "https://example.com/a", Summary: "Own text"},
		},
		{
			name: "blank own elements",
			feed: `<rss version="2.0" ` + namespaces + `><channel><item>
				<title/><link>https://example.com/a</link><description> </description>
				<media:title>Media title</media:title><media:description>Media text</media:description>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Media title", Link: "https://example.com/a", Summary: "Media text"},
		},
		{
			name: "own elements with markup only",
			feed: `<rss version="2.0" ` + namespaces + `><channel><item>
				<title>&lt;br&gt;</title><link>https://example.com/a</link><description><![CDATA[<img src="a.jpg"/>]]></description>
				<media:title>Media title</media:title><media:description>Media text</media:description>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Media title", Link: "https://example.com/a", Summary: "Media text"},
		},
		{
			name: "only an extension title",
			feed: `<rss version="2.0" ` + namespaces + `><channel><item>
				<link>https://example.com/a</link><media:title>Media title</media:title>
			</item></channel></rss>`,
			want: Item{GUID: "https://example.com/a", Title: "Media title", Link: "https://example.com/a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, err := Parse([]byte(tc.feed))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("expected 1 item, got %d", len(items))
			}
			if items[0] != tc.want {
				t.Errorf("got %+v, want %+v", items[0], tc.want)
			}
		})
	}
}

// BenchmarkParse covers the common feed, with only its own elements, for a short
// summary and for one that is a whole HTML article.
func BenchmarkParse(b *testing.B) {
	for _, size := range []struct {
		name       string
		paragraphs int
	}{{"short summary", 1}, {"article summary", 5000}} {
		b.Run(size.name, func(b *testing.B) {
			body := strings.Repeat("<p>Some <b>feed</b> text &amp; more.</p>", size.paragraphs)
			feed := []byte(`<rss version="2.0"><channel><item><title>Own title</title><link>https://example.com/a</link>` +
				`<description><![CDATA[` + body + `]]></description></item></channel></rss>`)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Parse(feed); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestParseRejectsNonFeeds(t *testing.T) {
	if _, err := Parse([]byte(`<!DOCTYPE html><html><body>nope</body></html>`)); !errors.Is(err, ErrNotAFeed) {
		t.Errorf("html page: expected ErrNotAFeed, got %v", err)
	}
	if _, err := Parse([]byte(`not xml at all`)); err == nil {
		t.Error("garbage: expected an error")
	}
}

func TestParseCapsItemsAndTruncatesSummary(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<rss version="2.0"><channel>`)
	for i := 0; i < MaxItemsPerFeed+5; i++ {
		fmt.Fprintf(&b, `<item><title>t%d</title><link>https://example.com/%d</link><description>%s</description></item>`, i, i, strings.Repeat("word ", 200))
	}
	b.WriteString(`</channel></rss>`)
	items, err := Parse([]byte(b.String()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(items) != MaxItemsPerFeed {
		t.Errorf("expected cap of %d items, got %d", MaxItemsPerFeed, len(items))
	}
	if items[0].Title != "t0" {
		t.Errorf("undated items must keep document order, first was %q", items[0].Title)
	}
	if n := len([]rune(items[0].Summary)); n > maxSummaryRunes || !strings.HasSuffix(items[0].Summary, "…") {
		t.Errorf("summary not truncated: %d runes", n)
	}
}

func TestParseDateFormats(t *testing.T) {
	want := time.Date(2024, 3, 5, 8, 9, 10, 0, time.UTC)
	for _, value := range []string{
		"Tue, 05 Mar 2024 08:09:10 +0000",
		"Tue, 5 Mar 2024 08:09:10 +0000",
		"Tue, 05 Mar 2024 08:09:10 GMT",
		"2024-03-05T08:09:10Z",
		"2024-03-05T09:09:10+01:00",
	} {
		if got := parseDate(value); !got.Equal(want) {
			t.Errorf("parseDate(%q) = %v, want %v", value, got, want)
		}
	}
	if got := parseDate("sometime last week"); !got.IsZero() {
		t.Errorf("unparseable date should be zero, got %v", got)
	}
}
