package telemetry

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unique"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const groupShards = 256

// metricGroup holds metrics that share one list of label names. It keeps one record per
// combination of label values, with the values stored once and every metric's numbers beside
// them, where a client_golang vector keeps a full copy of the labels per metric. Each metric is
// a prometheus.Collector, so it is registered, scraped and pushed like any other.
type metricGroup struct {
	labels  []string // label names every metric in the group has
	extraAt int      // where a metric's own label values sit among the values a caller passes
	perKey  []int    // labels whose values few records share, by position
	shared  []int    // the other labels, by position
	seed    maphash.Seed
	hash    func(seed maphash.Seed, head, tail []string) uint64
	plain   []*groupMetric // metrics with no labels of their own, in slot order
	slots   int            // value slots a record holds for the plain metrics
	sealed  atomic.Bool    // set by the first record: its slots are sized by then
	shards  [groupShards]groupShard
}

type groupShard struct {
	mu      sync.RWMutex
	records map[uint64]*groupRecord
}

// groupRecord is one combination of label values. The values many records share are packed
// into one string that every record with the same ones points at. The per-key values are packed
// into a string of the record's own, which costs less than a shared copy nothing else uses.
type groupRecord struct {
	shared  unique.Handle[string]
	perKey  string
	next    *groupRecord // another combination with the same hash
	touched atomic.Uint64
	subs    atomic.Pointer[[]*groupSub]
	vals    []atomic.Uint64
}

// groupSub is one series of a metric that has labels of its own.
type groupSub struct {
	metric *groupMetric
	extra  []unique.Handle[string]
	vals   []atomic.Uint64
}

// groupMetric is one metric of a group. A counter takes one value slot. A histogram takes one
// per bucket, the +Inf bucket included, and one for the sum.
type groupMetric struct {
	group  *metricGroup
	name   string
	help   string
	typ    dto.MetricType
	extra  []string  // label names of its own, after the group's
	bounds []float64 // histogram upper bounds
	width  int
	bit    uint64 // plain metric: its bit in a record's touched mask
	offset int    // plain metric: its first slot in a record
	desc   *prometheus.Desc
	pairs  []groupPair // every label in name order, as a scrape lists them
}

// groupPair locates one label's value: in the metric's own values or the record's.
type groupPair struct {
	name  *string
	extra bool
	index int
}

// newMetricGroup returns a group whose metrics all carry labels. extraAt is the position of a
// metric's own label values in the values passed to WithLabelValues. perKey names the labels
// whose values are close to unique per record, such as a virtual key's ID; naming one wrongly
// costs memory, never correctness.
func newMetricGroup(labels []string, extraAt int, perKey ...string) *metricGroup {
	g := &metricGroup{labels: append([]string(nil), labels...), extraAt: extraAt, seed: maphash.MakeSeed(), hash: hashLabelValues}
	for i, name := range g.labels {
		if slices.Contains(perKey, name) {
			g.perKey = append(g.perKey, i)
		} else {
			g.shared = append(g.shared, i)
		}
	}
	for i := range g.shards {
		g.shards[i].records = map[uint64]*groupRecord{}
	}
	return g
}

func hashLabelValues(seed maphash.Seed, head, tail []string) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	for _, part := range [2][]string{head, tail} {
		for _, v := range part {
			h.WriteString(v)
			h.WriteByte(0xff) // not valid in UTF-8, so values cannot run together
		}
	}
	return h.Sum64()
}

// groupCounter is a counter of a group.
type groupCounter struct{ m *groupMetric }

// groupHistogram is a histogram of a group.
type groupHistogram struct{ m *groupMetric }

// NewCounter adds a counter to the group. extra names labels only this metric has.
func (g *metricGroup) NewCounter(name, help string, extra ...string) *groupCounter {
	return &groupCounter{g.add(name, help, dto.MetricType_COUNTER, nil, extra)}
}

