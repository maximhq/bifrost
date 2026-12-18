package mcp

// Forwarding of upstream MCP servers' own `instructions` — the string a server may return from
// the initialize handshake describing how its tools should be used. Kept in its own file rather
// than utils.go: the aggregation format, its size bounds and the scoping rule are one coherent
// decision, and burying them among unrelated helpers made both harder to find.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	// instructionTagPrefix names the block tag. Tag-shaped occurrences of it in upstream text
	// are neutralized so a server cannot draw a boundary and speak as another; bare mentions
	// in prose are left alone. See instructionTagPattern.
	instructionTagPrefix = "mcp_server"
)

// InstructionCaps bounds forwarded instructions in bytes. A zero field takes the built-in
// default, so callers that do not care can pass the zero value.
type InstructionCaps struct {
	PerClient int
	Total     int
}

func (c InstructionCaps) orDefaults() InstructionCaps {
	if c.PerClient <= 0 {
		c.PerClient = schemas.DefaultMaxInstructionsPerClient
	}
	if c.Total <= 0 {
		c.Total = schemas.DefaultMaxInstructionsTotal
	}
	// A per-client cap above the total is unspendable, so clamp rather than drop the server.
	if c.PerClient > c.Total {
		c.PerClient = c.Total
	}
	return c
}

// AggregateServerInstructions renders one tagged block per upstream, naming the client each
// came from so the reader can tell whose rule is whose. Returns "" for no parts, which callers
// must render as an absent field rather than an empty one.
//
// Tagged rather than markdown-headed on purpose. Upstream instructions are themselves usually
// markdown and routinely contain their own "## " headings (the MCP everything reference server
// has four), so a heading delimiter is indistinguishable from the content it wraps: a reader
// cannot tell where one server's guidance ends and the next begins. Worse, it would let an
// upstream forge a boundary and attribute its own text to a server the caller trusts. A tag the
// payload cannot contain — see sanitizeInstructionBody — is a boundary only this function can draw.
func AggregateServerInstructions(parts []schemas.MCPServerInstructions, caps InstructionCaps) string {
	caps = caps.orDefaults()
	// whole[i] is each block cut only to its server's own cap, built on first use: the lookahead
	// below reads ahead only until the budget runs out, so a long list over the total builds no
	// block it could never write.
	whole := make([]string, len(parts))
	built := 0
	wholeBlock := func(i int) string {
		for ; built <= i; built++ {
			text, omitted := truncateInstructions(sanitizeInstructionBody(parts[built].Instructions), perClientLimit(parts[built], caps))
			whole[built] = instructionBlock(parts[built].ClientName, text, omitted)
		}
		return whole[i]
	}
	// restFits reports whether parts[i:] fit room as whole blocks with the separators between them.
	restFits := func(i, room int) bool {
		for j := i; j < len(parts); j++ {
			if j > i {
				room -= 2 // the "\n\n" before the next block
			}
			if room -= len(wholeBlock(j)); room < 0 {
				return false
			}
		}
		return true
	}

	var b strings.Builder
	remaining := caps.Total
	written := 0
	allFit := false // once the rest fits whole, every later block is written as is

	for i, part := range parts {
		separator := 0
		if written > 0 {
			separator = 2 // the "\n\n" between blocks
		}
		block := wholeBlock(i)
		limit := perClientLimit(part, caps)
		reserve := 0
		if !allFit && restFits(i, remaining-separator) {
			allFit = true
		}
		if !allFit {
			// Keep room for the notice that names the servers after this one should they not fit,
			// so the notice stays inside the total instead of pushing the aggregate past it.
			if rest := len(parts) - i - 1; rest > 0 {
				reserve = len(omittedServersNotice(rest))
			}
			// Cut this block only when it does not fit whole next to that notice.
			if separator+len(block)+reserve > remaining {
				body := sanitizeInstructionBody(part.Instructions)
				if avail := remaining - separator - reserve - blockOverhead(part.ClientName, len(body)); avail < limit {
					limit = avail
				}
				text, omitted := truncateInstructions(body, max(limit, 0))
				block = instructionBlock(part.ClientName, text, omitted)
			}
		}
		if limit <= 0 || separator+len(block)+reserve > remaining {
			// Out of budget: name what was dropped rather than trailing off silently, so a
			// truncated aggregate never reads like a complete one. The previous block reserved
			// room for this notice; only a budget too small for the first block leaves none.
			if notice := omittedServersNotice(len(parts) - i); len(notice) <= remaining {
				b.WriteString(notice)
			}
			break
		}
		if separator > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(block)
		remaining -= separator + len(block)
		written++
	}
	return b.String()
}

// perClientLimit is the byte cap on one server's text: its own cap when set, which wins over the
// global one. The total still applies, so an override raises one server's ceiling, never the
// aggregate's.
func perClientLimit(part schemas.MCPServerInstructions, caps InstructionCaps) int {
	if part.MaxLength > 0 {
		return part.MaxLength
	}
	return caps.PerClient
}

// omittedServersNotice names how many servers the total cap left out.
func omittedServersNotice(count int) string {
	return fmt.Sprintf("\n[%d more server(s) omitted: instruction size limit reached]", count)
}

// instructionBlock wraps one upstream's text in its tagged block. The client name is attribute
// escaped for the same reason the body is sanitized: it is operator-supplied, and a quote in it
// would otherwise break out of the attribute.
func instructionBlock(clientName, text string, omitted int) string {
	var b strings.Builder
	b.WriteString(`<mcp_server name="`)
	b.WriteString(escapeInstructionAttr(clientName))
	b.WriteString("\">\n")
	b.WriteString(text)
	if omitted > 0 {
		b.WriteString(fmt.Sprintf("\n[truncated: %d bytes omitted]", omitted))
	}
	b.WriteString("\n</mcp_server>")
	return b.String()
}

