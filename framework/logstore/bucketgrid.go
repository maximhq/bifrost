package logstore

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// bucketLocationKey is the context key carrying the zone histogram buckets are laid out in.
type bucketLocationKey struct{}

// BucketLocationKey is the context key for the histogram bucket zone; fasthttp handlers set it
// with ctx.SetUserValue(BucketLocationKey, loc), other callers use WithBucketLocation.
var BucketLocationKey any = bucketLocationKey{}

// WithBucketLocation returns ctx with histogram buckets laid out in loc.
func WithBucketLocation(ctx context.Context, loc *time.Location) context.Context {
	return context.WithValue(ctx, BucketLocationKey, loc)
}

// BucketLocation returns the zone histogram buckets are laid out in, UTC when none is set.
func BucketLocation(ctx context.Context) *time.Location {
	if ctx != nil {
		if loc, ok := ctx.Value(BucketLocationKey).(*time.Location); ok && loc != nil {
			return loc
		}
	}
	return time.UTC
}

const (
	secondsPerDay  = 86400
	secondsPerWeek = 7 * secondsPerDay
	// mondayEpoch is 1970-01-05, the first Monday after the epoch, so weekly buckets start on Mondays.
	mondayEpoch = 4 * secondsPerDay
)

// zoneSpan is a UTC offset in effect from a unix second until the next span's start.
type zoneSpan struct {
	from   int64
	offset int64
}

// bucketGrid lays histogram buckets out in a timezone. Buckets of whole days start at local
// midnight (weekly ones on Monday), so a DST day lasts 23 or 25 hours. Shorter buckets keep a
// fixed length, phased so they start on the local hour the window starts in. The SQL from expr
// and the Go keys from timestamps return the same unix second, the UTC instant a bucket starts.
type bucketGrid struct {
	size     int64
	calendar bool
	anchor   int64
	phase    int64
	spans    []zoneSpan // sorted; spans[0] applies to everything before spans[1].from
}

// newBucketGrid returns the grid for size-second buckets over [start, end] in ctx's zone.
func newBucketGrid(ctx context.Context, start, end *time.Time, size int64) bucketGrid {
	return newBucketGridIn(BucketLocation(ctx), start, end, size)
}

func newBucketGridIn(loc *time.Location, start, end *time.Time, size int64) bucketGrid {
	g := bucketGrid{size: size}
	if size <= 0 {
		return g
	}
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now()
	from, to := now.AddDate(-1, 0, 0), now
	if end != nil {
		to = *end
		if start == nil {
			from = to.AddDate(-1, 0, 0)
		}
	}
	if start != nil {
		from = *start
		if end == nil && to.Before(from) {
			to = from
		}
	}
	// Margins cover the bucket holding the window start and wall-clock keys near either edge.
	margin := time.Duration(size+2*secondsPerDay) * time.Second
	g.spans = zoneSpans(loc, from.Add(-margin), to.Add(margin))
	if size%secondsPerDay == 0 {
		g.calendar = true
		if size%secondsPerWeek == 0 {
			g.anchor = mondayEpoch
		}
	} else {
		g.phase = floorMod(g.offsetAt(from.Unix()), size)
	}
	return g
}

// zoneSpans lists the offsets loc uses between from and to.
func zoneSpans(loc *time.Location, from, to time.Time) []zoneSpan {
	t := from.In(loc)
	_, offset := t.Zone()
	spans := []zoneSpan{{from: from.Unix(), offset: int64(offset)}}
	for range 1000 {
		_, next := t.ZoneBounds()
		if next.IsZero() || next.After(to) {
			break
		}
		t = next.In(loc)
		_, offset = t.Zone()
		if int64(offset) != spans[len(spans)-1].offset {
			spans = append(spans, zoneSpan{from: next.Unix(), offset: int64(offset)})
		}
	}
	return spans
}

// isUTC reports whether the grid is the plain epoch grid, so the original SQL can be kept.
func (g bucketGrid) isUTC() bool {
	if len(g.spans) == 0 {
		return true
	}
	if !g.calendar {
		return g.phase == 0
	}
	return len(g.spans) == 1 && g.spans[0].offset == 0 && g.anchor == 0
}

// hourAligned reports whether every bucket boundary is a whole UTC hour, so hourly matview rows
// never straddle two buckets.
func (g bucketGrid) hourAligned() bool {
	if g.isUTC() {
		return g.size%3600 == 0 || 3600%g.size == 0
	}
	if !g.calendar {
		return g.phase%3600 == 0
	}
	for i, s := range g.spans {
		if s.offset%3600 != 0 || (i > 0 && s.from%3600 != 0) {
			return false
		}
	}
	return true
}

func (g bucketGrid) offsetAt(unix int64) int64 {
	off := int64(0)
	for i, s := range g.spans {
		if i > 0 && unix < s.from {
			break
		}
		off = s.offset
	}
	return off
}

// wallToUTC returns the instant a local wall-clock second (unix seconds read in the zone)
// starts at. A wall time repeated when clocks go back maps to its first occurrence; one
// skipped when clocks go forward maps to the transition.
func (g bucketGrid) wallToUTC(wall int64) int64 {
	for i := 1; i < len(g.spans); i++ {
		before, after := g.spans[i-1].offset, g.spans[i].offset
		at := g.spans[i].from
		if wall < at+before {
			return wall - before
		}
		if after > before && wall < at+after {
			return at
		}
	}
	return wall - g.spans[len(g.spans)-1].offset
}

