//go:build !tinygo && !wasm

package quickjs

import (
	"errors"
	"fmt"
	"strings"

	qjs "github.com/go-quickjs/go-quickjs"
)

// maxLogArguments is how many console.log arguments are formatted; the rest are noted.
const maxLogArguments = 32

// installLogs binds console.log and print with the bootstrap's installLog, through a Go
// callback typed only with engine values.
func (r *runner) installLogs(e *execution) error {
	logLine, err := e.rt.Encode(func(arguments qjs.Value) (qjs.Value, error) {
		return r.logLine(arguments)
	})
	if err != nil {
		return err
	}
	_, err = e.intrinsics.installLog.CallContext(e.ctx, logLine)
	return err
}

// logLine formats console.log and print arguments into one line, under max_log_bytes. Strings
// are taken as they are, anything else as its JSON text; script code that runs while it is
// formatted (toJSON, a getter) runs in the logging phase, where a tool call ends the run.
func (r *runner) logLine(arguments qjs.Value) (qjs.Value, error) {
	e := r.e
	if e.fatal != nil || e.closed {
		return r.refuse()
	}
	if e.ctx.Err() != nil {
		e.fail(contextError(endCause(e.ctx)))
		return r.refuse()
	}
	if e.phase != phaseBody {
		return r.fatal(fmt.Sprintf("code mode log call outside the script body (during %s)", e.phase))
	}
	if e.restrictedJob() {
		return r.fatal("code mode log call from a job queued outside the script body")
	}
	e.setPhase(phaseLogging)
	defer func() {
		if e.phase == phaseLogging {
			e.setPhase(phaseBody)
		}
	}()
	countValue, err := arguments.Get("length")
	if err != nil {
		return qjs.Value{}, err
	}
	count := countValue.Int()
	var sb strings.Builder
	for i := 0; i < count && i < maxLogArguments; i++ {
		part, err := arguments.Index(i)
		if err != nil {
			return qjs.Value{}, err
		}
		if i > 0 {
			sb.WriteByte(' ')
		}
		if err := r.formatPart(&sb, part); err != nil {
			if e.fatal != nil {
				return r.refuse()
			}
			if errors.Is(err, errValueSize) {
				return r.fatal("code mode log limit exceeded")
			}
			if isBound(err) {
				return r.fatal(err.Error())
			}
			return qjs.Value{}, err
		}
		if sb.Len() >= e.limits.MaxLogBytes-r.logBytes {
			return r.fatal("code mode log limit exceeded")
		}
	}
	if count > maxLogArguments {
		fmt.Fprintf(&sb, " ... (%d more arguments)", count-maxLogArguments)
	}
	if !r.appendLog(sb.String()) {
		return r.fatal("code mode log limit exceeded")
	}
	return qjs.Value{}, nil
}

// formatPart writes one log argument: a string as it is, copied only when it fits in what the
// log budget has left after the line so far (see boundedString), anything else as JSON text, and
// a cycle as its type.
func (r *runner) formatPart(sb *strings.Builder, part qjs.Value) error {
	e := r.e
	if part.IsString() {
		text, err := boundedString(part, e.limits.MaxLogBytes-r.logBytes-sb.Len())
		if err != nil {
			return err
		}
		sb.WriteString(text)
		return nil
	}
	text, ok, err := e.textWith(e.intrinsics.logText, part)
	var thrown *qjs.Error
	if err != nil && errors.As(err, &thrown) && thrown.Value().StrictEqual(e.intrinsics.cycle) {
		// A cycle has no JSON form: it is logged as its type. A script's own throw propagates as
		// it was thrown, never read or converted here.
		ok, err = false, nil
	}
	if err != nil {
		return err
	}
	if !ok {
		switch {
		case part.IsFunction():
			text = "[function]"
		case part.IsUndefined():
			text = "undefined"
		default:
			text = "[" + part.Kind().String() + "]"
		}
	}
	sb.WriteString(text)
	return nil
}

// boundedString returns the string value text when its UTF-8 form is at most limit bytes, and
// errValueSize otherwise, without copying it: a text with more UTF-16 units than limit is refused
// on its length alone, and any other is read as the engine holds it, which copies nothing, and
// refused on its byte length. Only a caller that keeps the text copies it.
func boundedString(text qjs.Value, limit int) (string, error) {
	length, err := text.Get("length")
	if err != nil {
		return "", err
	}
	if units := length.Float(); limit < 0 || units < 0 || units > float64(limit) {
		return "", errValueSize
	}
	view := text.String()
	if len(view) > limit {
		return "", errValueSize
	}
	return view, nil
}
