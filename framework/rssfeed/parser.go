// Package rssfeed fetches and parses RSS 2.0 and Atom feeds for the dashboard
// news tray. It uses encoding/xml only: the feeds it reads are small, and the
// subset of either format the tray renders (title, link, summary, date, id) is
// narrow enough that a full feed library would be dead weight.
package rssfeed

import (
	"bytes"
	"encoding/xml"
	"errors"
	"html"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

const (
	// MaxItemsPerFeed caps what one feed contributes to the tray.
	MaxItemsPerFeed = 20
	maxSummaryRunes = 280
	maxTitleRunes   = 300
)

// ErrNotAFeed is returned when the document parses as XML but is neither an
// RSS nor an Atom feed (for example an HTML page served at the feed URL).
var ErrNotAFeed = errors.New("document is not an RSS or Atom feed")

// Item is one normalized entry from a feed.
type Item struct {
	GUID        string    `json:"guid"`
	Title       string    `json:"title"`
	Link        string    `json:"link"`
	Summary     string    `json:"summary,omitempty"`
	PublishedAt time.Time `json:"published_at"`
}

type rssDocument struct {
	XMLName xml.Name
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	// RSS 1.0 (RDF) puts items beside the channel rather than inside it.
	Items []rssItem `xml:"item"`
	// Atom entries, when the root element is <feed>.
	Entries []atomEntry `xml:"entry"`
}

type rssItem struct {
	XMLName     xml.Name
	Title       feedText `xml:"title"`
	Link        feedText `xml:"link"`
	GUID        string   `xml:"guid"`
	Description feedText `xml:"description"`
	Content     string   `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	PubDate     string   `xml:"pubDate"`
	DCDate      string   `xml:"http://purl.org/dc/elements/1.1/ date"`
}

type atomEntry struct {
	XMLName   xml.Name
	ID        string     `xml:"id"`
	Title     feedText   `xml:"title"`
	Links     []atomLink `xml:"link"`
	Summary   feedText   `xml:"summary"`
	Content   feedText   `xml:"content"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
}

// feedText collects every child element with one local name. A tag without a
// namespace matches any namespace, so an extension element such as media:title,
// itunes:title or atom:link lands in the same field as the item's own.
type feedText []struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

// split separates the values in the item's own namespace from the extensions'.
func (t feedText) split(space string) (own, extensions []string) {
	for _, element := range t {
		if element.XMLName.Space == space {
			own = append(own, element.Value)
		} else {
			extensions = append(extensions, element.Value)
		}
	}
	return own, extensions
}

// firstText returns the first value that still has text once cleaned, trying the
// groups in order. It cleans no further than that value, since a summary can be
// a whole HTML article.
func firstText(clean func(string) string, groups ...[]string) string {
	for _, group := range groups {
		for _, value := range group {
			if text := clean(value); text != "" {
				return text
			}
		}
	}
	return ""
}

func cleanTitle(value string) string   { return cleanText(value, maxTitleRunes) }
func cleanSummary(value string) string { return cleanText(value, maxSummaryRunes) }

type atomLink struct {
	XMLName xml.Name
	Href    string `xml:"href,attr"`
	Rel     string `xml:"rel,attr"`
}

// Parse decodes an RSS 2.0, RSS 1.0 or Atom document into at most
// MaxItemsPerFeed items, newest first. Entries without a title and a link are
// dropped, since the tray can neither label nor open them.
func Parse(data []byte) ([]Item, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.CharsetReader = charset.NewReaderLabel
	decoder.Strict = false
	decoder.Entity = xml.HTMLEntity
	var doc rssDocument
	if err := decoder.Decode(&doc); err != nil {
		return nil, err
	}
	var items []Item
	switch strings.ToLower(doc.XMLName.Local) {
	case "rss", "rdf":
		raw := doc.Channel.Items
		if len(raw) == 0 {
			raw = doc.Items
		}
		items = make([]Item, 0, len(raw))
		for i := range raw {
			if item, ok := normalizeRSSItem(&raw[i]); ok {
				items = append(items, item)
			}
		}
	case "feed":
		items = make([]Item, 0, len(doc.Entries))
		for i := range doc.Entries {
			if item, ok := normalizeAtomEntry(&doc.Entries[i]); ok {
				items = append(items, item)
			}
		}
	default:
		return nil, ErrNotAFeed
	}
	// Stable so undated items keep document order, which feeds publish newest first.
	sort.SliceStable(items, func(i, j int) bool { return items[i].PublishedAt.After(items[j].PublishedAt) })
	if len(items) > MaxItemsPerFeed {
		items = items[:MaxItemsPerFeed]
	}
	return items, nil
}

func normalizeRSSItem(raw *rssItem) (Item, bool) {
	space := raw.XMLName.Space
	ownLink, extensionLink := raw.Link.split(space)
	link := firstText(strings.TrimSpace, ownLink, extensionLink)
	ownTitle, extensionTitle := raw.Title.split(space)
	title := firstText(cleanTitle, ownTitle, extensionTitle)
	if link == "" || title == "" {
		return Item{}, false
	}
	ownDescription, extensionDescription := raw.Description.split(space)
	summary := firstText(cleanSummary, ownDescription, []string{raw.Content}, extensionDescription)
	guid := strings.TrimSpace(raw.GUID)
	if guid == "" {
		guid = link
	}
	date := raw.PubDate
	if strings.TrimSpace(date) == "" {
		date = raw.DCDate
	}
	return Item{GUID: guid, Title: title, Link: link, Summary: summary, PublishedAt: parseDate(date)}, true
}

func normalizeAtomEntry(raw *atomEntry) (Item, bool) {
	space := raw.XMLName.Space
	link := ""
	for _, l := range raw.Links {
		href := strings.TrimSpace(l.Href)
		if href == "" {
			continue
		}
		if l.XMLName.Space == space && (l.Rel == "" || l.Rel == "alternate") {
			link = href
			break
		}
		if link == "" {
			link = href
		}
	}
	ownTitle, extensionTitle := raw.Title.split(space)
	title := firstText(cleanTitle, ownTitle, extensionTitle)
	if link == "" || title == "" {
		return Item{}, false
	}
	ownSummary, extensionSummary := raw.Summary.split(space)
	ownContent, extensionContent := raw.Content.split(space)
	summary := firstText(cleanSummary, ownSummary, ownContent, extensionSummary, extensionContent)
	guid := strings.TrimSpace(raw.ID)
	if guid == "" {
		guid = link
	}
	date := raw.Published
	if strings.TrimSpace(date) == "" {
		date = raw.Updated
	}
	return Item{GUID: guid, Title: title, Link: link, Summary: summary, PublishedAt: parseDate(date)}, true
}

var (
	tagPattern        = regexp.MustCompile(`(?s)<[^>]*>`)
	whitespacePattern = regexp.MustCompile(`\s+`)
)

// cleanText strips markup and entities from a feed field, collapses whitespace
// and truncates to limit runes. Feed summaries are routinely full HTML
// articles; the tray renders plain text only.
func cleanText(value string, limit int) string {
	value = tagPattern.ReplaceAllString(value, " ")
	value = html.UnescapeString(value)
	value = strings.TrimSpace(whitespacePattern.ReplaceAllString(value, " "))
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

var dateLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC3339,
	time.RFC3339Nano,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"Mon, 02 Jan 2006 15:04:05 GMT",
	"2 Jan 2006 15:04:05 -0700",
	"2006-01-02T15:04:05",
	"2006-01-02",
	// Human-readable dates on HTML news listing pages (see ParseHTMLPage).
	"Jan 2, 2006",
	"January 2, 2006",
	"2 Jan 2006",
	"2 January 2006",
}

// parseDate accepts the RFC 822 variants RSS uses in practice, the RFC 3339
// forms Atom requires, and the plain dates HTML listing pages print. An unparseable date yields the zero time, which sorts
// last rather than failing the whole feed.
func parseDate(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