// startOf returns the bucket start of the instant unix. It is the reference for expr.
func (g bucketGrid) startOf(unix int64) int64 {
	switch {
	case g.isUTC():
		return unix - floorMod(unix, g.size)
	case g.calendar:
		wall := unix + g.offsetAt(unix) - g.anchor
		return g.wallToUTC(wall - floorMod(wall, g.size) + g.anchor)
	default:
		shifted := unix + g.phase
		return shifted - floorMod(shifted, g.size) - g.phase
	}
}

// next returns the start of the bucket after the one starting at bucketStart.
func (g bucketGrid) next(bucketStart int64) int64 {
	if !g.calendar || g.isUTC() {
		return bucketStart + g.size
	}
	wall := bucketStart + g.offsetAt(bucketStart)
	// A start moved forward by a skipped midnight reads later than the bucket's wall key.
	wall -= floorMod(wall-g.anchor, secondsPerDay)
	return g.wallToUTC(wall + g.size)
}

// timestamps returns every bucket start from the one holding start through the one holding end.
func (g bucketGrid) timestamps(start, end *time.Time) []int64 {
	if start == nil || end == nil || g.size <= 0 {
		return nil
	}
	endUnix := end.Unix()
	var out []int64
	for ts := g.startOf(start.Unix()); ts <= endUnix; {
		out = append(out, ts)
		next := g.next(ts)
		if next <= ts {
			next = ts + g.size // never loop on a grid that fails to advance
		}
		ts = next
	}
	return out
}

func floorMod(a, b int64) int64 {
	r := a % b
	if r < 0 {
		r += b
	}
	return r
}

// epochSQL returns the column as integer-valued unix seconds in dialect.
func epochSQL(dialect, column string) string {
	switch dialect {
	case "sqlite":
		return fmt.Sprintf("CAST(strftime('%%s', %s) AS INTEGER)", column)
	case "mysql":
		return fmt.Sprintf("UNIX_TIMESTAMP(%s)", column)
	case "clickhouse":
		return fmt.Sprintf("toInt64(toUnixTimestamp(%s))", column)
	default:
		return fmt.Sprintf("EXTRACT(EPOCH FROM %s)", column)
	}
}

// floorSQL rounds the unix-seconds expression x down to a multiple of size, as a BIGINT.
func floorSQL(dialect, x string, size int64) string {
	switch dialect {
	case "sqlite":
		return fmt.Sprintf("((%[1]s) - (((%[1]s) %% %[2]d) + %[2]d) %% %[2]d)", x, size)
	case "mysql":
		return fmt.Sprintf("(FLOOR((%s) / %d) * %d)", x, size, size)
	case "clickhouse":
		return fmt.Sprintf("(intDiv(%s, %d) * %d)", x, size, size)
	default:
		return fmt.Sprintf("CAST(FLOOR((%s) / %d) * %d AS BIGINT)", x, size, size)
	}
}

// expr returns SQL computing the bucket start (unix seconds, UTC) of the timestamp column, the
// same value startOf returns in Go.
func (g bucketGrid) expr(dialect, column string) string {
	if g.isUTC() {
		return utcBucketSQL(dialect, column, g.size)
	}
	epoch := epochSQL(dialect, column)
	if !g.calendar {
		return fmt.Sprintf("(%s - %d)", floorSQL(dialect, fmt.Sprintf("%s + %d", epoch, g.phase), g.size), g.phase)
	}
	offset := fmt.Sprintf("%d", g.spans[0].offset)
	if len(g.spans) > 1 {
		var b strings.Builder
		b.WriteString("(CASE")
		for i := 1; i < len(g.spans); i++ {
			fmt.Fprintf(&b, " WHEN %s < %d THEN %d", epoch, g.spans[i].from, g.spans[i-1].offset)
		}
		fmt.Fprintf(&b, " ELSE %d END)", g.spans[len(g.spans)-1].offset)
		offset = b.String()
	}
	wall := fmt.Sprintf("(%s + %d)", floorSQL(dialect, fmt.Sprintf("%s + %s - %d", epoch, offset, g.anchor), g.size), g.anchor)
	if len(g.spans) == 1 {
		return fmt.Sprintf("(%s - %d)", wall, g.spans[0].offset)
	}
	var b strings.Builder
	b.WriteString("(CASE")
	for i := 1; i < len(g.spans); i++ {
		before, after, at := g.spans[i-1].offset, g.spans[i].offset, g.spans[i].from
		fmt.Fprintf(&b, " WHEN %s < %d THEN %s - %d", wall, at+before, wall, before)
		if after > before {
			fmt.Fprintf(&b, " WHEN %s < %d THEN %d", wall, at+after, at)
		}
	}
	fmt.Fprintf(&b, " ELSE %s - %d END)", wall, g.spans[len(g.spans)-1].offset)
	return b.String()
}

// utcBucketSQL is the epoch-aligned bucket expression the histograms have always used.
func utcBucketSQL(dialect, column string, size int64) string {
	switch dialect {
	case "sqlite":
		return sqliteFloorBucket(column, size)
	case "mysql":
		return fmt.Sprintf("(FLOOR(UNIX_TIMESTAMP(%s) / %d) * %d)", column, size, size)
	case "clickhouse":
		return fmt.Sprintf("toInt64(intDiv(toUnixTimestamp(%s), %d) * %d)", column, size, size)
	default:
		return fmt.Sprintf("CAST(FLOOR(EXTRACT(EPOCH FROM %s) / %d) * %d AS BIGINT)", column, size, size)
	}
}