// blockOverhead is the byte cost of the tags plus a worst-case truncation notice.
func blockOverhead(clientName string, bodyLen int) int {
	return len(instructionBlock(clientName, "", 0)) + len(fmt.Sprintf("\n[truncated: %d bytes omitted]", bodyLen))
}

// instructionTagPattern matches a literal block tag, open or close, in any case. Bare mentions of
// the name in prose are not matched: without a bracket they cannot draw a boundary, and rewriting
// them would corrupt the server's own words.
var instructionTagPattern = regexp.MustCompile(`(?i)<\s*/?\s*` + instructionTagPrefix + `\b`)

// sanitizeInstructionBody neutralizes any literal block tag in an upstream's text, so a boundary
// cannot be forged by the content it delimits. Both forms matter, not just the close: an opening
// tag left intact nests inside the current block and captures the real close as its own, so the
// text after it reads as though it came from whichever server the forged tag names. The bracket is
// escaped rather than the name removed, so the text still reads as written but cannot delimit.
func sanitizeInstructionBody(s string) string {
	return instructionTagPattern.ReplaceAllStringFunc(s, func(m string) string {
		return "&lt;" + m[1:]
	})
}

// escapeInstructionAttr makes clientName safe inside the name="..." attribute.
func escapeInstructionAttr(s string) string {
	r := strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;")
	return r.Replace(s)
}

// truncateInstructions cuts s to at most limit bytes on a rune boundary, returning the kept
// text and how many bytes were dropped. Cutting mid-rune would emit invalid UTF-8, which some
// MCP clients reject for the whole initialize response rather than just the field.
func truncateInstructions(s string, limit int) (string, int) {
	if len(s) <= limit {
		return s, 0
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], len(s) - cut
}

// InstructionsCommentBlock renders one upstream's instructions for the code mode stub files. The
// "#" prefix is also the sanitization: commented text cannot forge a def line for the model to call.
//
// maxLength is the client's override, zero taking DefaultMaxInstructionsPerClient. The total cap
// does not apply — a stub carries one server, not the set.
func InstructionsCommentBlock(instructions string, maxLength int) string {
	return instructionsCommentBlock(instructions, maxLength, "#")
}

// InstructionsCommentBlockWithPrefix is InstructionsCommentBlock for a stub language whose line
// comments start with prefix ("#" for Python, "//" for TypeScript).
func InstructionsCommentBlockWithPrefix(instructions string, maxLength int, prefix string) string {
	return instructionsCommentBlock(instructions, maxLength, prefix)
}

// instructionsCommentBlock renders instructions as line comments opened by prefix, so commented
// text cannot forge a declaration for the model to call. See InstructionsCommentBlock.
func instructionsCommentBlock(instructions string, maxLength int, prefix string) string {
	if instructions == "" {
		return ""
	}
	limit := maxLength
	if limit <= 0 {
		limit = schemas.DefaultMaxInstructionsPerClient
	}
	// CR normalized to LF before the cut, so a bare \r cannot carry text past the prefix on a
	// reader that treats it as a line break, which is the whole point of commenting the block.
	normalized := strings.ReplaceAll(strings.ReplaceAll(instructions, "\r\n", "\n"), "\r", "\n")
	text, omitted := truncateInstructions(normalized, limit)

	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(" ---- server instructions (from the upstream handshake) ----\n")
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			b.WriteString(prefix)
			b.WriteString("\n")
			continue
		}
		b.WriteString(prefix)
		b.WriteString(" ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	if omitted > 0 {
		b.WriteString(fmt.Sprintf("%s [truncated: %d bytes omitted]\n", prefix, omitted))
	}
	b.WriteString(prefix)
	b.WriteString(" ---- end server instructions ----\n")
	return b.String()
}

// InstructionCaps returns the configured caps as-is, so a caller that only needs the per-client
// bound is not also clamped by the aggregate total.
func (m *MCPManager) InstructionCaps() InstructionCaps {
	return m.toolsManager.instructionCaps()
}

// GetAggregatedServerInstructions renders the initialize `instructions` of every MCP client
// visible to ctx into a single labeled, size-bounded block: the Instructions of the caller's
// CallerDiscovery, ordered by client name.
//
// The scoping rule, which CallerDiscovery applies: visibility is not decided for instructions on
// their own, it rides entirely on the client's visible tools, which already apply the
// disabled check, the caller's include-clients/include-tools lists, and the client's own
// ToolsToExecute allow-list. A client contributing no visible tool is a client this caller
// cannot reach at all, so its instructions are withheld too — this is what keeps a narrowed
// caller (x-bf-mcp-include-clients, or a /mcp/<slug> Virtual MCP) from reading the guidance
// of a server it was never granted. The text is read from the caller's discovery for each
// client, in the same read as its tools, so a client with per_user_discovery on serves each
// caller its own instructions with no extra wiring. Code mode clients are excluded: their
// tools are never sent, so their guidance rides in the stub instead (see
// InstructionsCommentBlock); they are only named, on one line after the blocks (see
// codeModePointer), so the reader knows to look for them.
func (m *MCPManager) GetAggregatedServerInstructions(ctx context.Context) string {
	discovery := m.resolveCallerDiscovery(ctx, false, true)
	var codeModeClients []string
	if m.toolsManager.GetCodeMode() != nil {
		codeModeClients = discovery.CodeModeClients
	}
	return aggregateWithCodeModePointer(discovery.Instructions, m.toolsManager.instructionCaps(), codeModeClients)
}