// NewHistogram adds a histogram to the group. extra names labels only this metric has.
func (g *metricGroup) NewHistogram(name, help string, buckets []float64, extra ...string) *groupHistogram {
	bounds := append([]float64(nil), buckets...)
	for i, b := range bounds {
		if math.IsNaN(b) || (i > 0 && b <= bounds[i-1]) {
			panic(fmt.Sprintf("histogram %s: buckets are not in strictly increasing order", name))
		}
	}
	if n := len(bounds); n > 0 && math.IsInf(bounds[n-1], +1) {
		bounds = bounds[:n-1] // +Inf is implicit
	}
	return &groupHistogram{g.add(name, help, dto.MetricType_HISTOGRAM, bounds, extra)}
}

func (g *metricGroup) add(name, help string, typ dto.MetricType, bounds []float64, extra []string) *groupMetric {
	if g.sealed.Load() {
		panic(fmt.Sprintf("metric %s added to a group that already holds records", name))
	}
	m := &groupMetric{group: g, name: name, help: help, typ: typ, extra: append([]string(nil), extra...), bounds: bounds, width: 1}
	if typ == dto.MetricType_HISTOGRAM {
		m.width = len(bounds) + 2
	}
	names := make([]string, 0, len(g.labels)+len(extra))
	names = append(append(append(names, g.labels[:g.extraAt]...), m.extra...), g.labels[g.extraAt:]...)
	m.desc = prometheus.NewDesc(name, help, names, nil)
	for i := range g.labels {
		m.pairs = append(m.pairs, groupPair{name: &g.labels[i], index: i})
	}
	for i := range m.extra {
		m.pairs = append(m.pairs, groupPair{name: &m.extra[i], extra: true, index: i})
	}
	sort.Slice(m.pairs, func(i, j int) bool { return *m.pairs[i].name < *m.pairs[j].name })
	if len(extra) == 0 {
		if len(g.plain) == 64 {
			panic("a metric group holds at most 64 metrics without labels of their own")
		}
		m.bit, m.offset = 1<<len(g.plain), g.slots
		g.plain = append(g.plain, m)
		g.slots += m.width
	}
	return m
}

// WithLabelValues returns the counter for one combination of label values, in the order the
// metric declares its labels. It panics on a wrong number of values, as a CounterVec does.
func (c *groupCounter) WithLabelValues(values ...string) groupCounterSeries {
	return groupCounterSeries{&c.m.series(values)[0]}
}

// WithLabelValues returns the histogram for one combination of label values.
func (h *groupHistogram) WithLabelValues(values ...string) groupHistogramSeries {
	return groupHistogramSeries{h.m.bounds, h.m.series(values)}
}

type groupCounterSeries struct{ slot *atomic.Uint64 }

func (s groupCounterSeries) Inc() { s.Add(1) }

// Add adds v, which must not be negative.
func (s groupCounterSeries) Add(v float64) {
	if v < 0 {
		panic("counter cannot decrease in value")
	}
	addFloat(s.slot, v)
}

type groupHistogramSeries struct {
	bounds []float64
	vals   []atomic.Uint64
}

func (s groupHistogramSeries) Observe(v float64) {
	s.vals[sort.SearchFloat64s(s.bounds, v)].Add(1) // the first bound not below v, or +Inf
	addFloat(&s.vals[len(s.bounds)+1], v)
}

