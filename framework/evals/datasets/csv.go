package datasets

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/maximhq/bifrost/framework/evals"
)

// bufferPool holds the scratch buffers import and export build each row in, so a
// 50,000 row file does not allocate a buffer per row.
var bufferPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// getBuffer takes an empty buffer from the pool.
func getBuffer() *bytes.Buffer {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// putBuffer returns a buffer to the pool.
func putBuffer(buf *bytes.Buffer) {
	// A buffer that grew for one huge cell is not worth keeping around.
	if buf.Cap() <= 1<<20 {
		bufferPool.Put(buf)
	}
}

// NewCSVReader reads CSV the way spreadsheets write it: an optional byte order mark,
// quoted fields with embedded newlines, and rows of uneven length. A record with more than
// maxImportFields fields fails with errTooManyFields as it is read, before the parser
// splits it. The record slice is reused between reads, so a caller must not keep it.
func NewCSVReader(r io.Reader) *csv.Reader {
	reader, _ := newTrackedCSVReader(r, false)
	return reader
}

// newTrackedCSVReader is NewCSVReader that can also return the quoteTracker fed the bytes
// the parser reads, after the byte order mark. With track false the tracker still bounds
// the fields of a record, but is not returned.
func newTrackedCSVReader(r io.Reader, track bool) (*csv.Reader, *quoteTracker) {
	buffered := bufio.NewReaderSize(r, 64<<10)
	var source io.Reader = buffered
	head, err := buffered.Peek(3)
	switch {
	case err == nil && bytes.Equal(head, []byte{0xEF, 0xBB, 0xBF}):
		_, _ = buffered.Discard(3)
	case err != nil && !errors.Is(err, io.EOF):
		// Peek hands the read error over and forgets it, so the bytes it buffered would read
		// as a whole file. They are read first, and then the error.
		source = io.MultiReader(io.LimitReader(buffered, int64(buffered.Buffered())), errorReader{err})
	}
	tracker := &quoteTracker{r: source, maxFields: maxImportFields}
	reader := csv.NewReader(tracker)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	reader.ReuseRecord = true
	if !track {
		return reader, nil
	}
	return reader, tracker
}

// errTooManyFields is returned for a CSV record with more than maxImportFields fields.
var errTooManyFields = invalid("a CSV record has more than %d fields", maxImportFields)

// errorReader fails every read with err.
type errorReader struct{ err error }

// Read fails with the reader's error.
func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// quoteState is where a quoteTracker stands in the CSV grammar.
type quoteState uint8

const (
	quoteFieldStart    quoteState = iota // at the start of a field
	quoteUnquoted                        // inside a field that did not open with a quote
	quoteQuoted                          // inside a quoted field
	quoteQuoteInQuoted                   // just after a quote inside a quoted field
	quoteCRAfterQuote                    // a carriage return right after that quote
)

// quoteTracker follows the quoting of the bytes read through it the way encoding/csv
// lexes them with LazyQuotes. The parser returns a field cut by the end of the input
// inside its quotes as if it were closed; the tracker's state at the end says whether
// that happened. Counting quotes cannot tell, because a lazy bare quote in an unquoted
// field (5" screen) is valid and makes the count odd. It also counts the field breaks of
// the record being read, and fails the read that takes a record past maxFields, so the
// parser never splits a record that wide.
type quoteTracker struct {
	r         io.Reader
	state     quoteState
	fields    int // field breaks seen in the current record
	maxFields int
}

// Read reads from the wrapped reader and follows the quotes in what it read.
func (q *quoteTracker) Read(p []byte) (int, error) {
	n, err := q.r.Read(p)
	for _, c := range p[:n] {
		if c == '\n' && q.state != quoteQuoted {
			q.fields = 0
		}
		switch q.state {
		case quoteFieldStart:
			switch c {
			case '"':
				q.state = quoteQuoted
			case ',':
				q.fields++
			case '\n':
			default:
				q.state = quoteUnquoted
			}
		case quoteUnquoted:
			if c == ',' {
				q.fields++
			}
			if c == ',' || c == '\n' {
				q.state = quoteFieldStart
			}
		case quoteQuoted:
			if c == '"' {
				q.state = quoteQuoteInQuoted
			}
		case quoteQuoteInQuoted:
			switch c {
			case '"':
				q.state = quoteQuoted
			case ',':
				q.fields++
				q.state = quoteFieldStart
			case '\n':
				q.state = quoteFieldStart
			case '\r':
				q.state = quoteCRAfterQuote
			default:
				q.state = quoteQuoted // a lazy quote inside the field
			}
		case quoteCRAfterQuote:
			// The parser turns only a CR before the line feed into a line end, so a CR
			// followed by anything else leaves the quote lazy and the field open.
			switch c {
			case '\n':
				q.state = quoteFieldStart
			case '"':
				q.state = quoteQuoteInQuoted
			default:
				q.state = quoteQuoted
			}
		}
		if q.fields >= q.maxFields {
			return 0, errTooManyFields
		}
	}
	return n, err
}

// insideQuotes reports whether the bytes read so far end inside a quoted field. A CR
// pending after a closing quote at the end reads as closed, as the parser drops a final CR.
func (q *quoteTracker) insideQuotes() bool {
	return q.state == quoteQuoted
}

// normalizeNewlines turns each CRLF into a line feed, as a CSV reader does inside a
// field, so a header read back from a file compares equal to the column name it came from.
func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// normalizeHeader folds a header or column name for matching: case, spaces,
// underscores and hyphens do not count.
func normalizeHeader(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(normalizeNewlines(name))) {
		if r == ' ' || r == '_' || r == '-' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// csvHeader writes a column name as a CSV header field: as evals.CSVCell does, and a name
// that starts with a quote gets one more, so that the names -id and '-id stay two headers
// ('-id, and -id behind two quotes) and unescapeCSVCell gives each its own name back.
func csvHeader(name string) string {
	if strings.HasPrefix(name, "'") {
		return "'" + name
	}
	return evals.CSVCell(name)
}

// unescapeCSVCell undoes csvHeader: a value that starts with a quote followed by =, +, -,
// @ (or their full-width forms), a tab, a carriage return, a line feed or another quote
// loses the first quote. It is applied to header fields only, so a column exported as CSV
// maps back on import; cells stay as imported.
func unescapeCSVCell(s string) string {
	if len(s) >= 2 && s[0] == '\'' && (s[1] == '\'' || evals.CSVFormulaStart(s[1:])) {
		return s[1:]
	}
	return s
}

// SuggestMapping matches CSV header fields to dataset columns by name, and then by
// type name. It returns, for each header index, the column ID or "" when none fits.
// A header that equals a column name is matched first. The rest match by normalized
// name only when one column has that normalized name; a name two columns share
// (customer-id and customer_id) leaves the header unmapped, and so does a type name two
// columns share (two file columns). A column is used once.
func SuggestMapping(header []string, columns []Column) []string {
	exact := make(map[string]string, len(columns))
	ambiguousExact := make(map[string]struct{})
	byName := make(map[string]string, len(columns))
	ambiguous := make(map[string]struct{})
	byType := make(map[string]string, len(columns))
	ambiguousType := make(map[string]struct{})
	for _, column := range columns {
		exactKey := normalizeNewlines(column.Name)
		if other, seen := exact[exactKey]; seen && other != column.ID {
			ambiguousExact[exactKey] = struct{}{}
		}
		exact[exactKey] = column.ID
		key := normalizeHeader(column.Name)
		if other, seen := byName[key]; seen && other != column.ID {
			ambiguous[key] = struct{}{}
		}
		byName[key] = column.ID
		if column.Type != ColumnVariable {
			typeKey := normalizeHeader(string(column.Type))
			if other, seen := byType[typeKey]; seen && other != column.ID {
				ambiguousType[typeKey] = struct{}{}
			}
			byType[typeKey] = column.ID
		}
	}
	mapping := make([]string, len(header))
	used := make(map[string]struct{}, len(header))
	claim := func(i int, id string) {
		if _, taken := used[id]; taken {
			return
		}
		used[id] = struct{}{}
		mapping[i] = id
	}
	// A header can name a column as written ('-id) and another as Bifrost exports it ('-id
	// for -id). A header with two such columns is unclear: it takes the one still free once
	// another header takes the other, repeated until no unclear header is left with only one
	// free column, since each claim can leave another header with one. resolveUnclear runs
	// after each pass, so a column a later pass takes still settles an earlier unclear header.
	// A header whose two columns are both still free is left unmapped, as is any later match.
	unclear := make([]bool, len(header))
	candidates := make([][]string, len(header))
	resolveUnclear := func() {
		for forced := true; forced; {
			forced = false
			for i := range header {
				if !unclear[i] || mapping[i] != "" {
					continue
				}
				free := slices.DeleteFunc(slices.Clone(candidates[i]), func(id string) bool { _, taken := used[id]; return taken })
				if len(free) < 2 {
					unclear[i] = false
				}
				if len(free) == 1 {
					claim(i, free[0])
					forced = true
				}
			}
		}
	}
	// match claims, for each header not yet mapped or unclear, its one candidate, and marks
	// a header with several unclear.
	match := func(candidatesOf func(field string) []string) {
		for i, field := range header {
			if mapping[i] != "" || unclear[i] {
				continue
			}
			switch ids := candidatesOf(field); {
			case len(ids) == 1:
				claim(i, ids[0])
			case len(ids) > 1:
				candidates[i] = ids
				unclear[i] = true
			}
		}
		resolveUnclear()
	}
	// readings returns the distinct IDs that index gives a header as written and as decoded.
	readings := func(field string, index map[string]string, key func(string) string, skip map[string]struct{}) []string {
		var ids []string
		field = strings.TrimSpace(normalizeNewlines(field))
		for _, spelling := range []string{field, unescapeCSVCell(field)} {
			k := key(strings.TrimSpace(spelling))
			if _, skipped := skip[k]; skipped {
				continue
			}
			if id, ok := index[k]; ok && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		return ids
	}
	exactIDs := func(field string) []string {
		return readings(field, exact, func(s string) string { return s }, ambiguousExact)
	}
	// A header that equals a column name, with no other column under its decoded reading,
	// takes it before any header that names that column only once decoded. A literal that
	// names several columns is not claimed: the one candidate left is its decoded reading.
	for i, field := range header {
		literal := strings.TrimSpace(normalizeNewlines(field))
		if _, ambiguous := ambiguousExact[literal]; ambiguous {
			continue
		}
		if id, ok := exact[literal]; ok {
			if ids := exactIDs(field); len(ids) == 1 && ids[0] == id {
				claim(i, id)
			}
		}
	}
	match(exactIDs)
	// Names win over type names across all headers: every header is matched by
	// normalized name before any is matched by type name, so header order cannot
	// let a type name take the column a later header names.
	match(func(field string) []string { return readings(field, byName, normalizeHeader, ambiguous) })
	for i, field := range header {
		if mapping[i] != "" || unclear[i] {
			continue
		}
		key := normalizeHeader(unescapeCSVCell(strings.TrimSpace(field)))
		if _, named := byName[key]; named {
			continue
		}
		if _, unclear := ambiguousType[key]; unclear {
			continue
		}
		if id, ok := byType[key]; ok {
			claim(i, id)
		}
	}
	// A type name can take the column an unclear header was left without a rival for.
	resolveUnclear()
	return mapping
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string. It exists so a row's cells can be
// written into a pooled buffer without an allocation per cell.
func appendJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			buf.WriteString(s[start:i])
			switch c {
			case '"', '\\':
				buf.WriteByte('\\')
				buf.WriteByte(c)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				buf.WriteByte(hexDigits[c>>4])
				buf.WriteByte(hexDigits[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf.WriteString(s[start:i])
			buf.WriteString(`�`)
			i += size
			start = i
			continue
		}
		i += size
	}
	buf.WriteString(s[start:])
	buf.WriteByte('"')
}

// EncodeCells writes the cells JSON object for one row: column ID to value, in the
// order given, leaving out empty values. ids and values run in parallel; an entry
// with an empty ID is skipped.
func EncodeCells(buf *bytes.Buffer, ids, values []string) {
	buf.WriteByte('{')
	first := true
	for i, id := range ids {
		if id == "" || i >= len(values) || values[i] == "" {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		appendJSONString(buf, id)
		buf.WriteByte(':')
		appendJSONString(buf, values[i])
	}
	buf.WriteByte('}')
}

// EncodeCellsMap is EncodeCells for a map, written in column order so the stored
// JSON is the same for the same row every time.
func EncodeCellsMap(columns []Column, cells map[string]string) string {
	buf := getBuffer()
	defer putBuffer(buf)
	buf.WriteByte('{')
	first := true
	for _, column := range columns {
		value := cells[column.ID]
		if value == "" {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		appendJSONString(buf, column.ID)
		buf.WriteByte(':')
		appendJSONString(buf, value)
	}
	buf.WriteByte('}')
	return buf.String()
}

// Export formats.
const (
	FormatCSV   = "csv"
	FormatJSONL = "jsonl"
)

// RowWriter writes dataset rows to a stream as CSV or JSONL. It keeps one record
// slice and one buffer for the whole export.
type RowWriter struct {
	columns []Column
	format  string
	out     io.Writer
	csv     *csv.Writer
	record  []string
	cells   map[string]string
}

// CheckExportColumns refuses a CSV export of no columns: its header and every row would be
// an empty record, which CSV readers skip, so the file would read back as holding nothing.
// It also refuses two columns whose headers read back as the same name, since a CSV reader
// turns a carriage return before a line feed inside a quoted field into a line feed alone.
// JSONL writes such a row as an empty object and keeps column names as stored.
func CheckExportColumns(format string, columns []Column) error {
	if format != FormatCSV {
		return nil
	}
	if len(columns) == 0 {
		return invalid("a dataset with no columns cannot be exported as CSV; export it as JSONL")
	}
	seen := make(map[string]string, len(columns))
	for _, column := range columns {
		header := strings.ReplaceAll(csvHeader(column.Name), "\r\n", "\n")
		if first, dup := seen[header]; dup {
			return invalid("columns %q and %q read back as the same CSV header; export it as JSONL", first, column.Name)
		}
		seen[header] = column.Name
	}
	return nil
}

// NewRowWriter returns a writer for the given columns. For CSV it writes the header.
func NewRowWriter(out io.Writer, format string, columns []Column) (*RowWriter, error) {
	if err := CheckExportColumns(format, columns); err != nil {
		return nil, err
	}
	w := &RowWriter{columns: columns, format: format, out: out, cells: make(map[string]string, len(columns))}
	switch format {
	case FormatCSV:
		w.csv = csv.NewWriter(out)
		w.record = make([]string, len(columns))
		for i, column := range columns {
			w.record[i] = csvHeader(column.Name)
		}
		if err := w.writeHeader(); err != nil {
			return nil, err
		}
	case FormatJSONL:
	default:
		return nil, invalid("unknown export format %q; use csv or jsonl", format)
	}
	return w, nil
}

// writeHeader writes the header record. A first header that starts with U+FEFF is quoted,
// so the file does not open with the bytes a reader strips as a byte order mark and the
// header keeps its name on import.
func (w *RowWriter) writeHeader() error {
	if len(w.record) == 0 || !strings.HasPrefix(w.record[0], "\uFEFF") {
		return w.csv.Write(w.record)
	}
	quoted := "\"" + strings.ReplaceAll(w.record[0], "\"", "\"\"") + "\""
	if _, err := io.WriteString(w.out, quoted); err != nil {
		return err
	}
	if len(w.record) == 1 {
		_, err := io.WriteString(w.out, "\n")
		return err
	}
	if _, err := io.WriteString(w.out, ","); err != nil {
		return err
	}
	return w.csv.Write(w.record[1:])
}

// Write writes one row from its stored cells JSON.
func (w *RowWriter) Write(cellsJSON string) error {
	clear(w.cells)
	if cellsJSON != "" {
		if err := json.Unmarshal([]byte(cellsJSON), &w.cells); err != nil {
			return err
		}
	}
	if w.format == FormatCSV {
		// A cell a spreadsheet would run as a formula is written as text; JSONL keeps it as stored.
		// A structured cell drops its leading JSON whitespace, which has no meaning, so a
		// stored "\t[]" is not quoted as a formula and imports back as the same JSON.
		for i, column := range w.columns {
			value := w.cells[column.ID]
			if column.Type.Structured() {
				value = strings.TrimLeft(value, " \t\r\n")
				// Valid JSON that starts with a minus is a negative number, which a
				// spreadsheet reads as a number and not as a formula; a leading quote
				// would make it invalid JSON on import.
				if strings.HasPrefix(value, "-") && json.Valid([]byte(value)) {
					w.record[i] = value
					continue
				}
			}
			w.record[i] = evals.CSVCell(value)
		}
		// A record of one empty field is a blank line, which CSV readers skip, so it is
		// written as an empty quoted field and still reads as a row.
		if len(w.record) == 1 && w.record[0] == "" {
			w.csv.Flush()
			if err := w.csv.Error(); err != nil {
				return err
			}
			_, err := io.WriteString(w.out, "\"\"\n")
			return err
		}
		return w.csv.Write(w.record)
	}
	buf := getBuffer()
	defer putBuffer(buf)
	buf.WriteByte('{')
	for i, column := range w.columns {
		if i > 0 {
			buf.WriteByte(',')
		}
		appendJSONString(buf, column.Name)
		buf.WriteByte(':')
		value := w.cells[column.ID]
		// A structured cell is written as the JSON it holds, not as a string of JSON, and
		// compact, since a cell typed with line breaks would split the row's line. Compact
		// writes to buf only when the value is valid JSON.
		if !column.Type.Structured() || value == "" || json.Compact(buf, []byte(value)) != nil {
			appendJSONString(buf, value)
		}
	}
	buf.WriteString("}\n")
	_, err := w.out.Write(buf.Bytes())
	return err
}

// Flush writes anything buffered and reports a write error.
func (w *RowWriter) Flush() error {
	if w.csv != nil {
		w.csv.Flush()
		return w.csv.Error()
	}
	return nil
}