func addFloat(slot *atomic.Uint64, v float64) {
	for {
		old := slot.Load()
		if slot.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

// series returns the value slots of m for values, creating the record or series on first use.
// Values are checked only when the series is missing, so one that exists costs no check.
func (m *groupMetric) series(values []string) []atomic.Uint64 {
	g, n := m.group, len(m.extra)
	if len(values) != len(g.labels)+n {
		panic(fmt.Sprintf("metric %s: got %d label values, want %d", m.name, len(values), len(g.labels)+n))
	}
	if vals := m.find(values); vals != nil {
		return vals
	}
	values = validLabelValues(values)
	rec, shard := g.record(values[:g.extraAt], values[g.extraAt+n:])
	if n == 0 {
		if rec.touched.Load()&m.bit == 0 {
			rec.touched.Or(m.bit)
		}
		return rec.vals[m.offset : m.offset+m.width]
	}
	extra := values[g.extraAt : g.extraAt+n]
	if s := rec.sub(m, extra); s != nil {
		return s.vals
	}
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if s := rec.sub(m, extra); s != nil {
		return s.vals
	}
	s := &groupSub{metric: m, extra: make([]unique.Handle[string], len(extra)), vals: make([]atomic.Uint64, m.width)}
	for i, v := range extra {
		s.extra[i] = unique.Make(v)
	}
	var subs []*groupSub
	if cur := rec.subs.Load(); cur != nil {
		subs = append(subs, *cur...)
	}
	subs = append(subs, s)
	rec.subs.Store(&subs) // a new slice, so a reader's copy never changes under it
	return s.vals
}

// find returns the value slots of m for values, or nil when the series does not exist yet.
func (m *groupMetric) find(values []string) []atomic.Uint64 {
	g, n := m.group, len(m.extra)
	head, tail := values[:g.extraAt], values[g.extraAt+n:]
	h := g.hash(g.seed, head, tail)
	shard := &g.shards[h%groupShards]
	shard.mu.RLock()
	rec := shard.records[h].find(g, head, tail)
	shard.mu.RUnlock()
	if rec == nil {
		return nil
	}
	if n == 0 {
		if rec.touched.Load()&m.bit == 0 {
			return nil
		}
		return rec.vals[m.offset : m.offset+m.width]
	}
	if s := rec.sub(m, values[g.extraAt:g.extraAt+n]); s != nil {
		return s.vals
	}
	return nil
}

// validLabelValues returns values with every byte sequence that is not valid UTF-8 replaced, as
// the exposition formats require. It returns values itself when there is nothing to replace.
func validLabelValues(values []string) []string {
	if !slices.ContainsFunc(values, func(v string) bool { return !utf8.ValidString(v) }) {
		return values
	}
	valid := make([]string, len(values))
	for i, v := range values {
		valid[i] = strings.ToValidUTF8(v, "\ufffd")
	}
	return valid
}

func (r *groupRecord) sub(m *groupMetric, extra []string) *groupSub {
	cur := r.subs.Load()
	if cur == nil {
		return nil
	}
	for _, s := range *cur {
		if s.metric == m && slices.EqualFunc(s.extra, extra, func(h unique.Handle[string], v string) bool { return h.Value() == v }) {
			return s
		}
	}
	return nil
}

// record returns the record for the label values head followed by tail.
func (g *metricGroup) record(head, tail []string) (*groupRecord, *groupShard) {
	h := g.hash(g.seed, head, tail)
	shard := &g.shards[h%groupShards]
	shard.mu.RLock()
	rec := shard.records[h].find(g, head, tail)
	shard.mu.RUnlock()
	if rec != nil {
		return rec, shard
	}
	shard.mu.Lock()
	defer shard.mu.Unlock()
	first := shard.records[h]
	if rec := first.find(g, head, tail); rec != nil {
		return rec, shard
	}
	g.sealed.Store(true)
	rec = &groupRecord{
		shared: unique.Make(packValues(g.shared, head, tail)),
		perKey: packValues(g.perKey, head, tail),
		next:   first,
		vals:   make([]atomic.Uint64, g.slots),
	}
	shard.records[h] = rec
	return rec, shard
}

// packValues joins the values of the labels at positions into one string, each preceded by its
// length, so any bytes a value holds stay inside it.
func packValues(positions []int, head, tail []string) string {
	var buf []byte
	for _, i := range positions {
		v := labelValue(head, tail, i)
		buf = binary.AppendUvarint(buf, uint64(len(v)))
		buf = append(buf, v...)
	}
	return string(buf)
}

// nextValue returns the first value of packed and what follows it.
func nextValue(packed string) (value, rest string) {
	var n, shift uint64
	for i := 0; i < len(packed); i++ {
		b := packed[i]
		n |= uint64(b&0x7f) << shift
		if b < 0x80 {
			return packed[i+1 : i+1+int(n)], packed[i+1+int(n):]
		}
		shift += 7
	}
	return "", ""
}

// labelValue is the value of label i among head followed by tail.
func labelValue(head, tail []string, i int) string {
	if i < len(head) {
		return head[i]
	}
	return tail[i-len(head)]
}

func (r *groupRecord) find(g *metricGroup, head, tail []string) *groupRecord {
	for ; r != nil; r = r.next {
		if r.equal(g, head, tail) {
			return r
		}
	}
	return nil
}

// equal reports whether r holds the label values head followed by tail. The per-key values
// are compared first: they are the ones that differ between records.
func (r *groupRecord) equal(g *metricGroup, head, tail []string) bool {
	return packedEqual(r.perKey, g.perKey, head, tail) && packedEqual(r.shared.Value(), g.shared, head, tail)
}

func packedEqual(packed string, positions []int, head, tail []string) bool {
	var v string
	for _, i := range positions {
		if v, packed = nextValue(packed); v != labelValue(head, tail, i) {
			return false
		}
	}
	return true
}

// values writes the record's value for every label of the group into dst, by label position.
func (r *groupRecord) values(g *metricGroup, dst []string) {
	for _, part := range [2]struct {
		packed    string
		positions []int
	}{{r.perKey, g.perKey}, {r.shared.Value(), g.shared}} {
		packed := part.packed
		for _, i := range part.positions {
			dst[i], packed = nextValue(packed)
		}
	}
}

func (c *groupCounter) Describe(ch chan<- *prometheus.Desc)   { ch <- c.m.desc }
func (c *groupCounter) Collect(ch chan<- prometheus.Metric)   { c.m.collect(ch) }
func (h *groupHistogram) Describe(ch chan<- *prometheus.Desc) { ch <- h.m.desc }
func (h *groupHistogram) Collect(ch chan<- prometheus.Metric) { h.m.collect(ch) }

// collect sends every series of m. A shard is locked only while its records are listed.
func (m *groupMetric) collect(ch chan<- prometheus.Metric) {
	var recs []*groupRecord
	for i := range m.group.shards {
		shard := &m.group.shards[i]
		recs = recs[:0]
		shard.mu.RLock()
		for _, rec := range shard.records {
			for ; rec != nil; rec = rec.next {
				recs = append(recs, rec)
			}
		}
		shard.mu.RUnlock()
		for _, rec := range recs {
			if len(m.extra) == 0 {
				if rec.touched.Load()&m.bit != 0 {
					ch <- &groupSeries{m: m, rec: rec}
				}
				continue
			}
			if subs := rec.subs.Load(); subs != nil {
				for _, s := range *subs {
					if s.metric == m {
						ch <- &groupSeries{m: m, rec: rec, sub: s}
					}
				}
			}
		}
	}
}

// groupSeries is one series of a metric as a scrape sees it.
type groupSeries struct {
	m   *groupMetric
	rec *groupRecord
	sub *groupSub
}

func (s *groupSeries) Desc() *prometheus.Desc { return s.m.desc }

func (s *groupSeries) Write(out *dto.Metric) error {
	m := s.m
	vals := s.rec.vals[m.offset : m.offset+m.width]
	if s.sub != nil {
		vals = s.sub.vals
	}
	// One slice holds the record's values by label position, then the pairs' values in name order.
	nGroup := len(m.group.labels)
	pairs, values := make([]dto.LabelPair, len(m.pairs)), make([]string, nGroup+len(m.pairs))
	s.rec.values(m.group, values[:nGroup])
	out.Label = make([]*dto.LabelPair, len(m.pairs))
	for i, p := range m.pairs {
		v := &values[nGroup+i]
		if p.extra {
			*v = s.sub.extra[p.index].Value()
		} else {
			*v = values[p.index]
		}
		pairs[i].Name, pairs[i].Value = p.name, v
		out.Label[i] = &pairs[i]
	}
	if m.typ == dto.MetricType_COUNTER {
		v := math.Float64frombits(vals[0].Load())
		out.Counter = &dto.Counter{Value: &v}
		return nil
	}
	// The count is the buckets added up, so it always agrees with them.
	n := len(m.bounds)
	buckets, counts := make([]dto.Bucket, n), make([]uint64, n+1)
	hist := &dto.Histogram{Bucket: make([]*dto.Bucket, n)}
	var total uint64
	for i := range n {
		total += vals[i].Load()
		counts[i] = total
		buckets[i].CumulativeCount, buckets[i].UpperBound = &counts[i], &m.bounds[i]
		hist.Bucket[i] = &buckets[i]
	}
	counts[n] = total + vals[n].Load()
	sum := math.Float64frombits(vals[n+1].Load())
	hist.SampleCount, hist.SampleSum = &counts[n], &sum
	out.Histogram = hist
	return nil
}

// DeletePartialMatch removes every series of the group whose labels hold the given values, and
// returns how many records went. A group keeps one record per label combination for all its
// metrics, so the whole record goes, not only this metric's series; a caller deleting by a
// label every metric of the group has gets what it asks for from any one of them.
func (c *groupCounter) DeletePartialMatch(match prometheus.Labels) int {
	return c.m.group.deleteMatching(match)
}

// DeletePartialMatch is groupCounter.DeletePartialMatch for a histogram.
func (h *groupHistogram) DeletePartialMatch(match prometheus.Labels) int {
	return h.m.group.deleteMatching(match)
}

// deleteMatching drops every record whose label values equal match. A label the group does not
// have matches nothing. A writer that already holds a removed record's slots keeps writing into
// them unseen, as with a client_golang vector.
func (g *metricGroup) deleteMatching(match prometheus.Labels) int {
	type want struct {
		index int
		value string
	}
	var wants []want
	for name, value := range match {
		i := slices.Index(g.labels, name)
		if i < 0 {
			return 0
		}
		wants = append(wants, want{i, value})
	}
	if len(wants) == 0 {
		return 0
	}
	return g.deleteWhere(func(values []string) bool {
		for _, w := range wants {
			if values[w.index] != w.value {
				return false
			}
		}
		return true
	})
}

// deleteLabelValues drops every record whose value of the named label is in set, in one walk of
// the group however many values the set holds.
func (g *metricGroup) deleteLabelValues(name string, set map[string]struct{}) int {
	i := slices.Index(g.labels, name)
	if i < 0 || len(set) == 0 {
		return 0
	}
	return g.deleteWhere(func(values []string) bool {
		_, ok := set[values[i]]
		return ok
	})
}

// deleteWhere drops every record whose label values match reports true for, and returns how many
// went. The slice match receives is reused between calls.
func (g *metricGroup) deleteWhere(match func(values []string) bool) int {
	deleted := 0
	dst := make([]string, len(g.labels))
	matches := func(r *groupRecord) bool {
		r.values(g, dst)
		return match(dst)
	}
	for i := range g.shards {
		shard := &g.shards[i]
		shard.mu.Lock()
		for h, head := range shard.records {
			var kept, tail *groupRecord
			for r := head; r != nil; r = r.next {
				if matches(r) {
					deleted++
					continue
				}
				if tail == nil {
					kept = r
				} else {
					tail.next = r
				}
				tail = r
			}
			if tail != nil {
				tail.next = nil
			}
			if kept == nil {
				delete(shard.records, h)
			} else if kept != head {
				shard.records[h] = kept
			}
		}
		shard.mu.Unlock()
	}
	return deleted
}
