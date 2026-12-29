package anthropic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"maps"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
)

// AnthropicResponsesStreamState tracks state during streaming conversion for responses API
type AnthropicResponsesStreamState struct {
	InputJSONBuffers  map[int]string                       // server/tool input_json buffers keyed by Anthropic content block index
	InputJSONPurposes map[int]anthropicInputJSONBufferKind // classifies each buffered content block

	// Computer tool accumulation
	ComputerToolID *string

	// Web search tool accumulation (minimal fields)
	WebSearchToolID      *string                // Tool ID of active web search
	WebSearchOutputIndex *int                   // Output index for this search
	WebSearchResult      *AnthropicContentBlock // Result block when it arrives
	WebSearchQuery       *string                // Query captured from the (pre-populated) server_tool_use input
	WebSearchCaller      *AnthropicToolCaller   // Programmatic-tool-calling caller, if the search was spawned from code execution

	// Web fetch tool accumulation
	WebFetchToolID      *string                // Tool ID of active web fetch
	WebFetchOutputIndex *int                   // Output index for this fetch
	WebFetchURL         *string                // URL captured from the server_tool_use input
	WebFetchResult      *AnthropicContentBlock // Result block when it arrives

	// Advisor tool accumulation
	AdvisorToolID      *string                // Tool ID of active advisor call
	AdvisorOutputIndex *int                   // Output index for this advisor call
	AdvisorResult      *AnthropicContentBlock // advisor_tool_result block when it arrives

	// Tool search (server-side tool_search) accumulation
	ToolSearchToolID      *string                // server_tool_use ID of active tool_search
	ToolSearchToolName    *string                // tool name (tool_search_tool_regex|bm25) — kept so the done item matches the added item
	ToolSearchOutputIndex *int                   // Output index for this tool_search call
	ToolSearchResult      *AnthropicContentBlock // tool_search_tool_result block (carries tool_references) when it arrives
	ToolSearchInput       *string                // buffered server_tool_use.input (the query/pattern the model searched with)

	// Code execution tool accumulation (bash / text_editor / python sub-tools)
	codeExecCalls  []anthropicCodeExecCall     // calls not closed yet, in output order; several can be unfinished at once
	CodeExecResult *AnthropicContentBlock      // *_code_execution_tool_result block when it arrives
	Container      *AnthropicResponseContainer // sandbox container from the final message_delta

	// OpenAI Responses API mapping state
	ContentIndexToOutputIndex map[int]int                       // Maps Anthropic content_index to OpenAI output_index
	ContentIndexToBlockType   map[int]AnthropicContentBlockType // Tracks content block types
	ToolArgumentBuffers       map[int]string                    // Maps output_index to accumulated tool argument JSON
	MCPCallOutputIndices      map[int]bool                      // Tracks which output indices are MCP calls
	ItemIDs                   map[int]string                    // Maps output_index to item ID for stable IDs
	OutputItems               map[int]*schemas.ResponsesMessage // Maps output_index to accumulated output item for response.completed
	ReasoningSignatures       map[int]string                    // Maps output_index to reasoning signature
	TextContentIndices        map[int]bool                      // Tracks which content indices are text blocks
	ReasoningContentIndices   map[int]bool                      // Tracks which content indices are reasoning blocks
	TextBuffers               map[int]*strings.Builder          // Maps output_index to accumulated text content for done events
	ReasoningTextBuffers      map[int]*strings.Builder          // Maps output_index to accumulated reasoning text for done events
	CompactionContentIndices  map[int]*schemas.CacheControl     // Tracks pending compaction blocks with their cache control
	CurrentOutputIndex        int                               // Current output index counter
	MessageID                 *string                           // Message ID from message_start
	Model                     *string                           // Model name from message_start

	// CompactionToolChanges holds a pending compaction block's tool_changes, emitted with the summary.
	CompactionToolChanges    map[int][]schemas.ResponsesMessageContentBlock
	StopReason               *string                       // Stop reason for the message
	StopDetails              *schemas.ResponsesStopDetails // Refusal stop_details (server-side fallback), carried to the final message_delta
	StopSequence             *string                       // Matched custom stop sequence when stop_reason is stop_sequence
	SafeguardResults         json.RawMessage               // Claude Code auto-mode verdicts from the final message_delta
	CreatedAt                int                           // Timestamp for created_at consistency
	HasEmittedCreated        bool                          // Whether we've emitted response.created
	HasEmittedInProgress     bool                          // Whether we've emitted response.in_progress
	HasEmittedMessageDelta   bool                          // Whether we've emitted message_delta (avoids duplicate from response.completed)
	StructuredOutputToolName string                        // Name of the structured output tool (if using tool-based SO for Vertex)
	StructuredOutputIndex    *int                          // Output index of the structured output tool call
	UsedStructuredOutputTool bool                          // True when the SO tool block was actually consumed into text content
	SeenRealToolCall         bool                          // True when any non-SO tool_use/server_tool_use/mcp_tool_use content block was started
	StartUsage               *AnthropicUsage               // Usage from message_start, to complete the input side of an output-only message_delta
}

// anthropicCodeExecCall is a streamed code-execution call that has no output_item.done yet.
type anthropicCodeExecCall struct {
	ToolID      *string // server_tool_use id
	ToolName    *string // sub-tool name (bash_code_execution, etc.); nil for a late result
	OutputIndex *int    // Output index for this call
	Input       string  // verbatim server_tool_use input JSON, kept across nested PTC blocks
}

func (state *AnthropicResponsesStreamState) codeExecCallIndex(toolID string) int {
	return slices.IndexFunc(state.codeExecCalls, func(call anthropicCodeExecCall) bool { return *call.ToolID == toolID })
}

type anthropicInputJSONBufferKind string

const (
	anthropicInputJSONBufferComputer   anthropicInputJSONBufferKind = "computer"
	anthropicInputJSONBufferWebSearch  anthropicInputJSONBufferKind = "web_search"
	anthropicInputJSONBufferWebFetch   anthropicInputJSONBufferKind = "web_fetch"
	anthropicInputJSONBufferAdvisor    anthropicInputJSONBufferKind = "advisor"
	anthropicInputJSONBufferCodeExec   anthropicInputJSONBufferKind = "code_exec"
	anthropicInputJSONBufferToolSearch anthropicInputJSONBufferKind = "tool_search"
)

// Each Anthropic thinking block becomes its own reasoning item, so it holds a single
// summary block. summary_index is required on every reasoning_summary_* event.
const anthropicReasoningSummaryIndex = 0

func (state *AnthropicResponsesStreamState) beginInputJSONBuffer(index *int, kind anthropicInputJSONBufferKind) {
	if index == nil {
		return
	}
	if state.InputJSONBuffers == nil {
		state.InputJSONBuffers = make(map[int]string)
	}
	if state.InputJSONPurposes == nil {
		state.InputJSONPurposes = make(map[int]anthropicInputJSONBufferKind)
	}
	state.InputJSONBuffers[*index] = ""
	state.InputJSONPurposes[*index] = kind
}

func (state *AnthropicResponsesStreamState) appendInputJSON(index *int, partial string) bool {
	if index == nil || state.InputJSONPurposes == nil {
		return false
	}
	if _, ok := state.InputJSONPurposes[*index]; !ok {
		return false
	}
	state.InputJSONBuffers[*index] += partial
	return true
}

func (state *AnthropicResponsesStreamState) finishInputJSONBuffer(index *int) (string, anthropicInputJSONBufferKind, bool) {
	if index == nil || state.InputJSONPurposes == nil {
		return "", "", false
	}
	kind, ok := state.InputJSONPurposes[*index]
	if !ok {
		return "", "", false
	}
	input := state.InputJSONBuffers[*index]
	delete(state.InputJSONBuffers, *index)
	delete(state.InputJSONPurposes, *index)
	return input, kind, true
}

// anthropicResponsesStreamStatePool provides a pool for Anthropic responses stream state objects.
var anthropicResponsesStreamStatePool = sync.Pool{
	New: func() interface{} {
		return &AnthropicResponsesStreamState{
			InputJSONBuffers:          make(map[int]string),
			InputJSONPurposes:         make(map[int]anthropicInputJSONBufferKind),
			ContentIndexToOutputIndex: make(map[int]int),
			ToolArgumentBuffers:       make(map[int]string),
			MCPCallOutputIndices:      make(map[int]bool),
			ItemIDs:                   make(map[int]string),
			ReasoningSignatures:       make(map[int]string),
			TextContentIndices:        make(map[int]bool),
			ReasoningContentIndices:   make(map[int]bool),
			CompactionContentIndices:  make(map[int]*schemas.CacheControl),
			CompactionToolChanges:     make(map[int][]schemas.ResponsesMessageContentBlock),
			OutputItems:               make(map[int]*schemas.ResponsesMessage),
			TextBuffers:               make(map[int]*strings.Builder),
			ReasoningTextBuffers:      make(map[int]*strings.Builder),
			CurrentOutputIndex:        0,
			CreatedAt:                 int(time.Now().Unix()),
			HasEmittedCreated:         false,
			HasEmittedInProgress:      false,
		}
	},
}

// anthropicToResponsesStreamState holds per-request state for the Bifrost→Anthropic
// stream conversion direction.
type anthropicToResponsesStreamState struct {
	// webSearchItemIDs tracks item IDs for WebSearch tools so their argument deltas
	// can be skipped and regenerated synthetically (with sanitization) at output_item.done.
	webSearchItemIDs map[string]bool

	// Anthropic content-block index allocation. OpenAI numbers output items while
	// Anthropic numbers content blocks, and one web_search / code_execution call
	// expands to two Anthropic blocks (server_tool_use + *_tool_result) — so the
	// counts differ and the OpenAI indices cannot be reused 1:1 (they collide on
	// programmatic tool calling). Each output item allocates its primary block index
	// at output_item.added; deltas/stops look it up; the second (result) block gets
	// a fresh index.
	nextBlockIndex   int
	blockIndexByItem map[string]int

	// emittedTextByBlock holds bounded progress for text that actually reached a
	// normalized Anthropic client. Responses output_text.done is cumulative, while
	// Anthropic clients assemble incremental content_block_delta events, so the
	// converter needs this state to recover only a verified missing suffix without
	// retaining a second full copy of the streamed response.
	emittedTextByBlock       map[int]*emittedTextProgress
	emittedInputJSONMask     uint64       // bit i set once block i emits a non-empty input_json_delta
	emittedInputJSONOverflow map[int]bool // block indices >= 64 that emitted a non-empty input_json_delta

	// blockIndexMisses records non-empty item keys for which blockIndexFor was
	// asked for an index that allocBlockIndex never assigned — i.e. a
	// content_block_stop/_delta referencing a block whose content_block_start was
	// never registered at output_item.added. This must not happen: every
	// output_item.added allocates its block index (~L2053), and the Anthropic
	// passthrough path routes every output_item.added through this converter so the
	// allocator always runs (see mustConvertInPassthrough in the transport). A miss
	// therefore signals a stream-bookkeeping desync; it is recorded so tests fail
	// loudly instead of the stream silently mis-numbering blocks.
	blockIndexMisses []string

	// passthrough is true when this reverse conversion runs on the Claude Code
	// passthrough path, where verbatim raw upstream frames are interleaved with the
	// converter's own. Only then must the converter consume a content-block index for
	// server-tool result blocks it still collapses (currently resultless web_search)
	// to stay in lockstep with the upstream indices carried by interleaved raw frames.
	// On the all-normalized path (OpenAI-via-Anthropic, curl), every frame is
	// converter-built, so consuming the index would skip a number.
	passthrough bool

	pendingHostedToolSearches []hostedToolSearchCall                    // hosted tool_search_calls awaiting their outputs, oldest first
	heldSignature             []*schemas.BifrostResponsesStreamResponse // current redacted item's added/done pair
	signatureRunID            *byte                                     // unique per converter, allocated only for consecutive signatures
	emittedText               bool                                      // a text delta reached the client
	emittedToolUse            bool                                      // a tool_use block went out, so an unspecified stop reason is tool_use

	// codeExecToolNameByItem remembers each code_interpreter_call's Anthropic
	// sub-tool name (captured at output_item.added) so the code block's input can be
	// reconstructed and closed on code.done — emitted before the nested web_search
	// blocks, matching Anthropic's sequential ordering. The *_tool_result block then
	// follows at output_item.done.
	codeExecToolNameByItem map[string]string

	// blockTypes records the content-block type each emitted content_block_start
	// opened, indexed by the block index itself, and cleared to "" by its
	// content_block_stop. Anthropic clients reject a content_block_delta whose kind
	// does not match the block it lands on -- Claude Code aborts the whole turn with
	// "Content block is not a thinking block" / "... is not a input_json block" --
	// and the converter previously had no way to know what it had opened, so every
	// delta emitter wrote blind. enforceStreamBlockTypes consults this on the way
	// out; the reasoning branch of output_item.done also reads it to tell an item it
	// opened as thinking from one it already emitted as redacted_thinking.
	//
	// A slice rather than a map: indices come from allocBlockIndex, a monotonic
	// counter from zero, so they are dense and small (a handful per turn). That
	// makes this one lazily grown backing array of string headers holding shared
	// constants -- no hashing, no per-entry allocation, and no second map alongside
	// blockIndexByItem.
	blockTypes []AnthropicContentBlockType

	// reasoningPayloadSentByItem marks reasoning items whose encrypted payload has
	// already reached the client, on the redacted_thinking block opened for them at
	// output_item.added. Set only by upgradeLateSummaryToThinkingBlock, which closes
	// that block when the item turns out to have visible reasoning after all. The
	// split at output_item.done consults this so the payload is not sent twice: once
	// in `data` on the closed block and again as a fresh redacted_thinking block.
	reasoningPayloadSentByItem map[string]bool

	// Bedrock also places a thinking signature in the completed item's
	// encrypted_content. Track emitted signature fragments so output_item.done
	// does not duplicate that same payload as a redacted_thinking block.
	reasoningSignaturesByItem map[string]string

	// codeExecServerClosedByItem marks code_interpreter_call items whose
	// server_tool_use block was already closed early on code.done (python/bash,
	// where the input reconstructs from the neutral Code and the block must close
	// before nested web_search blocks). text_editor has a multi-key input that
	// Code can't carry and never spawns nested blocks, so it is left open here and
	// closed at output_item.done from the verbatim carry input instead.
	codeExecServerClosedByItem map[string]bool
}

// emittedTextProgress records one Anthropic text block's wire-visible prefix.
// emittedBytes locates the possible terminal suffix, while prefixHasher proves
// that output_text.done still extends the exact bytes already sent. Keeping only
// the count and digest makes the bookkeeping bounded regardless of output size.
type emittedTextProgress struct {
	emittedBytes int
	prefixHasher hash.Hash
}

// recordEmittedText advances one block's bounded progress after a text delta is
// known to be client-visible.
func (s *anthropicToResponsesStreamState) recordEmittedText(blockIndex int, text string) {
	if text == "" {
		return
	}
	if s.emittedTextByBlock == nil {
		s.emittedTextByBlock = make(map[int]*emittedTextProgress)
	}
	progress := s.emittedTextByBlock[blockIndex]
	if progress == nil {
		progress = &emittedTextProgress{prefixHasher: sha256.New()}
		s.emittedTextByBlock[blockIndex] = progress
	}
	_, _ = progress.prefixHasher.Write([]byte(text))
	progress.emittedBytes += len(text)
}

func (s *anthropicToResponsesStreamState) markInputJSONEmitted(blockIndex int) {
	if blockIndex < 0 {
		return
	}
	if blockIndex < 64 {
		s.emittedInputJSONMask |= uint64(1) << blockIndex
		return
	}
	if s.emittedInputJSONOverflow == nil {
		s.emittedInputJSONOverflow = make(map[int]bool)
	}
	s.emittedInputJSONOverflow[blockIndex] = true
}

func (s *anthropicToResponsesStreamState) hasEmittedInputJSON(blockIndex int) bool {
	if blockIndex < 0 {
		return false
	}
	if blockIndex < 64 {
		return (s.emittedInputJSONMask & (uint64(1) << blockIndex)) != 0
	}
	return s.emittedInputJSONOverflow[blockIndex]
}

func (s *anthropicToResponsesStreamState) clearBlockProgress(blockIndex int) {
	delete(s.emittedTextByBlock, blockIndex)
	if blockIndex < 0 {
		return
	}
	if blockIndex < 64 {
		s.emittedInputJSONMask &^= uint64(1) << blockIndex
		return
	}
	delete(s.emittedInputJSONOverflow, blockIndex)
}

// Keep longer runs outside the request context. Each converter owns its entry
// until the next content or terminal event. Cleanup also covers abandoned streams.
var signatureRuns sync.Map // *byte -> []*schemas.BifrostResponsesStreamResponse

func (s *anthropicToResponsesStreamState) holdPreviousSignature() {
	if s.signatureRunID == nil {
		s.signatureRunID = new(byte)
		runtime.AddCleanup(s, func(id *byte) { signatureRuns.Delete(id) }, s.signatureRunID)
	}
	previous, _ := signatureRuns.Load(s.signatureRunID)
	run, _ := previous.([]*schemas.BifrostResponsesStreamResponse)
	signatureRuns.Store(s.signatureRunID, append(run, s.heldSignature...))
}

// Keep consecutive redacted items following text until more content confirms
// they belong in the answer. A terminal event drops the entire suffix (#5820).
// An item can carry its payload only once it is done, so one that shows neither
// a summary nor a payload yet is kept too, until its next event says which it is.
func (s *anthropicToResponsesStreamState) holdTrailingSignature(resp *schemas.BifrostResponsesStreamResponse) ([]*schemas.BifrostResponsesStreamResponse, bool) {
	if s.passthrough {
		return nil, false
	}
	switch resp.Type {
	case schemas.ResponsesStreamResponseTypePing, "message_delta", schemas.ResponsesStreamResponseTypeSafeguardsUpdate,
		schemas.ResponsesStreamResponseTypeCreated, schemas.ResponsesStreamResponseTypeInProgress, schemas.ResponsesStreamResponseTypeQueued:
		return nil, false
	case schemas.ResponsesStreamResponseTypeOutputItemAdded:
		if _, hasSummary := reasoningPayloadAndSummary(resp.Item); s.emittedText &&
			isReasoningItem(resp.Item) && !hasSummary {
			if len(s.heldSignature) > 0 {
				s.holdPreviousSignature()
			}
			s.heldSignature = make([]*schemas.BifrostResponsesStreamResponse, 1, 2)
			s.heldSignature[0] = resp
			return nil, true
		}
	case schemas.ResponsesStreamResponseTypeOutputItemDone:
		if len(s.heldSignature) == 1 && reverseStreamItemKey(resp) == reverseStreamItemKey(s.heldSignature[0]) {
			encrypted, hasSummary := reasoningPayloadAndSummary(resp.Item)
			opened, _ := reasoningPayloadAndSummary(s.heldSignature[0].Item)
			if opened == "" && hasSummary {
				break
			}
			if opened == "" && encrypted != "" {
				// Opened with its payload, the item is one redacted block if it is released.
				added := *s.heldSignature[0]
				added.Item = resp.Item
				s.heldSignature[0] = &added
			}
			s.heldSignature = append(s.heldSignature, resp)
			return nil, true
		}
	case schemas.ResponsesStreamResponseTypeCompleted, schemas.ResponsesStreamResponseTypeIncomplete,
		schemas.ResponsesStreamResponseTypeFailed, schemas.ResponsesStreamResponseTypeError:
		if s.signatureRunID != nil {
			signatureRuns.Delete(s.signatureRunID)
		}
		s.heldSignature = nil
		return nil, false
	}
	released := s.heldSignature
	if len(released) > 0 && s.signatureRunID != nil {
		if previous, ok := signatureRuns.LoadAndDelete(s.signatureRunID); ok {
			released = append(previous.([]*schemas.BifrostResponsesStreamResponse), released...)
		}
	}
	s.heldSignature = nil
	return released, false
}

// recordEmittedTextEvents tracks text deltas and non-empty input_json_delta frames
// that survived protocol validation on still-open blocks. Batches that also close
// the block (such as synthetic deltas in output_item.done) already cleared
// s.blockType(idx) in enforceStreamBlockTypes, so skipping empty block types avoids
// recreating state after close. Raw passthrough frames remain untouched.
func (s *anthropicToResponsesStreamState) recordEmittedTextEvents(events []*AnthropicStreamEvent) {
	if s.passthrough {
		return
	}
	for _, event := range events {
		if event == nil || event.Index == nil {
			continue
		}
		idx := *event.Index
		if event.Type == AnthropicStreamEventTypeContentBlockStop {
			s.clearBlockProgress(idx)
			continue
		}
		if event.Type != AnthropicStreamEventTypeContentBlockDelta || event.Delta == nil || s.blockType(idx) == "" {
			continue
		}
		switch event.Delta.Type {
		case AnthropicStreamDeltaTypeText:
			if event.Delta.Text != nil {
				s.recordEmittedText(idx, *event.Delta.Text)
				s.emittedText = s.emittedText || *event.Delta.Text != ""
			}
		case AnthropicStreamDeltaTypeInputJSON:
			if event.Delta.PartialJSON != nil && *event.Delta.PartialJSON != "" {
				s.markInputJSONEmitted(idx)
			}
		}
	}
}

// missingTerminalText returns the append-only suffix not present in prior
// client-visible deltas. Responses output_text.done carries cumulative text, so
// the emitted prefix must match byte-for-byte before the remainder can safely be
// converted into an Anthropic delta; a shorter or divergent aggregate is rejected
// instead of duplicating or guessing client-visible content.
func (s *anthropicToResponsesStreamState) missingTerminalText(blockIndex int, aggregate string) (string, bool) {
	emittedBytes := 0
	if progress := s.emittedTextByBlock[blockIndex]; progress != nil {
		emittedBytes = progress.emittedBytes
		if emittedBytes > len(aggregate) {
			return "", false
		}
		aggregatePrefixHash := sha256.Sum256([]byte(aggregate[:emittedBytes]))
		if !bytes.Equal(progress.prefixHasher.Sum(nil), aggregatePrefixHash[:]) {
			return "", false
		}
	}
	missing := aggregate[emittedBytes:]
	return missing, missing != ""
}

// clearEmittedTextProgress forgets emitted text and tool arguments for the block identified by key.
func (s *anthropicToResponsesStreamState) clearEmittedTextProgress(key string) {
	if key == "" || s.blockIndexByItem == nil {
		return
	}
	if blockIndex, ok := s.blockIndexByItem[key]; ok {
		s.clearBlockProgress(blockIndex)
	}
}

// allocBlockIndex assigns and returns the next Anthropic content-block index. A
// non-empty key is remembered so the block's later delta/stop events resolve to the
// same index via blockIndexFor.
func (s *anthropicToResponsesStreamState) allocBlockIndex(key string) *int {
	idx := s.nextBlockIndex
	s.nextBlockIndex++
	if key != "" {
		if s.blockIndexByItem == nil {
			s.blockIndexByItem = make(map[string]int)
		}
		s.blockIndexByItem[key] = idx
	}
	return &idx
}

// blockIndexFor returns the index previously allocated for key. A non-empty key
// that was never registered by allocBlockIndex means a stop/delta references a
// block whose start we never emitted — a bookkeeping desync — so it is recorded
// in blockIndexMisses before falling back to a fresh allocation (defensive — keeps
// start/stop paired rather than crashing the stream).
func (s *anthropicToResponsesStreamState) blockIndexFor(key string) *int {
	if key != "" && s.blockIndexByItem != nil {
		if idx, ok := s.blockIndexByItem[key]; ok {
			return &idx
		}
	}
	if key != "" {
		s.blockIndexMisses = append(s.blockIndexMisses, key)
	}
	return s.allocBlockIndex(key)
}

// setBlockType records (or clears, with an empty blockType) the content-block type
// open at index, growing the backing array only as far as the indices actually used.
func (s *anthropicToResponsesStreamState) setBlockType(index int, blockType AnthropicContentBlockType) {
	if index < 0 {
		return
	}
	for len(s.blockTypes) <= index {
		s.blockTypes = append(s.blockTypes, "")
	}
	s.blockTypes[index] = blockType
}

// blockType returns the content-block type currently open at index, or "" when no
// block is open there.
func (s *anthropicToResponsesStreamState) blockType(index int) AnthropicContentBlockType {
	if index < 0 || index >= len(s.blockTypes) {
		return ""
	}
	return s.blockTypes[index]
}

// attemptProvider reports the provider that handled this attempt.
//
// ExtraFields.Provider is deprecated in favour of RoutingInfo.Provider, and core
// populates RoutingInfo on every stream chunk (postHookRunner -> PopulateRoutingInfo
// in core/bifrost.go). But the sync that backfills the deprecated field is
// conditional -- syncDeprecatedFromRoutingInfo only copies when info.Provider is
// non-empty -- so the deprecated field is the WIDER of the two: it is still set on
// frames built outside that path (a provider driven directly as a library, and the
// stream fixtures in this package), where RoutingInfo.Provider is empty.
//
// Reading RoutingInfo first honours the deprecation; the fallback keeps those frames
// working. Every ShouldEmbedReasoningItemID call site in this file must go through
// here, because they all decide whether the SAME item's id is smuggled into its
// signature/data. If they disagree, one reasoning item's thinking half and encrypted
// half end up under different ids and no longer merge on re-ingest (reasoningIndexByID
// in the grouped ingress converter).
//
// ToAnthropicResponsesResponse's ResolveModelCaps lookup reads through here too, for
// the forward-looking half of the same reason rather than a present bug: an empty
// provider makes CapabilitiesFor return no record and every capability predicate falls
// back to name detection, so the fallback is what keeps that lookup working on frames
// core never routed.
func attemptProvider(extra schemas.BifrostResponseExtraFields) schemas.ModelProvider {
	if extra.RoutingInfo.Provider != "" {
		return extra.RoutingInfo.Provider
	}
	return extra.Provider //nolint:staticcheck // SA1019: deliberate fallback, see above
}

// attemptModel returns the model this attempt was served with, preferring routing info and
// falling back to the deprecated flat fields the way attemptProvider does.
func attemptModel(extra schemas.BifrostResponseExtraFields) string {
	if extra.RoutingInfo.Model != "" {
		return extra.RoutingInfo.Model
	}
	if extra.ResolvedModelUsed != "" { //nolint:staticcheck // SA1019: deliberate fallback, see attemptProvider
		return extra.ResolvedModelUsed //nolint:staticcheck // SA1019
	}
	return extra.OriginalModelRequested //nolint:staticcheck // SA1019
}

// streamEmbedsReasoningItemID reports whether a streamed reasoning item's id is
// smuggled into its signature/data (see providerUtils.ShouldEmbedReasoningItemID).
// Every stream call site goes through here so the halves of one item agree (see
// attemptProvider).
//
// A stream bridged from Chat Completions (ConvertedRequestType) is excluded: Chat
// Completions has no reasoning item, so the chat-to-responses stream converter mints
// the id itself and never carries an encrypted token, and embedding it would hand the
// client a signature no upstream issued.
func streamEmbedsReasoningItemID(ctx *schemas.BifrostContext, extra schemas.BifrostResponseExtraFields) bool {
	return extra.ConvertedRequestType != schemas.ChatCompletionRequest &&
		providerUtils.ShouldEmbedReasoningItemID(ctx, attemptProvider(extra), extra.RoutingInfo.Model)
}

// markReasoningPayloadSent records that key's encrypted reasoning payload already
// reached the client, so output_item.done does not emit it a second time.
func (s *anthropicToResponsesStreamState) markReasoningPayloadSent(key string) {
	if key == "" {
		return
	}
	if s.reasoningPayloadSentByItem == nil {
		s.reasoningPayloadSentByItem = make(map[string]bool)
	}
	s.reasoningPayloadSentByItem[key] = true
}

// reasoningPayloadSent reports whether key's encrypted reasoning payload has already
// been delivered (see markReasoningPayloadSent).
func (s *anthropicToResponsesStreamState) reasoningPayloadSent(key string) bool {
	return key != "" && s.reasoningPayloadSentByItem[key]
}

// upgradeLateSummaryToThinkingBlock handles a reasoning item that looked
// redacted-only at output_item.added -- encrypted payload, no summary -- and then
// starts streaming summary text anyway.
//
// Judged on the added frame alone, opening redacted_thinking there is right:
// redacted_thinking is atomic, it carries its payload in `data` on the start frame,
// and nothing more is expected. But a thinking_delta landing on a redacted block is
// silently discarded by Anthropic clients, and a signature_delta against one is the
// frame Claude Code aborts the turn on ("Content block is not a thinking block").
// Either way the visible reasoning is lost with no error to explain it.
//
// enforceStreamBlockTypes cannot rescue this: it only drops the offending delta,
// which trades a silent loss for a slightly quieter one. The fix is to close the
// redacted block -- its payload already shipped, which is what markReasoningPayloadSent
// records -- and reopen the item as a thinking block that the deltas can legally land
// on. Splitting the two halves across two blocks is exactly what the non-streaming
// converter does (convertBifrostReasoningToAnthropicThinking); this is the streaming
// equivalent, discovered one frame later.
//
// It returns the prefix events to emit ahead of the delta, plus the index the delta
// must now target. When no upgrade is needed it returns (nil, idx) unchanged.
func upgradeLateSummaryToThinkingBlock(
	ctx *schemas.BifrostContext,
	state *anthropicToResponsesStreamState,
	bifrostResp *schemas.BifrostResponsesStreamResponse,
	key string,
	idx *int,
) ([]*AnthropicStreamEvent, *int) {
	if idx == nil || state.blockType(*idx) != AnthropicContentBlockTypeRedactedThinking {
		return nil, idx
	}

	events := []*AnthropicStreamEvent{{
		Type:  AnthropicStreamEventTypeContentBlockStop,
		Index: idx,
	}}
	state.markReasoningPayloadSent(key)

	// Re-point the item's key at the new block so the deltas that follow, and the
	// content_block_stop at output_item.done, resolve to it instead of the closed one.
	newIdx := state.allocBlockIndex(key)

	// Same signature seeding as the thinking branch at output_item.added: when the id
	// is being smuggled through the signature, the reopened block carries it too, so a
	// client replaying this turn folds the thinking half back together with the
	// redacted half (see reasoningIndexByID in the ingress converter).
	signature := ""
	if streamEmbedsReasoningItemID(ctx, bifrostResp.ExtraFields) {
		signature = providerUtils.EmbedReasoningItemID(bifrostResp.ItemID, "")
	}
	events = append(events, &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockStart,
		Index: newIdx,
		ContentBlock: &AnthropicContentBlock{
			Type:      AnthropicContentBlockTypeThinking,
			Thinking:  schemas.Ptr(""),
			Signature: &signature,
		},
	})

	return events, newIdx
}

// reasoningPayloadAndSummary reports a reasoning item's encrypted payload (empty
// when it carries none) and whether it holds any visible summary text. Together
// these decide whether the item is redacted-only -- an atomic redacted_thinking
// block -- or has visible reasoning that must stream into a thinking block.
func reasoningPayloadAndSummary(item *schemas.ResponsesMessage) (string, bool) {
	if item == nil || item.ResponsesReasoning == nil {
		return "", false
	}
	encrypted := ""
	if item.ResponsesReasoning.EncryptedContent != nil {
		encrypted = *item.ResponsesReasoning.EncryptedContent
		if kind, payload, ok := schemas.ClaudeReasoningToken(encrypted); ok {
			if kind != schemas.ReasoningTokenKindRedacted {
				// A Claude signature (a Bedrock stream carries it here) belongs to the
				// item's thinking block, whose signature_delta delivers it: no payload.
				return "", len(item.ResponsesReasoning.Summary) > 0
			}
			encrypted = payload
		}
	}
	return encrypted, len(item.ResponsesReasoning.Summary) > 0
}

// isReasoningItem reports whether a stream item must be converted as reasoning.
// The declared type alone is not enough: providers mislabel reasoning as a function
// call when thinking is enabled, so an item typed as a function call that carries a
// ResponsesReasoning payload is reasoning too. The block-type decision at
// output_item.added and the encrypted-payload split at output_item.done both consult
// this, because disagreeing is what left the misclassified path opening
// redacted_thinking for summary-bearing items after the reasoning path was fixed.
func isReasoningItem(item *schemas.ResponsesMessage) bool {
	if item == nil || item.Type == nil {
		return false
	}
	if *item.Type == schemas.ResponsesMessageTypeReasoning {
		return true
	}
	return *item.Type == schemas.ResponsesMessageTypeFunctionCall && item.ResponsesReasoning != nil
}

// blockAcceptsDeltaType reports whether an Anthropic content block of blockType may
// receive a delta of deltaType. It mirrors the validation Anthropic clients apply
// while assembling a stream; a mismatch is not a cosmetic wire defect but a hard
// client-side abort of the turn. Types the client does not switch on are permitted
// so this never suppresses a frame it has no opinion about.
func blockAcceptsDeltaType(blockType AnthropicContentBlockType, deltaType AnthropicStreamDeltaType) bool {
	switch deltaType {
	case AnthropicStreamDeltaTypeSignature:
		// redacted_thinking is deliberately excluded: it is the one case the client
		// throws on rather than tolerating.
		return blockType == AnthropicContentBlockTypeThinking
	case AnthropicStreamDeltaTypeThinking:
		return blockType == AnthropicContentBlockTypeThinking ||
			blockType == AnthropicContentBlockTypeRedactedThinking
	case AnthropicStreamDeltaTypeText:
		return blockType == AnthropicContentBlockTypeText
	case AnthropicStreamDeltaTypeInputJSON:
		return blockType == AnthropicContentBlockTypeToolUse ||
			blockType == AnthropicContentBlockTypeServerToolUse ||
			blockType == AnthropicContentBlockTypeMCPToolUse
	default:
		return true
	}
}

// reverseStreamItemKey derives a stable per-item key for content-block index
// allocation, consistent across output_item.added / delta / output_item.done.
func reverseStreamItemKey(resp *schemas.BifrostResponsesStreamResponse) string {
	if resp.Item != nil && resp.Item.ID != nil && *resp.Item.ID != "" {
		return *resp.Item.ID
	}
	if resp.ItemID != nil && *resp.ItemID != "" {
		return *resp.ItemID
	}
	if resp.OutputIndex != nil {
		return fmt.Sprintf("oi:%d", *resp.OutputIndex)
	}
	if resp.ContentIndex != nil {
		return fmt.Sprintf("ci:%d", *resp.ContentIndex)
	}
	return ""
}

type anthropicToResponsesStreamStateKeyType struct{}

var anthropicToResponsesStreamStateKey = anthropicToResponsesStreamStateKeyType{}

// getOrCreateAnthropicToResponsesStreamState returns the per-request conversion state,
// creating and storing it in ctx on first access.
func getOrCreateAnthropicToResponsesStreamState(ctx *schemas.BifrostContext) *anthropicToResponsesStreamState {
	if v := ctx.Value(anthropicToResponsesStreamStateKey); v != nil {
		return v.(*anthropicToResponsesStreamState)
	}
	state := &anthropicToResponsesStreamState{}
	ctx.SetValue(anthropicToResponsesStreamStateKey, state)
	return state
}

type anthropicClientToolSearchKeyType struct{}

var anthropicClientToolSearchKey = anthropicClientToolSearchKeyType{}

// setAnthropicClientToolSearch records the name of the function an inbound Anthropic
// request runs as its own tool search. A provider that runs the search as a
// client-executed tool_search (OpenAI) returns a tool_search_call, which egress turns
// back into a tool_use for this name.
func setAnthropicClientToolSearch(ctx *schemas.BifrostContext, name string) {
	if ctx == nil || name == "" {
		return
	}
	ctx.SetValue(anthropicClientToolSearchKey, name)
}

// anthropicClientToolSearchFrom returns the name recorded by setAnthropicClientToolSearch.
func anthropicClientToolSearchFrom(ctx *schemas.BifrostContext) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.Value(anthropicClientToolSearchKey).(string)
	return name
}

type anthropicNativeEffortKeyType struct{}

var anthropicNativeEffortKey = anthropicNativeEffortKeyType{}

// anthropicNativeEffort records what an inbound Anthropic Messages request
// actually said about output_config.effort and thinking, so the Anthropic egress
// can rebuild both verbatim.
//
// The neutral ResponsesParametersReasoning cannot carry this on its own: it
// documents Effort as "any value other than none will enable reasoning" (see
// schemas/responses.go), so it can express "reason at effort X" and "reasoning
// off", but not the two states an Anthropic caller can actually send --
// "effort X, thinking left to the model's own default" and "effort X, thinking
// explicitly disabled".
//
// That distinction is not cosmetic. Omitting `thinking` resolves to a per-model
// default that differs across the family (Opus 5 and Sonnet 5 default it on;
// Opus 4.6/4.7/4.8 and Sonnet 4.6 default it off), so collapsing "omitted" into
// either concrete value flips behaviour on half the models, bills thinking tokens
// the caller never asked for, and invalidates their cached prefix. Only the model
// can resolve the absence correctly, so the absence is what gets forwarded.
//
// It rides on the context rather than ExtraParams because ExtraParams is
// serialized onto the wire when the passthrough header is set: a Bifrost-internal
// marker there would reach the upstream as an unknown field.
type anthropicNativeEffort struct {
	// Effort is the caller's output_config.effort, verbatim.
	Effort string
	// ThinkingOmitted is true when the caller sent no thinking parameter at all.
	ThinkingOmitted bool
}

// setAnthropicNativeEffort records the inbound request's native effort intent.
func setAnthropicNativeEffort(ctx *schemas.BifrostContext, effort string, thinkingOmitted bool) {
	if ctx == nil {
		return
	}
	ctx.SetValue(anthropicNativeEffortKey, anthropicNativeEffort{
		Effort:          effort,
		ThinkingOmitted: thinkingOmitted,
	})
}

// anthropicNativeEffortFrom recovers the inbound request's native effort intent.
// ok is false for any route that did not come in as an Anthropic Messages request
// carrying output_config.effort, which is every OpenAI-shaped inbound dialect --
// those keep the existing behaviour where an effort implies reasoning is on.
func anthropicNativeEffortFrom(ctx *schemas.BifrostContext) (anthropicNativeEffort, bool) {
	if ctx == nil {
		return anthropicNativeEffort{}, false
	}
	native, ok := ctx.Value(anthropicNativeEffortKey).(anthropicNativeEffort)
	return native, ok
}

// anthropicNativeRequestSurface is the part of an inbound Anthropic Messages
// body that the neutral ResponsesParameters cannot carry to the Anthropic
// egress intact.
//
// ResponsesParametersReasoning carries a thinking.type, an effort scalar and a
// summary. It has no room for a budget alongside the caller's own choice of
// thinking.type, so the Anthropic -> Responses converter rewrites the legacy
// thinking:{"type":"enabled","budget_tokens":N} shape into an effort and the
// Anthropic egress rebuilds it as adaptive with the budget discarded. It also
// has no field for thinking.display, which a caller may send beside
// thinking.type "between_tools" and which the raw/passthrough path forwards.
//
// The sampling scalars are not recorded: they cross the neutral shape
// unchanged, and the egress deliberately does not restore them (see the note at
// the end of restoreNativeAnthropicRequestSurface).
//
// The PRESENCE of this witness is itself the signal that the request arrived as
// a native Anthropic Messages body. Every OpenAI-shaped inbound dialect reaches
// the same egress converter with no witness at all, and so keeps upstream's
// behaviour exactly -- which is what makes the preservation below narrow rather
// than a general change to this provider.
type anthropicNativeRequestSurface struct {
	// Thinking is set only for the closed preservable set; nil otherwise.
	Thinking *AnthropicThinking
	// BlockBinding is the caller's thinking.block_binding, kept for every thinking type.
	BlockBinding *AnthropicThinkingBlockBinding
	// MaxTokens is the caller's own max_tokens, kept only so the restore can
	// tell whether a later pass LOWERED it (clampToModelOutputCeiling) -- the
	// one case where the caller's budget_tokens has to be refitted rather than
	// forwarded verbatim. Zero when the caller sent none.
	MaxTokens int
	// NeutralReasoning is the reasoning projection the ingress conversion
	// produced from Thinking -- what the rest of the pipeline was handed.
	//
	// It is what lets the egress tell a parameter somebody DROPPED (recover it;
	// that is the whole point of the witness) from one somebody deliberately
	// CHANGED (obey it). The two are different instructions, and for the
	// reasoning half they cannot be told apart by looking at the neutral
	// request alone: the projection is lossy by construction, so Reasoning
	// already differs from the caller's own thinking before any plugin runs.
	// Comparing against what the conversion itself produced is the only reading
	// that isolates a later edit.
	NeutralReasoning *schemas.ResponsesParametersReasoning
}

// The key is schemas.BifrostContextKeyAnthropicNativeRequestSurface rather than
// a package-private one so that core's ClearContextForInternalRequest can shed
// it: BifrostContext.Value reads through to its parent, so a plugin-owned
// sub-request built on a context derived from the caller's would otherwise
// inherit this caller's thinking mode and be answered with
// parameters it never carried. Exporting the KEY costs nothing: the value type
// below is unexported, so no package outside this one can construct a witness,
// and the type assertion in anthropicNativeRequestSurfaceFrom rejects anything
// else parked on the key.
const anthropicNativeRequestSurfaceKey = schemas.BifrostContextKeyAnthropicNativeRequestSurface

// isPreservableAnthropicThinkingType is the ingress half of a set CLOSED at two
// values, so an unknown or mistyped thinking.type is never carried and keeps
// resolving exactly as it does today. It is model-independent on purpose: the
// witness is cheap, and the model gate lives at egress where the capability
// model is resolved.
func isPreservableAnthropicThinkingType(thinkingType string) bool {
	return thinkingType == "between_tools" || thinkingType == "enabled"
}

// preserveNativeThinking is the egress half of that closed set: it reports
// whether a recorded caller thinking object must be restored verbatim for this
// model. "between_tools" rides on the same capability upstream already uses to
// decide whether the model accepts it at all, so the restore cannot widen past
// BetweenToolsThinking; "enabled" is gated on PreservesCallerRequestSurface.
func preserveNativeThinking(caps schemas.ModelCaps, thinkingType string) bool {
	switch thinkingType {
	case "between_tools":
		return caps.SupportsBetweenToolsThinking(DefaultSupportsBetweenToolsThinking(caps.Model()))
	case "enabled":
		return PreservesCallerRequestSurface(caps.Model())
	}
	return false
}

// setAnthropicNativeRequestSurface records an inbound Anthropic Messages
// request's own reasoning surface so the Anthropic egress can rebuild it
// verbatim.
//
// It is called for EVERY native Anthropic Messages request, including ones with
// no thinking parameters: the witness's presence is what tells the egress that
// this request came in as a native Anthropic body.
//
// It rides on the context rather than ExtraParams because ExtraParams is
// serialized onto the wire when the passthrough header is set: a
// Bifrost-internal marker there would reach the upstream as an unknown field.
func setAnthropicNativeRequestSurface(ctx *schemas.BifrostContext, req *AnthropicMessageRequest, neutralReasoning *schemas.ResponsesParametersReasoning) {
	if ctx == nil || req == nil {
		return
	}
	// Store copies, never the caller's pointers: the inbound request may be
	// pooled and reused after conversion.
	surface := anthropicNativeRequestSurface{}
	if req.Thinking != nil && isPreservableAnthropicThinkingType(req.Thinking.Type) {
		recorded := *req.Thinking
		if req.Thinking.BudgetTokens != nil {
			recorded.BudgetTokens = schemas.Ptr(*req.Thinking.BudgetTokens)
		}
		if req.Thinking.Display != nil {
			recorded.Display = schemas.Ptr(*req.Thinking.Display)
		}
		// Restored separately, behind the host gate, by restoreThinkingBlockBinding.
		recorded.BlockBinding = nil
		surface.Thinking = &recorded
	}
	if req.Thinking != nil {
		surface.BlockBinding = copyThinkingBlockBinding(req.Thinking.BlockBinding)
	}
	surface.MaxTokens = req.MaxTokens
	// Deep copy: the projection's pointer fields alias the inbound request
	// (MaxTokens is literally req.Thinking.BudgetTokens), which may be pooled
	// and reused after conversion.
	surface.NeutralReasoning = copyResponsesReasoning(neutralReasoning)
	ctx.SetValue(anthropicNativeRequestSurfaceKey, surface)
}

// neutralThinkingBlockBinding copies a caller's thinking.block_binding onto the neutral
// reasoning, sharing no pointer with the (possibly pooled) inbound request. Nil when unset.
func neutralThinkingBlockBinding(in *AnthropicThinkingBlockBinding) *schemas.ReasoningBlockBinding {
	return (*schemas.ReasoningBlockBinding)(copyThinkingBlockBinding(in))
}

// anthropicThinkingBlockBinding copies the neutral reasoning.block_binding into the
// Anthropic thinking object. Nil when unset.
func anthropicThinkingBlockBinding(in *schemas.ReasoningBlockBinding) *AnthropicThinkingBlockBinding {
	return copyThinkingBlockBinding((*AnthropicThinkingBlockBinding)(in))
}

// copyThinkingBlockBinding deep-copies a thinking.block_binding so the recorded
// witness shares no pointer with the (possibly pooled) inbound request.
func copyThinkingBlockBinding(in *AnthropicThinkingBlockBinding) *AnthropicThinkingBlockBinding {
	if in == nil {
		return nil
	}
	out := AnthropicThinkingBlockBinding{}
	if in.PrefixMismatchBehavior != nil {
		out.PrefixMismatchBehavior = schemas.Ptr(*in.PrefixMismatchBehavior)
	}
	return &out
}

// copyResponsesReasoning deep-copies a reasoning projection so the recorded
// witness shares no pointer with the request it was taken from.
func copyResponsesReasoning(in *schemas.ResponsesParametersReasoning) *schemas.ResponsesParametersReasoning {
	if in == nil {
		return nil
	}
	out := schemas.ResponsesParametersReasoning{}
	copyStr := func(p *string) *string {
		if p == nil {
			return nil
		}
		return schemas.Ptr(*p)
	}
	out.Context = copyStr(in.Context)
	out.Effort = copyStr(in.Effort)
	out.GenerateSummary = copyStr(in.GenerateSummary)
	out.Mode = copyStr(in.Mode)
	out.Summary = copyStr(in.Summary)
	out.Type = copyStr(in.Type)
	if in.MaxTokens != nil {
		out.MaxTokens = schemas.Ptr(*in.MaxTokens)
	}
	out.BlockBinding = neutralThinkingBlockBinding((*AnthropicThinkingBlockBinding)(in.BlockBinding))
	if in.Experimental != nil {
		out.Experimental = &schemas.ResponsesReasoningExperimental{}
		if in.Experimental.Persistent != nil {
			out.Experimental.Persistent = &schemas.ResponsesReasoningPersistent{Deadline: copyStr(in.Experimental.Persistent.Deadline)}
		}
	}
	return &out
}

// experimentalDeadline returns the persistent reasoning deadline an experimental block carries, or nil.
func experimentalDeadline(e *schemas.ResponsesReasoningExperimental) *string {
	if e == nil || e.Persistent == nil {
		return nil
	}
	return e.Persistent.Deadline
}

// neutralReasoningUnchanged reports whether the neutral request still carries
// the reasoning configuration the ingress conversion produced -- i.e. whether
// the restore is recovering what the neutral shape could not express, or would
// be overwriting a decision some layer in between deliberately made.
//
// An ABSENT reasoning is a loss, not a decision: a layer that cleared it (or a
// shape that never carried it, like the "enabled"+budget rewrite whose whole
// problem is that it lands somewhere else) leaves the caller's own thinking
// still the last word on what this request asks for. Anything else present and
// different is an instruction, and it wins.
func neutralReasoningUnchanged(recorded, current *schemas.ResponsesParametersReasoning) bool {
	if current == nil {
		return true
	}
	if recorded == nil {
		return false
	}
	return eqPtr(recorded.Context, current.Context) &&
		eqPtr(recorded.Effort, current.Effort) &&
		eqPtr(recorded.GenerateSummary, current.GenerateSummary) &&
		eqPtr(recorded.Mode, current.Mode) &&
		eqPtr(recorded.Summary, current.Summary) &&
		eqPtr(recorded.Type, current.Type) &&
		eqPtr(recorded.MaxTokens, current.MaxTokens) &&
		(recorded.BlockBinding == nil) == (current.BlockBinding == nil) &&
		(recorded.BlockBinding == nil || eqPtr(recorded.BlockBinding.PrefixMismatchBehavior, current.BlockBinding.PrefixMismatchBehavior)) &&
		(recorded.Experimental == nil) == (current.Experimental == nil) &&
		(recorded.Experimental == nil || (recorded.Experimental.Persistent == nil) == (current.Experimental.Persistent == nil)) &&
		eqPtr(experimentalDeadline(recorded.Experimental), experimentalDeadline(current.Experimental))
}

// eqPtr compares two optional values: equal when both are absent, or both are
// present and hold the same value.
func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// anthropicNativeRequestSurfaceFrom recovers a recorded native Anthropic
// Messages request surface. ok is false for every route that did not come in as
// an Anthropic Messages request -- every OpenAI-shaped inbound dialect included
// -- so those keep the existing behaviour exactly.
func anthropicNativeRequestSurfaceFrom(ctx *schemas.BifrostContext) (anthropicNativeRequestSurface, bool) {
	if ctx == nil {
		return anthropicNativeRequestSurface{}, false
	}
	surface, ok := ctx.Value(anthropicNativeRequestSurfaceKey).(anthropicNativeRequestSurface)
	return surface, ok
}

// NativeThinkingBlockBinding returns a copy of the caller's thinking.block_binding when the
// request arrived as a native Anthropic Messages body, or nil. Hosts that rebuild the thinking
// object in their own request shape (Bedrock Converse) reattach it from here.
func NativeThinkingBlockBinding(ctx *schemas.BifrostContext) *AnthropicThinkingBlockBinding {
	surface, ok := anthropicNativeRequestSurfaceFrom(ctx)
	if !ok {
		return nil
	}
	return copyThinkingBlockBinding(surface.BlockBinding)
}

// compatDroppedParams reports which parameters the built-in compat plugin
// removed because the model catalog did not allowlist them.
//
// That distinction is what keeps the restore honest. An absent neutral value can
// mean two different things: the conversion could not carry it (the loss this
// witness exists to recover), or a layer removed it ON PURPOSE because the model
// does not accept it. Restoring the second kind would hand the provider back
// exactly the parameter the plugin removed to make the request servable. The
// plugin publishes what it dropped on the context, so the two are separable
// rather than guessed at.
func compatDroppedParams(ctx *schemas.BifrostContext) map[string]bool {
	if ctx == nil {
		return nil
	}
	dropped, ok := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string)
	if !ok || len(dropped) == 0 {
		return nil
	}
	set := make(map[string]bool, len(dropped))
	for _, name := range dropped {
		set[name] = true
	}
	return set
}

// restoreThinkingBlockBinding puts the caller's thinking.block_binding back on the
// egress thinking object. The neutral reasoning shape has no slot for it, so the
// converter rebuilds thinking without it -- and for "adaptive", the mode the
// prefix-check models require, the thinking object is always rebuilt rather than
// restored. It is reattached whatever thinking type the egress settled on, as long
// as that type can carry it and the host accepts the beta: a plugin that turned
// thinking off, or a fallback onto a host without the beta, simply leaves it off.
func restoreThinkingBlockBinding(req *AnthropicMessageRequest, binding *AnthropicThinkingBlockBinding, provider schemas.ModelProvider) {
	if binding == nil || req.Thinking == nil || req.Thinking.BlockBinding != nil {
		return
	}
	if !ProviderFeatures[provider].ThinkingBinding || !thinkingTypeTakesBlockBinding(req.Thinking.Type) {
		return
	}
	req.Thinking.BlockBinding = copyThinkingBlockBinding(binding)
}

// restoreNativeAnthropicRequestSurface puts back the parts of the caller's own
// Anthropic Messages request that the round trip through the neutral shape
// could not carry. It is a no-op unless this request arrived as a native
// Anthropic Messages body AND the target model is one whose surface this build
// forwards rather than guesses at, so it cannot change any other inbound
// dialect or any other model.
//
// It is called from BuildAnthropicResponsesRequestBody rather than from
// ToAnthropicResponsesRequest, and deliberately AFTER the shared
// stripUnsupportedAnthropicFields pass: that pass rewrites thinking for the
// whole adaptive-only family one step later, so a restore inside the converter
// would be silently undone (the lesson the DeepSeek effort refresh in this same
// builder already carries). Restoring after it also means the shared strip needs
// no exemption of its own, so its other caller -- the OpenAI-shaped chat path,
// which promotes thinking out of ExtraParams -- keeps its behaviour untouched.
// The builder is the single call site of the converter, so nothing loses the
// restore by it living here.
func restoreNativeAnthropicRequestSurface(ctx *schemas.BifrostContext, req *AnthropicMessageRequest, params *schemas.ResponsesParameters, provider schemas.ModelProvider, capModel string) {
	if req == nil {
		return
	}
	surface, ok := anthropicNativeRequestSurfaceFrom(ctx)
	if !ok {
		// Not a native Anthropic Messages ingress: keep upstream's behaviour.
		return
	}
	caps := schemas.ResolveModelCaps(provider, capModel)

	// The neutral request as it stands at egress: what the caller's own values
	// are checked against below. A request built without parameters at all
	// reads as one carrying none, so every check below is a plain field read.
	neutral := params
	if neutral == nil {
		neutral = &schemas.ResponsesParameters{}
	}

	dropped := compatDroppedParams(ctx)

	if surface.Thinking != nil && preserveNativeThinking(caps, surface.Thinking.Type) &&
		!dropped["reasoning"] &&
		neutralReasoningUnchanged(surface.NeutralReasoning, neutral.Reasoning) {
		restored := *surface.Thinking
		req.Thinking = &restored
		// An effort the caller did not send is also a substitution. The
		// "enabled" branch in ToBifrostResponsesRequest derives an effort from
		// budget_tokens; with the caller's budget restored, that derived effort
		// is this converter's invention, so it is cleared unless the caller sent
		// one themselves (anthropicNativeEffort is recorded only when they did).
		// An effort the caller DID send is left exactly as the conversion
		// produced it: Anthropic documents effort as independent of thinking.
		if _, callerSentEffort := anthropicNativeEffortFrom(ctx); !callerSentEffort &&
			req.OutputConfig != nil && req.OutputConfig.Effort != nil {
			req.OutputConfig.Effort = nil
			if req.OutputConfig.Format == nil && req.OutputConfig.TaskBudget == nil {
				req.OutputConfig = nil
			}
		}
		// The caller's budget_tokens is restored against a max_tokens that may
		// have been lowered since they sent it -- clampToModelOutputCeiling runs
		// in the strip pass this restore deliberately follows -- so a budget that
		// was valid on the way in can exceed the ceiling on the way out. The raw
		// path refits it (fitRawThinkingBudget); the typed path has to do the same
		// or it sends a request the provider rejects. Only "enabled" carries a
		// budget; the adaptive family does not.
		if restored.Type == "enabled" && restored.BudgetTokens != nil &&
			surface.MaxTokens > 0 && req.MaxTokens < surface.MaxTokens {
			// Only a max_tokens that was LOWERED after the caller sent it is
			// refitted. A budget that never fitted the caller's OWN max_tokens
			// is their request as written, and forwarding it verbatim -- letting
			// the provider answer for it -- is exactly what this restore is for;
			// silently rewriting it would be the substitution being fixed.
			var effort *string
			if req.OutputConfig != nil {
				effort = req.OutputConfig.Effort
			}
			if fitted, ok := fitThinkingBudget(restored.BudgetTokens, effort, req.MaxTokens); ok {
				req.Thinking.BudgetTokens = schemas.Ptr(fitted)
			} else {
				// The lowered max_tokens leaves no room for any budget, which is
				// how the strip pass and the raw path both resolve this.
				req.Thinking = nil
			}
		}
	}

	restoreThinkingBlockBinding(req, surface.BlockBinding, provider)

	// Sampling is deliberately NOT restored, and the reason is worth keeping
	// here: this family is adaptive-only, and ToAnthropicResponsesRequest skips
	// temperature/top_p and deletes top_k for exactly that reason -- upstream
	// records those as a 400 from the provider for the adaptive-only models,
	// Sonnet 5.5 among them (DefaultAdaptiveOnlyThinking covers IsSonnet5Plus).
	//
	// The raw/passthrough path does forward all three, so the two paths answer
	// the same body differently, and that divergence is real. But restoring the
	// three here resolves it in the direction that can only ADD provider
	// rejections to requests which work today, on an assumption about Sonnet
	// 5.5's surface this change has never verified against a live provider. If
	// the 400 is real the fix belongs on the passthrough side instead, which is
	// a behaviour change for byte-faithful forwarding and the maintainers' call.
	//
	// thinking and output_config.effort are restored above on a different
	// footing: between_tools is documented as Sonnet 5.5's lowest accepted
	// setting, and effort is documented as independent of thinking.
}

// SetResponsesStreamPassthrough marks this request's Anthropic reverse stream
// conversion as running on the Claude Code passthrough path (raw upstream frames
// interleaved with converted ones). The converter keeps raw upstream text
// authoritative while still consuming indices for collapsed server-tool results.
func SetResponsesStreamPassthrough(ctx *schemas.BifrostContext) {
	getOrCreateAnthropicToResponsesStreamState(ctx).passthrough = true
}

// AcquireAnthropicResponsesStreamState gets an Anthropic responses stream state from the pool.
func AcquireAnthropicResponsesStreamState() *AnthropicResponsesStreamState {
	state := anthropicResponsesStreamStatePool.Get().(*AnthropicResponsesStreamState)
	// Clear maps (they're already initialized from New or previous flush)
	// Only initialize if nil (shouldn't happen, but defensive)
	if state.ContentIndexToOutputIndex == nil {
		state.ContentIndexToOutputIndex = make(map[int]int)
	} else {
		clear(state.ContentIndexToOutputIndex)
	}
	if state.InputJSONBuffers == nil {
		state.InputJSONBuffers = make(map[int]string)
	} else {
		clear(state.InputJSONBuffers)
	}
	if state.InputJSONPurposes == nil {
		state.InputJSONPurposes = make(map[int]anthropicInputJSONBufferKind)
	} else {
		clear(state.InputJSONPurposes)
	}
	if state.ContentIndexToBlockType == nil {
		state.ContentIndexToBlockType = make(map[int]AnthropicContentBlockType)
	} else {
		clear(state.ContentIndexToBlockType)
	}
	if state.ToolArgumentBuffers == nil {
		state.ToolArgumentBuffers = make(map[int]string)
	} else {
		clear(state.ToolArgumentBuffers)
	}
	if state.MCPCallOutputIndices == nil {
		state.MCPCallOutputIndices = make(map[int]bool)
	} else {
		clear(state.MCPCallOutputIndices)
	}
	if state.ItemIDs == nil {
		state.ItemIDs = make(map[int]string)
	} else {
		clear(state.ItemIDs)
	}
	if state.ReasoningSignatures == nil {
		state.ReasoningSignatures = make(map[int]string)
	} else {
		clear(state.ReasoningSignatures)
	}
	if state.TextContentIndices == nil {
		state.TextContentIndices = make(map[int]bool)
	} else {
		clear(state.TextContentIndices)
	}
	if state.ReasoningContentIndices == nil {
		state.ReasoningContentIndices = make(map[int]bool)
	} else {
		clear(state.ReasoningContentIndices)
	}
	if state.TextBuffers == nil {
		state.TextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.TextBuffers)
	}
	if state.ReasoningTextBuffers == nil {
		state.ReasoningTextBuffers = make(map[int]*strings.Builder)
	} else {
		clear(state.ReasoningTextBuffers)
	}
	if state.CompactionContentIndices == nil {
		state.CompactionContentIndices = make(map[int]*schemas.CacheControl)
	} else {
		clear(state.CompactionContentIndices)
	}
	if state.CompactionToolChanges == nil {
		state.CompactionToolChanges = make(map[int][]schemas.ResponsesMessageContentBlock)
	} else {
		clear(state.CompactionToolChanges)
	}
	if state.OutputItems == nil {
		state.OutputItems = make(map[int]*schemas.ResponsesMessage)
	} else {
		clear(state.OutputItems)
	}
	// Reset other fields
	state.ComputerToolID = nil
	state.WebSearchToolID = nil
	state.WebSearchOutputIndex = nil
	state.WebSearchResult = nil
	state.WebSearchQuery = nil
	state.WebSearchCaller = nil
	state.WebFetchToolID = nil
	state.WebFetchOutputIndex = nil
	state.WebFetchURL = nil
	state.WebFetchResult = nil
	state.AdvisorToolID = nil
	state.AdvisorOutputIndex = nil
	state.AdvisorResult = nil
	state.ToolSearchToolID = nil
	state.ToolSearchToolName = nil
	state.ToolSearchOutputIndex = nil
	state.ToolSearchResult = nil
	state.ToolSearchInput = nil
	state.codeExecCalls = nil
	state.CodeExecResult = nil
	state.Container = nil
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.StopReason = nil
	state.StopDetails = nil
	state.StopSequence = nil
	state.SafeguardResults = nil
	state.Model = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.HasEmittedMessageDelta = false
	state.StartUsage = nil
	state.StructuredOutputToolName = ""
	state.StructuredOutputIndex = nil
	state.UsedStructuredOutputTool = false
	state.SeenRealToolCall = false
	return state
}

// ReleaseAnthropicResponsesStreamState returns an Anthropic responses stream state to the pool.
func ReleaseAnthropicResponsesStreamState(state *AnthropicResponsesStreamState) {
	if state != nil {
		state.flush() // Clean before returning to pool
		anthropicResponsesStreamStatePool.Put(state)
	}
}

// webSearchToolMessage builds the tool message of the open web_search_call from the stream state.
func (state *AnthropicResponsesStreamState) webSearchToolMessage(action *schemas.ResponsesWebSearchToolCallAction) *schemas.ResponsesToolMessage {
	toolMsg := &schemas.ResponsesToolMessage{
		CallID: state.WebSearchToolID,
		Action: &schemas.ResponsesToolMessageActionStruct{ResponsesWebSearchToolCallAction: action},
	}
	if state.WebSearchCaller != nil {
		toolMsg.Caller = &schemas.ResponsesToolCaller{
			Type:   string(state.WebSearchCaller.Type),
			ToolID: state.WebSearchCaller.ToolID,
		}
	}
	return toolMsg
}

// startLateWebSearchResult opens a result-only web_search_call (isWebSearchResultOnlyCall)
// for a web_search_tool_result whose server_tool_use was in the previous assistant message.
// The result arrives complete, so the item is finished from output_item.added on; the
// web_search_tool_result stop path emits its output_item.done.
func (state *AnthropicResponsesStreamState) startLateWebSearchResult(chunk *AnthropicStreamEvent, outputIndex int, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	state.WebSearchToolID = chunk.ContentBlock.ToolUseID
	state.WebSearchOutputIndex = schemas.Ptr(outputIndex)
	state.WebSearchQuery = nil
	state.WebSearchCaller = chunk.ContentBlock.Caller
	state.WebSearchResult = chunk.ContentBlock
	state.ItemIDs[outputIndex] = *chunk.ContentBlock.ToolUseID
	if chunk.Index != nil {
		delete(state.ContentIndexToBlockType, *chunk.Index)
	}

	action := &schemas.ResponsesWebSearchToolCallAction{Type: "search"}
	if chunk.ContentBlock.Content != nil && len(chunk.ContentBlock.Content.ContentBlocks) > 0 {
		action.Sources = extractWebSearchSources(chunk.ContentBlock.Content.ContentBlocks, true)
	}
	return []*schemas.BifrostResponsesStreamResponse{{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
		SequenceNumber: sequenceNumber,
		OutputIndex:    schemas.Ptr(outputIndex),
		ContentIndex:   chunk.Index,
		Item: &schemas.ResponsesMessage{
			ID:                   chunk.ContentBlock.ToolUseID,
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			Status:               schemas.Ptr("completed"),
			ResponsesToolMessage: state.webSearchToolMessage(action),
		},
	}}
}

// closeDeferredWebSearch emits output_item.done for a web_search server_tool_use that is
// still open when the message ends: Anthropic deferred the search (called beside a client
// tool, or the turn paused), so no web_search_tool_result follows in this message. The item
// stays in_progress (isWebSearchPendingCall) and carries its query, so the client receives
// a closed server_tool_use it can send back unchanged. Returns nil when no search is open.
func (state *AnthropicResponsesStreamState) closeDeferredWebSearch(sequenceNumber int) *schemas.BifrostResponsesStreamResponse {
	if state.WebSearchToolID == nil || state.WebSearchResult != nil {
		return nil
	}
	action := &schemas.ResponsesWebSearchToolCallAction{Type: "search"}
	if state.WebSearchQuery != nil && *state.WebSearchQuery != "" {
		action.Query = state.WebSearchQuery
		action.Queries = []string{*state.WebSearchQuery}
	}
	done := &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber: sequenceNumber,
		OutputIndex:    state.WebSearchOutputIndex,
		Item: &schemas.ResponsesMessage{
			ID:                   state.WebSearchToolID,
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			Status:               schemas.Ptr("in_progress"),
			ResponsesToolMessage: state.webSearchToolMessage(action),
		},
	}
	state.storeWebSearchOutputItem(state.WebSearchOutputIndex, done.Item)
	state.WebSearchToolID = nil
	state.WebSearchOutputIndex = nil
	state.WebSearchQuery = nil
	state.WebSearchCaller = nil
	return done
}

// startLateCodeExecResult opens a result-only code_interpreter_call for a *_tool_result
// whose server_tool_use was in the previous assistant message. The call's ToolName stays
// nil, which tells the block-stop path to build the item from the result alone.
func (state *AnthropicResponsesStreamState) startLateCodeExecResult(chunk *AnthropicStreamEvent, outputIndex int, sequenceNumber int) []*schemas.BifrostResponsesStreamResponse {
	state.codeExecCalls = append(state.codeExecCalls, anthropicCodeExecCall{ToolID: chunk.ContentBlock.ToolUseID, OutputIndex: schemas.Ptr(outputIndex)})
	state.CodeExecResult = chunk.ContentBlock
	state.ItemIDs[outputIndex] = *chunk.ContentBlock.ToolUseID

	item := newCodeExecResultOnlyCall(*chunk.ContentBlock.ToolUseID, *chunk.ContentBlock)
	return []*schemas.BifrostResponsesStreamResponse{{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
		SequenceNumber: sequenceNumber,
		OutputIndex:    schemas.Ptr(outputIndex),
		ContentIndex:   chunk.Index,
		Item:           &item,
	}}
}

// closeDeferredCodeExec is closeDeferredWebSearch for code-execution calls: it emits an
// in_progress output_item.done for the first call whose result has not arrived when the
// message ends. Returns nil when none is left, so callers repeat until then.
func (state *AnthropicResponsesStreamState) closeDeferredCodeExec(sequenceNumber int) *schemas.BifrostResponsesStreamResponse {
	i := slices.IndexFunc(state.codeExecCalls, func(call anthropicCodeExecCall) bool {
		return state.CodeExecResult == nil || *call.ToolID != *state.CodeExecResult.ToolUseID
	})
	if i < 0 {
		return nil
	}
	call := state.codeExecCalls[i]
	serverBlock := AnthropicContentBlock{
		Type: AnthropicContentBlockTypeServerToolUse,
		ID:   call.ToolID,
		Name: call.ToolName,
	}
	if call.Input != "" {
		serverBlock.Input = json.RawMessage(call.Input)
	}
	item := buildBifrostCodeExecutionCall(serverBlock)
	done := &schemas.BifrostResponsesStreamResponse{
		Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
		SequenceNumber: sequenceNumber,
		OutputIndex:    call.OutputIndex,
		Item:           &item,
	}
	state.storeCodeExecOutputItem(call.OutputIndex, &item)
	state.codeExecCalls = slices.Delete(state.codeExecCalls, i, i+1)
	return done
}

// storeCodeExecOutputItem keeps a closed code_interpreter_call for response.completed.
// The item is cloned because the emitted one is handed to the consumer.
func (state *AnthropicResponsesStreamState) storeCodeExecOutputItem(outputIdx *int, item *schemas.ResponsesMessage) {
	if outputIdx == nil || state.OutputItems == nil {
		return
	}
	cloned := *item
	if item.ResponsesToolMessage != nil {
		clonedToolMsg := *item.ResponsesToolMessage
		if ci := clonedToolMsg.ResponsesCodeInterpreterToolCall; ci != nil {
			clonedCI := *ci
			clonedToolMsg.ResponsesCodeInterpreterToolCall = &clonedCI
		}
		if cec := clonedToolMsg.ResponsesCodeExecutionCall; cec != nil {
			clonedCEC := *cec
			clonedToolMsg.ResponsesCodeExecutionCall = &clonedCEC
		}
		cloned.ResponsesToolMessage = &clonedToolMsg
	}
	state.OutputItems[*outputIdx] = &cloned
}

// storeWebSearchOutputItem keeps a closed web_search_call for the response.completed output
// built at message_stop, as the advisor and web_fetch paths do for their items. The item is
// cloned because the emitted one is handed to the consumer.
func (state *AnthropicResponsesStreamState) storeWebSearchOutputItem(outputIdx *int, item *schemas.ResponsesMessage) {
	if outputIdx == nil || state.OutputItems == nil {
		return
	}
	cloned := *item
	if item.ResponsesToolMessage != nil {
		clonedToolMsg := *item.ResponsesToolMessage
		cloned.ResponsesToolMessage = &clonedToolMsg
	}
	state.OutputItems[*outputIdx] = &cloned
}

// flush resets the state of the stream state to its initial values
func (state *AnthropicResponsesStreamState) flush() {
	state.InputJSONBuffers = nil
	state.InputJSONPurposes = nil
	state.ComputerToolID = nil
	state.WebSearchToolID = nil
	state.WebSearchOutputIndex = nil
	state.WebSearchResult = nil
	state.WebSearchQuery = nil
	state.WebSearchCaller = nil
	state.WebFetchToolID = nil
	state.WebFetchOutputIndex = nil
	state.WebFetchURL = nil
	state.WebFetchResult = nil
	state.AdvisorToolID = nil
	state.AdvisorOutputIndex = nil
	state.AdvisorResult = nil
	state.ToolSearchToolID = nil
	state.ToolSearchToolName = nil
	state.ToolSearchOutputIndex = nil
	state.ToolSearchResult = nil
	state.ToolSearchInput = nil
	state.codeExecCalls = nil
	state.CodeExecResult = nil
	state.Container = nil
	state.ContentIndexToOutputIndex = nil
	state.ContentIndexToBlockType = nil
	state.ToolArgumentBuffers = nil
	state.MCPCallOutputIndices = nil
	state.ItemIDs = nil
	state.ReasoningSignatures = nil
	state.TextContentIndices = nil
	state.ReasoningContentIndices = nil
	state.TextBuffers = nil
	state.ReasoningTextBuffers = nil
	state.CompactionContentIndices = nil
	state.CompactionToolChanges = nil
	state.OutputItems = nil
	state.CurrentOutputIndex = 0
	state.MessageID = nil
	state.StopReason = nil
	state.StopDetails = nil
	state.StopSequence = nil
	state.SafeguardResults = nil
	state.Model = nil
	state.CreatedAt = int(time.Now().Unix())
	state.HasEmittedCreated = false
	state.HasEmittedInProgress = false
	state.HasEmittedMessageDelta = false
	state.StartUsage = nil
	state.StructuredOutputToolName = ""
	state.StructuredOutputIndex = nil
	state.UsedStructuredOutputTool = false
	state.SeenRealToolCall = false
}

// isCompactionItem checks if a ResponsesMessage represents a compaction item
// (a message with a compaction content block as its first content block)
func isCompactionItem(item *schemas.ResponsesMessage) bool {
	return item != nil && item.Type != nil &&
		*item.Type == schemas.ResponsesMessageTypeMessage &&
		item.Content != nil && len(item.Content.ContentBlocks) > 0 &&
		item.Content.ContentBlocks[0].Type == schemas.ResponsesOutputMessageContentTypeCompaction
}

// isFallbackItem checks if a ResponsesMessage represents a server-side fallback
// boundary item (a message with a fallback content block as its first content block).
func isFallbackItem(item *schemas.ResponsesMessage) bool {
	return item != nil && item.Type != nil &&
		*item.Type == schemas.ResponsesMessageTypeMessage &&
		item.Content != nil && len(item.Content.ContentBlocks) > 0 &&
		item.Content.ContentBlocks[0].Type == schemas.ResponsesOutputMessageContentTypeFallback
}

// getOrCreateOutputIndex returns the output index for a given content index, creating a new one if needed
func (state *AnthropicResponsesStreamState) getOrCreateOutputIndex(contentIndex *int) int {
	if contentIndex == nil {
		// If no content index, create a new output index
		outputIndex := state.CurrentOutputIndex
		state.CurrentOutputIndex++
		return outputIndex
	}

	if outputIndex, exists := state.ContentIndexToOutputIndex[*contentIndex]; exists {
		return outputIndex
	}

	// Create new output index for this content index
	outputIndex := state.CurrentOutputIndex
	state.CurrentOutputIndex++
	state.ContentIndexToOutputIndex[*contentIndex] = outputIndex
	return outputIndex
}

// anthropicResponsesItemID keeps synthesized item IDs replayable on OpenAI.
func anthropicResponsesItemID(messageID *string, kind string, index int) string {
	if messageID == nil {
		return fmt.Sprintf("%s_%d", kind, index)
	}
	id := fmt.Sprintf("msg_%s_%s_%d", *messageID, kind, index)
	if len(id) <= 64 {
		return id
	}
	digest := sha256.Sum256([]byte(id))
	return fmt.Sprintf("msg_%x", digest[:24])
}

// ToBifrostResponsesStream converts an Anthropic stream event to a Bifrost Responses Stream response
// It maintains state via the state for handling multi-chunk conversions like computer tools
// Returns a slice of responses to support cases where a single event produces multiple responses
func (chunk *AnthropicStreamEvent) ToBifrostResponsesStream(ctx context.Context, sequenceNumber int, state *AnthropicResponsesStreamState) ([]*schemas.BifrostResponsesStreamResponse, *schemas.BifrostError, bool) {
	switch chunk.Type {
	case AnthropicStreamEventTypeSafeguardsUpdate:
		return []*schemas.BifrostResponsesStreamResponse{{
			Type:             schemas.ResponsesStreamResponseTypeSafeguardsUpdate,
			SequenceNumber:   sequenceNumber,
			SafeguardResults: chunk.SafeguardResults,
		}}, nil, false
	case AnthropicStreamEventTypeMessageStart:
		// Message start - emit response.created and response.in_progress (OpenAI-style lifecycle)
		if chunk.Message != nil {
			state.MessageID = &chunk.Message.ID
			state.Model = &chunk.Message.Model
			// Use the state's CreatedAt for consistency
			if state.CreatedAt == 0 {
				state.CreatedAt = int(time.Now().Unix())
			}

			var responses []*schemas.BifrostResponsesStreamResponse

			// Emit response.created
			if !state.HasEmittedCreated {
				response := &schemas.BifrostResponsesResponse{
					ID:        state.MessageID,
					CreatedAt: state.CreatedAt,
				}
				if state.Model != nil {
					response.Model = *state.Model
				}
				// Forward cache diagnostics from message_start (cache-diagnosis-2026-04-07).
				if chunk.Message.Diagnostics != nil {
					response.Diagnostics = chunk.Message.Diagnostics
				}
				// input_transformations rides message_start (thinking-binding-controls-2026-08-01).
				if chunk.Message.InputTransformations != nil {
					response.InputTransformations = chunk.Message.InputTransformations
				}
				// Forward safeguard_results nested in message_start.message (Claude
				// Code auto-mode classifier) so the egress can rebuild it.
				if len(chunk.Message.SafeguardResults) > 0 {
					response.SafeguardResults = chunk.Message.SafeguardResults
				}
				// Forward input usage from message_start so clients see cache metrics early
				if chunk.Message.Usage != nil {
					// Also keep it: Anthropic's counters are per-request totals, and
					// an output-only message_delta omits the input side entirely.
					state.StartUsage = chunk.Message.Usage
					response.Usage = &schemas.ResponsesResponseUsage{
						InputTokens:  chunk.Message.Usage.InputTokens,
						OutputTokens: chunk.Message.Usage.OutputTokens,
						TotalTokens:  chunk.Message.Usage.InputTokens + chunk.Message.Usage.OutputTokens,
					}
					cacheCreation := anthropicCacheCreationTotal(chunk.Message.Usage)
					if chunk.Message.Usage.CacheReadInputTokens > 0 || cacheCreation > 0 {
						inputTokensDetails := &schemas.ResponsesResponseInputTokens{
							CachedReadTokens:  chunk.Message.Usage.CacheReadInputTokens,
							CachedWriteTokens: cacheCreation,
						}
						if chunk.Message.Usage.CacheCreation.Ephemeral5mInputTokens > 0 || chunk.Message.Usage.CacheCreation.Ephemeral1hInputTokens > 0 {
							inputTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{
								CachedWriteTokens5m: chunk.Message.Usage.CacheCreation.Ephemeral5mInputTokens,
								CachedWriteTokens1h: chunk.Message.Usage.CacheCreation.Ephemeral1hInputTokens,
							}
						}
						response.Usage.InputTokensDetails = inputTokensDetails
						// Bifrost convention: InputTokens includes cached tokens
						response.Usage.InputTokens += chunk.Message.Usage.CacheReadInputTokens + cacheCreation
						response.Usage.TotalTokens += chunk.Message.Usage.CacheReadInputTokens + cacheCreation
					}
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeCreated,
					SequenceNumber: sequenceNumber,
					Response:       response,
				})
				state.HasEmittedCreated = true
			}

			// Emit response.in_progress
			if !state.HasEmittedInProgress {
				response := &schemas.BifrostResponsesResponse{
					ID:        state.MessageID,
					CreatedAt: state.CreatedAt, // Use same timestamp
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeInProgress,
					SequenceNumber: sequenceNumber + len(responses),
					Response:       response,
				})
				state.HasEmittedInProgress = true
			}

			if len(responses) > 0 {
				return responses, nil, false
			}
		}

	case AnthropicStreamEventTypeContentBlockStart:
		// Content block start - emit output_item.added (OpenAI-style)
		if chunk.ContentBlock != nil && chunk.Index != nil {
			// A data-less redacted_thinking block contributes nothing; skip it
			// before reserving an output index so later items keep their
			// positions in response.completed output.
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeRedactedThinking &&
				(chunk.ContentBlock.Data == nil || *chunk.ContentBlock.Data == "") {
				state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeRedactedThinking
				return nil, nil, false
			}

			outputIndex := state.getOrCreateOutputIndex(chunk.Index)

			if chunk.ContentBlock.Type == AnthropicContentBlockTypeToolUse &&
				chunk.ContentBlock.Name != nil &&
				*chunk.ContentBlock.Name == string(AnthropicToolNameComputer) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				// Start accumulating computer tool
				state.ComputerToolID = chunk.ContentBlock.ID
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferComputer)

				// Emit output_item.added for computer_call
				item := &schemas.ResponsesMessage{
					ID:   chunk.ContentBlock.ID,
					Type: schemas.Ptr(schemas.ResponsesMessageTypeComputerCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: chunk.ContentBlock.ID,
					},
				}

				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			}

			// Handle web_search server_tool_use (query block)
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse &&
				chunk.ContentBlock.Name != nil &&
				*chunk.ContentBlock.Name == string(AnthropicToolNameWebSearch) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				// web_search server_tool_use usually arrives pre-populated (query in
				// input, not streamed). Keep a buffer anyway so unusual input_json_delta
				// events are swallowed and can be used as a fallback on block stop.
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferWebSearch)
				state.WebSearchToolID = chunk.ContentBlock.ID
				state.WebSearchOutputIndex = schemas.Ptr(outputIndex)
				state.WebSearchQuery = nil
				if q := providerUtils.GetJSONField(chunk.ContentBlock.Input, "query"); q.Exists() && q.Type == gjson.String {
					state.WebSearchQuery = schemas.Ptr(q.Str)
				}
				state.WebSearchCaller = chunk.ContentBlock.Caller

				// Store item ID
				state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID

				wsAction := &schemas.ResponsesWebSearchToolCallAction{Type: "search"}
				if state.WebSearchQuery != nil {
					wsAction.Query = state.WebSearchQuery
					wsAction.Queries = []string{*state.WebSearchQuery}
				}
				toolMsg := &schemas.ResponsesToolMessage{
					CallID: chunk.ContentBlock.ID,
					Action: &schemas.ResponsesToolMessageActionStruct{ResponsesWebSearchToolCallAction: wsAction},
				}
				if state.WebSearchCaller != nil {
					toolMsg.Caller = &schemas.ResponsesToolCaller{
						Type:   string(state.WebSearchCaller.Type),
						ToolID: state.WebSearchCaller.ToolID,
					}
				}

				// Emit output_item.added for web_search_call
				item := &schemas.ResponsesMessage{
					ID:                   chunk.ContentBlock.ID,
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status:               schemas.Ptr("in_progress"),
					ResponsesToolMessage: toolMsg,
				}

				var responses []*schemas.BifrostResponsesStreamResponse

				// Emit output_item.added
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Emit web_search_call.in_progress
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebSearchCallInProgress,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         chunk.ContentBlock.ID,
				})

				// Emit web_search_call.searching
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebSearchCallSearching,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         chunk.ContentBlock.ID,
				})

				return responses, nil, false
			}

			// Handle web_search_tool_result block (results arrive)
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeWebSearchToolResult &&
				chunk.ContentBlock.ToolUseID != nil {

				// Track that this content index is a web search result block
				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeWebSearchToolResult
				}

				// Check if this matches our active web search
				if state.WebSearchToolID != nil && *state.WebSearchToolID == *chunk.ContentBlock.ToolUseID {

					// Store the result block (arrives complete with all sources)
					state.WebSearchResult = chunk.ContentBlock

					if chunk.Index != nil {
						delete(state.ContentIndexToBlockType, *chunk.Index)
					}

					// Emit web_search_call.completed
					return []*schemas.BifrostResponsesStreamResponse{{
						Type:           schemas.ResponsesStreamResponseTypeWebSearchCallCompleted,
						SequenceNumber: sequenceNumber,
						OutputIndex:    state.WebSearchOutputIndex,
						ItemID:         chunk.ContentBlock.ToolUseID,
					}}, nil, false
				}

				// No search open in this message: the result of a search Anthropic deferred in
				// the previous assistant message. Emit it as a result-only web_search_call
				// (isWebSearchResultOnlyCall) so clients can replay it; the shared
				// web_search_tool_result stop path below emits its output_item.done.
				if state.WebSearchToolID == nil {
					return state.startLateWebSearchResult(chunk, outputIndex, sequenceNumber), nil, false
				}

				// A result for a different search than the open one: skip (shouldn't happen)
				return nil, nil, false
			}

			// Handle tool_search server_tool_use (server-side tool_search query block).
			// Anthropic runs the search server-side and returns a tool_search_tool_result
			// carrying tool_references to the discovered (deferred) tools; the model then
			// emits a normal tool_use to call one. Mirrors the web_search query path.
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse &&
				chunk.ContentBlock.Name != nil &&
				isAnthropicToolSearchToolName(*chunk.ContentBlock.Name) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				// Suppress the query input_json deltas via the shared input-buffer path;
				// the search is run server-side, so we only care about the result block.
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferToolSearch)
				state.ToolSearchToolID = chunk.ContentBlock.ID
				state.ToolSearchToolName = chunk.ContentBlock.Name
				state.ToolSearchOutputIndex = schemas.Ptr(outputIndex)
				state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID
				// Mark block type so content_block_stop doesn't emit a generic message done
				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeServerToolUse
					state.TextContentIndices[*chunk.Index] = false
				}

				// Emit output_item.added for the tool_search_call (completed at result block-stop)
				item := &schemas.ResponsesMessage{
					ID:     chunk.ContentBlock.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
					Status: schemas.Ptr("in_progress"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: chunk.ContentBlock.ID,
						Name:   chunk.ContentBlock.Name,
					},
				}
				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			}

			// Handle tool_search_tool_result block (the discovered tool_references arrive).
			// Store it; the tool_search_call output_item.done (carrying tool_references) is
			// emitted on this block's content_block_stop. Mirrors web_search_tool_result.
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeToolSearchToolResult &&
				chunk.ContentBlock.ToolUseID != nil {

				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeToolSearchToolResult
				}

				if state.ToolSearchToolID != nil && *state.ToolSearchToolID == *chunk.ContentBlock.ToolUseID {
					// Store the result block (arrives complete with all tool_references)
					state.ToolSearchResult = chunk.ContentBlock
				}

				// Defer the done to content_block_stop (don't drop the block)
				return nil, nil, false
			}

			// Handle web_fetch server_tool_use (fetch block)
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse &&
				chunk.ContentBlock.Name != nil &&
				*chunk.ContentBlock.Name == string(AnthropicToolNameWebFetch) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferWebFetch)
				state.WebFetchToolID = chunk.ContentBlock.ID
				state.WebFetchOutputIndex = schemas.Ptr(outputIndex)
				state.WebFetchURL = nil
				if u := providerUtils.GetJSONField(chunk.ContentBlock.Input, "url"); u.Exists() && u.Type == gjson.String {
					state.WebFetchURL = schemas.Ptr(u.Str)
				}

				state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID

				toolMsg := &schemas.ResponsesToolMessage{
					CallID: chunk.ContentBlock.ID,
				}
				if state.WebFetchURL != nil {
					toolMsg.Action = &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebFetchToolCallAction: &schemas.ResponsesWebFetchToolCallAction{
							Type: "fetch",
							URL:  *state.WebFetchURL,
						},
					}
				}
				// Preserve the programmatic-tool-calling caller (set when this fetch was
				// spawned from inside the code-execution sandbox), mirroring web_search.
				if chunk.ContentBlock.Caller != nil {
					toolMsg.Caller = &schemas.ResponsesToolCaller{
						Type:   string(chunk.ContentBlock.Caller.Type),
						ToolID: chunk.ContentBlock.Caller.ToolID,
					}
				}
				item := &schemas.ResponsesMessage{
					ID:                   chunk.ContentBlock.ID,
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebFetchCall),
					Status:               schemas.Ptr("in_progress"),
					ResponsesToolMessage: toolMsg,
				}

				var responses []*schemas.BifrostResponsesStreamResponse

				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebFetchCallInProgress,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         chunk.ContentBlock.ID,
				})

				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeWebFetchCallFetching,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ItemID:         chunk.ContentBlock.ID,
				})

				return responses, nil, false
			}

			// Handle web_fetch_tool_result block
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeWebFetchToolResult &&
				chunk.ContentBlock.ToolUseID != nil {

				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeWebFetchToolResult
				}

				if state.WebFetchToolID != nil && *state.WebFetchToolID == *chunk.ContentBlock.ToolUseID {
					if chunk.Index != nil {
						delete(state.ContentIndexToBlockType, *chunk.Index)
					}

					// Remember that the result block arrived; its content is not
					// represented in the Responses model (handled server-side), but its
					// presence drives the web_fetch_call output_item.done at the result
					// block's content_block_stop (mirrors web_search).
					state.WebFetchResult = chunk.ContentBlock

					return []*schemas.BifrostResponsesStreamResponse{{
						Type:           schemas.ResponsesStreamResponseTypeWebFetchCallCompleted,
						SequenceNumber: sequenceNumber,
						OutputIndex:    state.WebFetchOutputIndex,
						ItemID:         chunk.ContentBlock.ToolUseID,
					}}, nil, false
				}

				return nil, nil, false
			}

			// Handle advisor server_tool_use (the call; input is always empty).
			// The paired advisor_tool_result is emitted as output_item.done when
			// the result block's content_block_stop arrives (mirrors web_search).
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse &&
				chunk.ContentBlock.Name != nil &&
				*chunk.ContentBlock.Name == string(AnthropicToolNameAdvisor) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferAdvisor) // absorbs the empty advisor input_json_delta
				state.AdvisorToolID = chunk.ContentBlock.ID
				state.AdvisorOutputIndex = schemas.Ptr(outputIndex)
				state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID

				item := &schemas.ResponsesMessage{
					ID:     chunk.ContentBlock.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeAdvisorCall),
					Status: schemas.Ptr("in_progress"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: chunk.ContentBlock.ID,
						Name:   schemas.Ptr(string(AnthropicToolNameAdvisor)),
					},
				}

				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			}

			// Handle advisor_tool_result block (arrives complete in one event).
			// Store it; the output_item.done is emitted on its content_block_stop.
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeAdvisorToolResult &&
				chunk.ContentBlock.ToolUseID != nil {

				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeAdvisorToolResult
				}
				if state.AdvisorToolID != nil && *state.AdvisorToolID == *chunk.ContentBlock.ToolUseID {
					state.AdvisorResult = chunk.ContentBlock
				}
				return nil, nil, false
			}

			// Handle code-execution server_tool_use (bash / text_editor / python).
			// The input JSON is accumulated; the decoded code is emitted on
			// content_block_stop (Anthropic streams JSON, OpenAI streams raw code).
			if chunk.ContentBlock.Type == AnthropicContentBlockTypeServerToolUse &&
				chunk.ContentBlock.Name != nil &&
				isAnthropicCodeExecutionToolName(*chunk.ContentBlock.Name) &&
				chunk.ContentBlock.ID != nil {

				state.SeenRealToolCall = true
				state.beginInputJSONBuffer(chunk.Index, anthropicInputJSONBufferCodeExec)
				state.codeExecCalls = append(state.codeExecCalls, anthropicCodeExecCall{
					ToolID:      chunk.ContentBlock.ID,
					ToolName:    chunk.ContentBlock.Name,
					OutputIndex: schemas.Ptr(outputIndex),
				})
				state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID

				item := &schemas.ResponsesMessage{
					ID:     chunk.ContentBlock.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
					Status: schemas.Ptr("in_progress"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:                           chunk.ContentBlock.ID,
						ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{},
						// Carry the sub-tool name so the reverse converter can
						// reconstruct the correct server_tool_use name at this start.
						ResponsesCodeExecutionCall: &schemas.ResponsesCodeExecutionCall{ToolName: *chunk.ContentBlock.Name},
					},
				}

				return []*schemas.BifrostResponsesStreamResponse{
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Item:           item,
					},
					{
						Type:           schemas.ResponsesStreamResponseTypeCodeInterpreterCallInProgress,
						SequenceNumber: sequenceNumber + 1,
						OutputIndex:    schemas.Ptr(outputIndex),
						ItemID:         chunk.ContentBlock.ID,
					},
				}, nil, false
			}

			// Handle code-execution result block (arrives complete in one event).
			// Store it; the output_item.done is emitted on its content_block_stop.
			if (chunk.ContentBlock.Type == AnthropicContentBlockTypeCodeExecutionToolResult ||
				chunk.ContentBlock.Type == AnthropicContentBlockTypeBashCodeExecutionToolResult ||
				chunk.ContentBlock.Type == AnthropicContentBlockTypeTextEditorCodeExecutionToolResult) &&
				chunk.ContentBlock.ToolUseID != nil {

				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = chunk.ContentBlock.Type
				}
				if state.codeExecCallIndex(*chunk.ContentBlock.ToolUseID) < 0 {
					// The result of a call Anthropic deferred in the previous message.
					return state.startLateCodeExecResult(chunk, outputIndex, sequenceNumber), nil, false
				}
				state.CodeExecResult = chunk.ContentBlock
				return nil, nil, false
			}

			switch chunk.ContentBlock.Type {
			case AnthropicContentBlockTypeCompaction:
				// Compaction block - track it but don't emit yet (summary arrives in delta)
				itemID := fmt.Sprintf("cmp_%d", outputIndex)
				state.ItemIDs[outputIndex] = itemID

				// Store cache control and tool_changes for later use when delta arrives
				state.CompactionContentIndices[outputIndex] = chunk.ContentBlock.CacheControl
				if changes := convertAnthropicToolChangesToBifrost(chunk.ContentBlock.ToolChanges); len(changes) > 0 {
					if state.CompactionToolChanges == nil {
						state.CompactionToolChanges = make(map[int][]schemas.ResponsesMessageContentBlock)
					}
					state.CompactionToolChanges[outputIndex] = changes
				}

				// Track in ContentIndexToBlockType so content_block_stop skips generic done
				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeCompaction
				}

				// Don't emit output_item.added yet - wait for the delta with actual summary
				return nil, nil, false
			case AnthropicContentBlockTypeFallback:
				// Fallback boundary marker - no deltas follow, so emit the complete
				// item (added + done) here from the start event's from/to models.
				itemID := fmt.Sprintf("fb_%d", outputIndex)
				state.ItemIDs[outputIndex] = itemID
				if chunk.Index != nil {
					state.ContentIndexToBlockType[*chunk.Index] = AnthropicContentBlockTypeFallback
				}
				messageType := schemas.ResponsesMessageTypeMessage
				fbRole := schemas.ResponsesInputMessageRoleAssistant
				fallback := &schemas.ResponsesOutputMessageContentFallback{}
				if chunk.ContentBlock.From != nil {
					fallback.FromModel = chunk.ContentBlock.From.Model
				}
				if chunk.ContentBlock.To != nil {
					fallback.ToModel = chunk.ContentBlock.To.Model
				}
				if chunk.ContentBlock.Trigger != nil {
					fallback.TriggerType = chunk.ContentBlock.Trigger.Type
					fallback.TriggerCategory = chunk.ContentBlock.Trigger.Category
				}
				item := &schemas.ResponsesMessage{
					ID:     schemas.Ptr(itemID),
					Status: schemas.Ptr("completed"),
					Type:   &messageType,
					Role:   &fbRole,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{{
							Type:                                  schemas.ResponsesOutputMessageContentTypeFallback,
							ResponsesOutputMessageContentFallback: fallback,
						}},
					},
				}
				return []*schemas.BifrostResponsesStreamResponse{
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Item:           item,
					},
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber: sequenceNumber + 1,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Item:           item,
					},
				}, nil, false
			case AnthropicContentBlockTypeText:
				// Text block - emit output_item.added with type "message"
				messageType := schemas.ResponsesMessageTypeMessage
				role := schemas.ResponsesInputMessageRoleAssistant

				// Generate stable ID for text item
				itemID := anthropicResponsesItemID(state.MessageID, "item", outputIndex)
				state.ItemIDs[outputIndex] = itemID

				item := &schemas.ResponsesMessage{
					ID:     schemas.Ptr(itemID),
					Status: schemas.Ptr("in_progress"),
					Type:   &messageType,
					Role:   &role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{}, // Empty blocks slice for mutation support
					},
				}

				// Track that this content index is a text block
				if chunk.Index != nil {
					state.TextContentIndices[*chunk.Index] = true
				}

				var responses []*schemas.BifrostResponsesStreamResponse

				// Emit output_item.added
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Emit content_part.added with empty output_text part
				emptyText := ""
				part := &schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &emptyText,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
					},
				}
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					Part:           part,
				})

				return responses, nil, false
			case AnthropicContentBlockTypeToolUse:
				// Check if this is the structured output tool - if so, skip emitting tool call
				if state.StructuredOutputToolName != "" && chunk.ContentBlock.Name != nil && *chunk.ContentBlock.Name == state.StructuredOutputToolName {
					// Mark this output index for structured output handling
					state.StructuredOutputIndex = &outputIndex

					// Initialize argument buffer for accumulating the JSON
					state.ToolArgumentBuffers[outputIndex] = ""

					// Mark tool use blocks to prevent synthetic content_part.added events
					if chunk.Index != nil {
						state.TextContentIndices[*chunk.Index] = false
					}

					// Store item ID for this structured output
					if chunk.ContentBlock.ID != nil {
						state.ItemIDs[outputIndex] = *chunk.ContentBlock.ID
					}

					return nil, nil, false
				}

				state.SeenRealToolCall = true
				// Function call starting - emit output_item.added with type "function_call" and status "in_progress"
				statusInProgress := "in_progress"
				itemID := ""
				if chunk.ContentBlock.ID != nil {
					itemID = *chunk.ContentBlock.ID
					state.ItemIDs[outputIndex] = itemID
				}
				item := &schemas.ResponsesMessage{
					ID:     chunk.ContentBlock.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
					Status: &statusInProgress,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:      chunk.ContentBlock.ID,
						Name:        chunk.ContentBlock.Name,
						ToolsetName: chunk.ContentBlock.ToolsetName,
						Arguments:   schemas.Ptr(""), // Arguments will be filled by deltas
					},
				}

				// Claude calling a client-run tool_search goes back as the caller's
				// tool_search_call; its arguments arrive whole on output_item.done.
				if restoreClientToolSearchCall(item, clientToolSearchFrom(ctx)) {
					item.Status = &statusInProgress
					item.Arguments = nil
				}

				// Initialize argument buffer for this tool call
				state.ToolArgumentBuffers[outputIndex] = ""

				// Store a cloned copy so later mutations (e.g. setting Arguments/Status
				// to "completed") don't affect the already-emitted output_item.added event.
				clonedItem := *item
				clonedToolMsg := *item.ResponsesToolMessage
				clonedItem.ResponsesToolMessage = &clonedToolMsg
				state.OutputItems[outputIndex] = &clonedItem

				// Mark tool use blocks to prevent synthetic content_part.added events
				// This prevents extra content_block_stop events for tools like web_search
				if chunk.Index != nil {
					state.TextContentIndices[*chunk.Index] = false
				}

				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			case AnthropicContentBlockTypeMCPToolUse:
				state.SeenRealToolCall = true
				// MCP tool call starting - emit output_item.added
				itemID := ""
				if chunk.ContentBlock.ID != nil {
					itemID = *chunk.ContentBlock.ID
					state.ItemIDs[outputIndex] = itemID
				}
				item := &schemas.ResponsesMessage{
					ID:   chunk.ContentBlock.ID,
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMCPCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Name:      chunk.ContentBlock.Name,
						Arguments: schemas.Ptr(""), // Arguments will be filled by deltas
					},
				}

				// Set server name if present
				if chunk.ContentBlock.ServerName != nil {
					item.ResponsesToolMessage.ServerLabel = schemas.Ptr(*chunk.ContentBlock.ServerName)
				}

				// Initialize argument buffer for this MCP call and mark as MCP
				state.ToolArgumentBuffers[outputIndex] = ""
				state.MCPCallOutputIndices[outputIndex] = true

				// Mark MCP tool use blocks to prevent synthetic content_part.added events
				if chunk.Index != nil {
					state.TextContentIndices[*chunk.Index] = false
				}

				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			case AnthropicContentBlockTypeThinking:
				// Thinking/reasoning block - emit output_item.added with type "reasoning"
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant

				// Generate stable ID for reasoning item
				itemID := anthropicResponsesItemID(state.MessageID, "reasoning", outputIndex)
				state.ItemIDs[outputIndex] = itemID

				// Initialize reasoning structure
				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary: []schemas.ResponsesReasoningSummary{},
					},
				}

				// Track that this content index is a reasoning block
				if chunk.Index != nil {
					state.ReasoningContentIndices[*chunk.Index] = true
				}

				// Persist into OutputItems so content_block_stop can fold the
				// accumulated text and signature into the matching output_item.done
				// and response.completed carries the completed reasoning item.
				itemCopy := *item
				state.OutputItems[outputIndex] = &itemCopy

				var responses []*schemas.BifrostResponsesStreamResponse

				// Emit output_item.added
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Open the summary part the thinking deltas stream into, as OpenAI does: the
				// OpenAI SDKs' stream accumulators reject a summary delta whose part was never
				// added. The text lands in summary and content alike at content_block_stop.
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         &itemID,
					SummaryIndex:   schemas.Ptr(anthropicReasoningSummaryIndex),
					Part:           &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeSummaryText, Text: schemas.Ptr("")},
				})

				return responses, nil, false
			case AnthropicContentBlockTypeRedactedThinking:
				// Redacted thinking blocks arrive complete in content_block_start (no
				// deltas follow; data-less blocks were already skipped above, before
				// an output index was reserved). Surface the encrypted payload as a
				// reasoning item with encrypted_content, mirroring the non-streaming
				// converter, so streaming clients can replay it on the next turn;
				// Anthropic rejects tool-use follow-ups whose latest assistant
				// message dropped it.
				messageType := schemas.ResponsesMessageTypeReasoning
				role := schemas.ResponsesInputMessageRoleAssistant

				// Generate stable ID for the reasoning item
				itemID := anthropicResponsesItemID(state.MessageID, "reasoning", outputIndex)
				state.ItemIDs[outputIndex] = itemID

				item := &schemas.ResponsesMessage{
					ID:   &itemID,
					Type: &messageType,
					Role: &role,
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          []schemas.ResponsesReasoningSummary{},
						EncryptedContent: new(providerUtils.LabelClaudeRedactedData(*chunk.ContentBlock.Data)),
					},
				}

				// Persist into OutputItems so the block's content_block_stop emits the
				// matching output_item.done and response.completed carries the item.
				itemCopy := *item
				state.OutputItems[outputIndex] = &itemCopy

				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber,
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			default:
				// Send down an empty response only when integration type is anthropic
				if ctx.Value(schemas.BifrostContextKeyIntegrationType) == "anthropic" {
					return []*schemas.BifrostResponsesStreamResponse{{
						Type:           "",
						SequenceNumber: sequenceNumber,
					}}, nil, false
				}
				return nil, nil, false
			}
		}

	case AnthropicStreamEventTypeContentBlockDelta:
		if chunk.Index != nil && chunk.Delta != nil {
			outputIndex := state.getOrCreateOutputIndex(chunk.Index)

			// Handle different delta types
			switch chunk.Delta.Type {
			case AnthropicStreamDeltaTypeCompaction:
				if chunk.Delta.Content != nil {
					// Compaction summary arrives - emit both output_item.added and output_item.done
					itemID := state.ItemIDs[outputIndex]
					messageType := schemas.ResponsesMessageTypeMessage
					role := schemas.ResponsesInputMessageRoleAssistant

					// Retrieve cache control stored from content_block_start
					cacheControl := state.CompactionContentIndices[outputIndex]

					item := &schemas.ResponsesMessage{
						ID:     &itemID,
						Status: schemas.Ptr("completed"),
						Type:   &messageType,
						Role:   &role,
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type: schemas.ResponsesOutputMessageContentTypeCompaction,
									ResponsesOutputMessageContentCompaction: &schemas.ResponsesOutputMessageContentCompaction{
										Summary:     *chunk.Delta.Content,
										ToolChanges: state.CompactionToolChanges[outputIndex],
									},
									CacheControl: cacheControl,
								},
							},
						},
					}

					// Emit both output_item.added (with summary) and output_item.done
					return []*schemas.BifrostResponsesStreamResponse{
						{
							Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
							SequenceNumber: sequenceNumber,
							OutputIndex:    schemas.Ptr(outputIndex),
							ContentIndex:   chunk.Index,
							Item:           item,
						},
						{
							Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
							SequenceNumber: sequenceNumber + 1,
							OutputIndex:    schemas.Ptr(outputIndex),
							ItemID:         schemas.Ptr(itemID),
							Item:           item,
						},
					}, nil, false
				}
			case AnthropicStreamDeltaTypeText:
				if chunk.Delta.Text != nil && *chunk.Delta.Text != "" {
					// Accumulate text for done events
					if state.TextBuffers[outputIndex] == nil {
						state.TextBuffers[outputIndex] = &strings.Builder{}
					}
					state.TextBuffers[outputIndex].WriteString(*chunk.Delta.Text)

					// Text content delta - emit output_text.delta with item ID
					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeOutputTextDelta,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Delta:          chunk.Delta.Text,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}

			case AnthropicStreamDeltaTypeInputJSON:
				// Function call arguments delta
				if chunk.Delta.PartialJSON != nil {
					if state.appendInputJSON(chunk.Index, *chunk.Delta.PartialJSON) {
						return nil, nil, false
					}

					// Accumulate tool arguments in buffer
					if _, exists := state.ToolArgumentBuffers[outputIndex]; !exists {
						state.ToolArgumentBuffers[outputIndex] = ""
					}
					state.ToolArgumentBuffers[outputIndex] += *chunk.Delta.PartialJSON

					// Check if this is the structured output tool - if so, just accumulate without emitting
					if state.StructuredOutputIndex != nil && *state.StructuredOutputIndex == outputIndex {
						// This is the structured output tool - accumulate without emitting delta events
						return nil, nil, false
					}
					// A client tool_search_call has no argument events; done carries them.
					if isStreamedClientToolSearchCall(state, outputIndex) {
						return nil, nil, false
					}

					// Emit appropriate delta type based on whether this is an MCP call
					var deltaType schemas.ResponsesStreamResponseType
					if state.MCPCallOutputIndices[outputIndex] {
						deltaType = schemas.ResponsesStreamResponseTypeMCPCallArgumentsDelta
					} else {
						deltaType = schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta
					}

					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           deltaType,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Delta:          chunk.Delta.PartialJSON,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}

			case AnthropicStreamDeltaTypeThinking:
				// Reasoning/thinking content delta
				if chunk.Delta.Thinking != nil && *chunk.Delta.Thinking != "" {
					// Accumulate the text so content_block_stop can emit it on
					// reasoning_summary_text.done and the completed reasoning item
					if state.ReasoningTextBuffers == nil {
						state.ReasoningTextBuffers = make(map[int]*strings.Builder)
					}
					if state.ReasoningTextBuffers[outputIndex] == nil {
						state.ReasoningTextBuffers[outputIndex] = &strings.Builder{}
					}
					state.ReasoningTextBuffers[outputIndex].WriteString(*chunk.Delta.Thinking)

					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						SummaryIndex:   schemas.Ptr(anthropicReasoningSummaryIndex),
						Delta:          chunk.Delta.Thinking,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}

			case AnthropicStreamDeltaTypeSignature:
				// Handle signature verification for thinking content
				// Store the signature in state for the reasoning item
				if chunk.Delta.Signature != nil && *chunk.Delta.Signature != "" {
					state.ReasoningSignatures[outputIndex] = *chunk.Delta.Signature
					// Emit signature_delta event using the signature field
					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						SummaryIndex:   schemas.Ptr(anthropicReasoningSummaryIndex),
						Signature:      chunk.Delta.Signature, // Use signature field instead of delta
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}
				return nil, nil, false

			case AnthropicStreamDeltaTypeCitations:
				// Handle citations delta - convert Anthropic citation to OpenAI annotation
				if chunk.Delta.Citation != nil {
					// For streaming, we don't compute indices yet (pass empty string)
					annotation := convertAnthropicCitationToAnnotation(*chunk.Delta.Citation, "")

					// Emit output_text.annotation.added event
					itemID := state.ItemIDs[outputIndex]
					response := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded,
						SequenceNumber: sequenceNumber,
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Annotation:     &annotation,
					}
					if itemID != "" {
						response.ItemID = &itemID
					}
					return []*schemas.BifrostResponsesStreamResponse{response}, nil, false
				}
				return nil, nil, false
			}
		}

	case AnthropicStreamEventTypeContentBlockStop:
		// Content block is complete - emit output_item.done (OpenAI-style)
		if chunk.Index != nil {
			// Data-less redacted_thinking: its start reserved no output index, so
			// its stop must not reserve one (or synthesize a done) either.
			if blockType, exists := state.ContentIndexToBlockType[*chunk.Index]; exists &&
				blockType == AnthropicContentBlockTypeRedactedThinking {
				delete(state.ContentIndexToBlockType, *chunk.Index)
				return nil, nil, false
			}

			outputIndex := state.getOrCreateOutputIndex(chunk.Index)

			if inputJSON, inputKind, hasInputBuffer := state.finishInputJSONBuffer(chunk.Index); hasInputBuffer {
				switch inputKind {
				case anthropicInputJSONBufferComputer:
					if state.ComputerToolID == nil {
						return nil, nil, false
					}
					// Parse accumulated JSON and convert to OpenAI format
					var inputMap map[string]interface{}
					var action *schemas.ResponsesComputerToolCallAction

					if inputJSON != "" {
						if err := sonic.Unmarshal([]byte(inputJSON), &inputMap); err == nil {
							action = convertAnthropicToResponsesComputerAction(inputMap)
						}
					}

					// Create computer_call item with action
					statusCompleted := "completed"
					item := &schemas.ResponsesMessage{
						ID:     state.ComputerToolID,
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeComputerCall),
						Status: &statusCompleted,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: state.ComputerToolID,
							ResponsesComputerToolCall: &schemas.ResponsesComputerToolCall{
								PendingSafetyChecks: []schemas.ResponsesComputerToolCallPendingSafetyCheck{},
							},
						},
					}

					// Add action if we successfully parsed it
					if action != nil {
						setResponsesComputerCallAction(item.ResponsesToolMessage, action)
					}

					state.ComputerToolID = nil

					// Return output_item.done
					return []*schemas.BifrostResponsesStreamResponse{
						{
							Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
							SequenceNumber: sequenceNumber,
							OutputIndex:    schemas.Ptr(outputIndex),
							ContentIndex:   chunk.Index,
							Item:           item,
						},
					}, nil, false

				case anthropicInputJSONBufferWebSearch:
					if state.WebSearchToolID == nil {
						return nil, nil, false
					}
					if state.WebSearchQuery == nil && inputJSON != "" {
						if q := providerUtils.GetJSONField([]byte(inputJSON), "query"); q.Exists() && q.Type == gjson.String {
							state.WebSearchQuery = schemas.Ptr(q.Str)
						}
					}
					return nil, nil, false

				case anthropicInputJSONBufferWebFetch:
					// Fallback: recover the URL if Anthropic streamed it via
					// input_json_delta instead of inlining it in content_block_start
					// (mirrors the web_search query fallback above).
					if state.WebFetchURL == nil && inputJSON != "" {
						if u := providerUtils.GetJSONField([]byte(inputJSON), "url"); u.Exists() && u.Type == gjson.String {
							state.WebFetchURL = schemas.Ptr(u.Str)
						}
					}
					return nil, nil, false

				case anthropicInputJSONBufferAdvisor:
					return nil, nil, false

				case anthropicInputJSONBufferCodeExec:
					i := slices.IndexFunc(state.codeExecCalls, func(call anthropicCodeExecCall) bool { return *call.OutputIndex == outputIndex })
					if i < 0 {
						return nil, nil, false
					}
					call := &state.codeExecCalls[i]
					// Code-execution server_tool_use block ended — decode the code from
					// the accumulated input JSON and emit code.delta + code.done +
					// interpreting; the result block is folded in later.
					call.Input = inputJSON
					code := ""
					if inputJSON != "" {
						key := "code"
						if call.ToolName != nil &&
							AnthropicToolName(*call.ToolName) == AnthropicToolNameBashCodeExecution {
							key = "command"
						}
						if c := providerUtils.GetJSONField([]byte(inputJSON), key); c.Exists() && c.Type == gjson.String {
							code = c.Str
						}
					}
					outIdx := call.OutputIndex
					itemID := call.ToolID

					var responses []*schemas.BifrostResponsesStreamResponse
					if code != "" {
						responses = append(responses, &schemas.BifrostResponsesStreamResponse{
							Type:           schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDelta,
							SequenceNumber: sequenceNumber + len(responses),
							OutputIndex:    outIdx,
							ItemID:         itemID,
							Delta:          schemas.Ptr(code),
						})
					}
					// Capture the offset once: both struct literals are evaluated before
					// the variadic append reassigns responses, so reading len(responses)
					// in each would yield the same (duplicate) sequence number.
					codeDoneIdx := sequenceNumber + len(responses)
					responses = append(responses,
						&schemas.BifrostResponsesStreamResponse{
							Type:           schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDone,
							SequenceNumber: codeDoneIdx,
							OutputIndex:    outIdx,
							ItemID:         itemID,
							Code:           schemas.Ptr(code),
						},
						&schemas.BifrostResponsesStreamResponse{
							Type:           schemas.ResponsesStreamResponseTypeCodeInterpreterCallInterpreting,
							SequenceNumber: codeDoneIdx + 1,
							OutputIndex:    outIdx,
							ItemID:         itemID,
						},
					)
					return responses, nil, false

				case anthropicInputJSONBufferToolSearch:
					// tool_search server_tool_use query block ended — the search runs
					// server-side, so just wait for the tool_search_tool_result block.
					//
					// Keep the accumulated query, though: Anthropic requires the client to
					// echo this server_tool_use back unchanged on the next turn, and a
					// block whose input has become {} is not unchanged. Mirrors
					// state.WebSearchQuery, captured here and consumed at result time.
					if inputJSON != "" {
						state.ToolSearchInput = schemas.Ptr(inputJSON)
					}
					return nil, nil, false
				}
			}

			// Check if this is the end of a web_search_tool_result block
			if state.WebSearchResult != nil && state.WebSearchToolID != nil {

				// Use the query captured from the server_tool_use input at block start
				var query string
				var queries []string
				if state.WebSearchQuery != nil {
					query = *state.WebSearchQuery
					queries = []string{query}
				}

				// Extract sources from the result block
				var sources []schemas.ResponsesWebSearchToolCallActionSearchSource
				if state.WebSearchResult.Content != nil && len(state.WebSearchResult.Content.ContentBlocks) > 0 {
					for _, resultBlock := range state.WebSearchResult.Content.ContentBlocks {
						if resultBlock.Type == AnthropicContentBlockTypeWebSearchResult && resultBlock.URL != nil {
							sources = append(sources, schemas.ResponsesWebSearchToolCallActionSearchSource{
								Type:             "url",
								URL:              *resultBlock.URL,
								Title:            resultBlock.Title,
								EncryptedContent: resultBlock.EncryptedContent,
								PageAge:          resultBlock.PageAge,
							})
						}
					}
				}

				// Create complete web_search_call item with action including query and sources
				statusCompleted := "completed"
				action := &schemas.ResponsesWebSearchToolCallAction{
					Type:    "search",
					Sources: sources,
				}
				// Only set query fields if query is not empty
				if query != "" {
					action.Query = &query
					action.Queries = queries
				}

				toolMsg := &schemas.ResponsesToolMessage{
					CallID: state.WebSearchToolID,
					Action: &schemas.ResponsesToolMessageActionStruct{ResponsesWebSearchToolCallAction: action},
				}
				if state.WebSearchCaller != nil {
					toolMsg.Caller = &schemas.ResponsesToolCaller{
						Type:   string(state.WebSearchCaller.Type),
						ToolID: state.WebSearchCaller.ToolID,
					}
				}
				item := &schemas.ResponsesMessage{
					ID:                   state.WebSearchToolID,
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status:               &statusCompleted,
					ResponsesToolMessage: toolMsg,
				}

				outputIdx := state.WebSearchOutputIndex
				state.storeWebSearchOutputItem(outputIdx, item)

				// Clear all web search state
				state.WebSearchToolID = nil
				state.WebSearchOutputIndex = nil
				state.WebSearchResult = nil
				state.WebSearchQuery = nil
				state.WebSearchCaller = nil

				if chunk.Index != nil {
					delete(state.ContentIndexToBlockType, *chunk.Index)
				}

				// Return output_item.done for the web_search_call (not the result block)
				return []*schemas.BifrostResponsesStreamResponse{
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber: sequenceNumber,
						OutputIndex:    outputIdx,
						ContentIndex:   chunk.Index,
						Item:           item,
					},
				}, nil, false
			}

			// End of a web_fetch_tool_result block — emit the web_fetch_call done with
			// the typed result payload so Anthropic-compatible reverse conversion can
			// faithfully rebuild the server_tool_use + web_fetch_tool_result pair.
			if state.WebFetchResult != nil && state.WebFetchToolID != nil {
				toolMsg := &schemas.ResponsesToolMessage{CallID: state.WebFetchToolID}
				if state.WebFetchURL != nil {
					toolMsg.Action = &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebFetchToolCallAction: &schemas.ResponsesWebFetchToolCallAction{
							Type: "fetch",
							URL:  *state.WebFetchURL,
						},
					}
				}
				toolMsg.ResponsesWebFetchCall = convertAnthropicWebFetchResultToBifrost(state.WebFetchResult)
				item := &schemas.ResponsesMessage{
					ID:                   state.WebFetchToolID,
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebFetchCall),
					Status:               schemas.Ptr("completed"),
					ResponsesToolMessage: toolMsg,
				}
				outputIdx := state.WebFetchOutputIndex

				state.WebFetchToolID = nil
				state.WebFetchOutputIndex = nil
				state.WebFetchURL = nil
				state.WebFetchResult = nil

				if chunk.Index != nil {
					delete(state.ContentIndexToBlockType, *chunk.Index)
				}

				return []*schemas.BifrostResponsesStreamResponse{
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber: sequenceNumber,
						OutputIndex:    outputIdx,
						ContentIndex:   chunk.Index,
						Item:           item,
					},
				}, nil, false
			}

			// End of an advisor_tool_result block — emit the advisor_call done.
			if state.AdvisorResult != nil && state.AdvisorToolID != nil {
				advisor := &schemas.ResponsesAdvisorCall{}
				// content is a single object on the wire (ContentObj); UnmarshalJSON
				// wraps incoming objects into ContentBlocks, so accept either.
				if c := state.AdvisorResult.Content; c != nil {
					inner := c.ContentObj
					if inner == nil && len(c.ContentBlocks) > 0 {
						inner = &c.ContentBlocks[0]
					}
					if inner != nil {
						advisor.ResultType = string(inner.Type)
						advisor.Text = inner.Text
						advisor.EncryptedContent = inner.EncryptedContent
						advisor.ErrorCode = inner.ErrorCode
						advisor.StopReason = inner.StopReason
					}
				}
				item := &schemas.ResponsesMessage{
					ID:     state.AdvisorToolID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeAdvisorCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:               state.AdvisorToolID,
						Name:                 schemas.Ptr(string(AnthropicToolNameAdvisor)),
						ResponsesAdvisorCall: advisor,
					},
				}
				outputIdx := state.AdvisorOutputIndex
				// Persist into OutputItems so message_stop includes the advisor_call
				// in response.completed (mirrors the web_search_call handling).
				if outputIdx != nil {
					cloned := *item
					clonedToolMsg := *item.ResponsesToolMessage
					cloned.ResponsesToolMessage = &clonedToolMsg
					state.OutputItems[*outputIdx] = &cloned
				}
				state.AdvisorToolID = nil
				state.AdvisorOutputIndex = nil
				state.AdvisorResult = nil
				if chunk.Index != nil {
					delete(state.ContentIndexToBlockType, *chunk.Index)
				}
				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber: sequenceNumber,
					OutputIndex:    outputIdx,
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			}

			// End of a tool_search_tool_result block — emit the tool_search_call done
			// carrying the discovered tool references (the deferred tools the search found).
			// Mirrors the web_search_call done; the model's subsequent tool_use (calling one
			// of those tools) is forwarded by the generic tool_use path.
			if state.ToolSearchResult != nil && state.ToolSearchToolID != nil {
				var toolRefs []string
				for _, ref := range state.ToolSearchResult.DiscoveredToolReferences() {
					if ref.ToolName != nil {
						toolRefs = append(toolRefs, *ref.ToolName)
					} else if ref.Name != nil {
						toolRefs = append(toolRefs, *ref.Name)
					}
				}
				item := &schemas.ResponsesMessage{
					ID:     state.ToolSearchToolID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:                  state.ToolSearchToolID,
						Name:                    state.ToolSearchToolName,
						Arguments:               state.ToolSearchInput,
						ResponsesToolSearchCall: &schemas.ResponsesToolSearchCall{ToolReferences: toolRefs},
					},
				}
				outputIdx := state.ToolSearchOutputIndex
				// Persist into OutputItems so message_stop includes the tool_search_call
				// in response.completed (mirrors web_search_call / advisor_call handling).
				if outputIdx != nil {
					cloned := *item
					clonedToolMsg := *item.ResponsesToolMessage
					cloned.ResponsesToolMessage = &clonedToolMsg
					state.OutputItems[*outputIdx] = &cloned
				}
				state.ToolSearchToolID = nil
				state.ToolSearchToolName = nil
				state.ToolSearchOutputIndex = nil
				state.ToolSearchResult = nil
				state.ToolSearchInput = nil
				if chunk.Index != nil {
					delete(state.ContentIndexToBlockType, *chunk.Index)
				}
				return []*schemas.BifrostResponsesStreamResponse{{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber: sequenceNumber,
					OutputIndex:    outputIdx,
					ContentIndex:   chunk.Index,
					Item:           item,
				}}, nil, false
			}

			// End of a code-execution result block — emit the code_interpreter_call done.
			if state.CodeExecResult != nil {
				// CodeExecResult is only set for a call that is in the list.
				i := state.codeExecCallIndex(*state.CodeExecResult.ToolUseID)
				call := state.codeExecCalls[i]
				// Rebuild the server_tool_use block from accumulated state so the
				// streamed item is identical to the non-streaming converter output.
				serverBlock := AnthropicContentBlock{
					Type: AnthropicContentBlockTypeServerToolUse,
					ID:   call.ToolID,
					Name: call.ToolName,
				}
				// Use the input captured when the server_tool_use block closed.
				if call.Input != "" {
					serverBlock.Input = json.RawMessage(call.Input)
				}
				var msgs []schemas.ResponsesMessage
				if call.ToolName == nil {
					// A late result (startLateCodeExecResult): no call in this message.
					msgs = []schemas.ResponsesMessage{newCodeExecResultOnlyCall(*call.ToolID, *state.CodeExecResult)}
				} else {
					msgs = []schemas.ResponsesMessage{buildBifrostCodeExecutionCall(serverBlock)}
					attachAnthropicCodeExecutionResult(msgs, *call.ToolID, *state.CodeExecResult)
				}
				item := &msgs[0]

				outputIdx := call.OutputIndex
				itemID := call.ToolID
				// Persist into OutputItems so response.completed includes the call;
				// the sandbox container is folded in at message_stop.
				state.storeCodeExecOutputItem(outputIdx, item)

				state.codeExecCalls = slices.Delete(state.codeExecCalls, i, i+1)
				state.CodeExecResult = nil
				if chunk.Index != nil {
					delete(state.ContentIndexToBlockType, *chunk.Index)
				}

				return []*schemas.BifrostResponsesStreamResponse{
					{
						Type:           schemas.ResponsesStreamResponseTypeCodeInterpreterCallCompleted,
						SequenceNumber: sequenceNumber,
						OutputIndex:    outputIdx,
						ItemID:         itemID,
					},
					{
						Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
						SequenceNumber: sequenceNumber + 1,
						OutputIndex:    outputIdx,
						ContentIndex:   chunk.Index,
						Item:           item,
					},
				}, nil, false
			}

			// Skip generic output_item.done if this is a web_search_tool_result or compaction block
			// (their handlers already emitted the proper done event)
			if chunk.Index != nil {
				if blockType, exists := state.ContentIndexToBlockType[*chunk.Index]; exists {
					if blockType == AnthropicContentBlockTypeWebSearchToolResult ||
						blockType == AnthropicContentBlockTypeWebFetchToolResult ||
						blockType == AnthropicContentBlockTypeAdvisorToolResult ||
						blockType == AnthropicContentBlockTypeToolSearchToolResult ||
						blockType == AnthropicContentBlockTypeServerToolUse ||
						blockType == AnthropicContentBlockTypeCodeExecutionToolResult ||
						blockType == AnthropicContentBlockTypeBashCodeExecutionToolResult ||
						blockType == AnthropicContentBlockTypeTextEditorCodeExecutionToolResult {
						delete(state.ContentIndexToBlockType, *chunk.Index)
						return nil, nil, false
					}
					if blockType == AnthropicContentBlockTypeCompaction {
						// Clean up the tracking
						delete(state.ContentIndexToBlockType, *chunk.Index)
						return nil, nil, false
					}
					if blockType == AnthropicContentBlockTypeFallback {
						// output_item.added + done were already emitted at content_block_start.
						delete(state.ContentIndexToBlockType, *chunk.Index)
						return nil, nil, false
					}
				}
			}

			// Check if this is a text block - emit output_text.done and content_part.done
			var responses []*schemas.BifrostResponsesStreamResponse
			itemID := state.ItemIDs[outputIndex]

			// Capture accumulated text once — shared by output_text.done and output_item.done
			accText := ""
			if buf := state.TextBuffers[outputIndex]; buf != nil {
				accText = buf.String()
			}

			// Check if this content index is a text block
			if chunk.Index != nil {
				if state.TextContentIndices[*chunk.Index] {
					// Emit output_text.done with full accumulated text
					textDoneResponse := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeOutputTextDone,
						SequenceNumber: sequenceNumber + len(responses),
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Text:           &accText,
					}
					if itemID != "" {
						textDoneResponse.ItemID = &itemID
					}
					responses = append(responses, textDoneResponse)

					// Emit content_part.done with full accumulated text in Part
					partText := accText
					part := &schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeText,
						Text: &partText,
						ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						},
					}
					partDoneResponse := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeContentPartDone,
						SequenceNumber: sequenceNumber + len(responses),
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						Part:           part,
					}
					if itemID != "" {
						partDoneResponse.ItemID = &itemID
					}
					responses = append(responses, partDoneResponse)

					// Clear the text content index tracking
					delete(state.TextContentIndices, *chunk.Index)
				}

				// Check if this content index is a reasoning block
				if state.ReasoningContentIndices[*chunk.Index] {
					// Capture the accumulated reasoning text and signature
					accReasoning := ""
					if buf := state.ReasoningTextBuffers[outputIndex]; buf != nil {
						accReasoning = buf.String()
						delete(state.ReasoningTextBuffers, outputIndex)
					}
					var signature *string
					if sig, ok := state.ReasoningSignatures[outputIndex]; ok && sig != "" {
						sigCopy := sig
						signature = &sigCopy
						delete(state.ReasoningSignatures, outputIndex)
					}

					// Fold them into the stored item with the shape the non-streaming
					// converter produces (providerUtils.ClaudeThinkingItem), so
					// output_item.done and response.completed carry a reasoning item
					// every client can replay.
					if storedItem, exists := state.OutputItems[outputIndex]; exists {
						signed := ""
						if signature != nil {
							signed = *signature
						}
						providerUtils.ClaudeThinkingItem(storedItem, accReasoning, signed)
					}

					// Emit reasoning_summary_text.done (reasoning equivalent of
					// output_text.done) with the full accumulated text
					doneText := accReasoning
					reasoningDoneResponse := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryTextDone,
						SequenceNumber: sequenceNumber + len(responses),
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						SummaryIndex:   schemas.Ptr(anthropicReasoningSummaryIndex),
						Text:           &doneText,
					}
					if itemID != "" {
						reasoningDoneResponse.ItemID = &itemID
					}
					responses = append(responses, reasoningDoneResponse)

					// Close the summary part opened at content_block_start
					partText := accReasoning
					partDoneResponse := &schemas.BifrostResponsesStreamResponse{
						Type:           schemas.ResponsesStreamResponseTypeReasoningSummaryPartDone,
						SequenceNumber: sequenceNumber + len(responses),
						OutputIndex:    schemas.Ptr(outputIndex),
						ContentIndex:   chunk.Index,
						SummaryIndex:   schemas.Ptr(anthropicReasoningSummaryIndex),
						Part:           &schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeSummaryText, Text: &partText},
					}
					if itemID != "" {
						partDoneResponse.ItemID = &itemID
					}
					responses = append(responses, partDoneResponse)

					// Clear the reasoning content index tracking
					delete(state.ReasoningContentIndices, *chunk.Index)
				}
			}

			// Check if this is a structured output tool call
			if accumulatedArgs, hasArgs := state.ToolArgumentBuffers[outputIndex]; hasArgs && state.StructuredOutputIndex != nil && *state.StructuredOutputIndex == outputIndex {
				// This was a structured output tool - emit as text message instead
				textContent := accumulatedArgs
				if textContent == "" {
					textContent = "{}"
				}

				// Create ContentBlocks with output_text type instead of ContentStr
				contentBlock := schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &textContent,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
					},
				}

				item := &schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Status: schemas.Ptr("completed"),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{contentBlock},
					},
				}
				if itemID != "" {
					item.ID = &itemID
				}
				var itemIDPtr *string
				if itemID != "" {
					itemIDPtr = &itemID
				}

				// Emit output_item.added for the text message
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Emit the same content_part / output_text events an ordinary text
				// block emits. Without them a consumer that reads the incremental
				// events rather than the item snapshot — the Gemini /genai stream
				// converter, the OpenAI Responses SDK — sees a stream with no text
				// in it, which is how a schema-constrained request to a tool-based
				// structured-output provider (Vertex, Bedrock Mantle, Azure) came
				// back empty while the same request without a schema streamed fine.
				//
				// The whole document goes out in one delta rather than replaying the
				// input_json_delta fragments: a tool call's arguments are only valid
				// JSON once complete, so forwarding `{"text":` as a text delta would
				// hand a parse error to any client decoding deltas as they arrive.
				emptyText := ""
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartAdded,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         itemIDPtr,
					Part: &schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeText,
						Text: &emptyText,
						ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						},
					},
				})

				deltaText := textContent
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputTextDelta,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         itemIDPtr,
					Delta:          &deltaText,
				})

				doneText := textContent
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputTextDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         itemIDPtr,
					Text:           &doneText,
				})

				partText := textContent
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeContentPartDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					ItemID:         itemIDPtr,
					Part: &schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeText,
						Text: &partText,
						ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						},
					},
				})

				// Emit output_item.done
				responses = append(responses, &schemas.BifrostResponsesStreamResponse{
					Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Item:           item,
				})

				// Clear the buffer and tracking
				delete(state.ToolArgumentBuffers, outputIndex)
				state.StructuredOutputIndex = nil
				state.UsedStructuredOutputTool = true

				return responses, nil, false
			}

			// Check if this is a tool call (function_call or MCP call)
			// If we have accumulated arguments, emit appropriate arguments.done first
			// Note: we check hasArgs only (not accumulatedArgs != "") to handle zero-arg tool calls
			if accumulatedArgs, hasArgs := state.ToolArgumentBuffers[outputIndex]; hasArgs && isStreamedClientToolSearchCall(state, outputIndex) {
				if accumulatedArgs == "" {
					accumulatedArgs = "{}"
				}
				storedItem := state.OutputItems[outputIndex]
				storedItem.ResponsesToolMessage.Arguments = &accumulatedArgs
				storedItem.Status = schemas.Ptr("completed")
				delete(state.ToolArgumentBuffers, outputIndex)
			} else if hasArgs {
				// Update the stored output item with the final arguments
				if storedItem, exists := state.OutputItems[outputIndex]; exists && storedItem.ResponsesToolMessage != nil {
					storedItem.ResponsesToolMessage.Arguments = &accumulatedArgs
					storedItem.Status = schemas.Ptr("completed")
				}

				// Emit appropriate arguments.done based on whether this is an MCP call
				var doneType schemas.ResponsesStreamResponseType
				if state.MCPCallOutputIndices[outputIndex] {
					doneType = schemas.ResponsesStreamResponseTypeMCPCallArgumentsDone
				} else {
					doneType = schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone
				}

				response := &schemas.BifrostResponsesStreamResponse{
					Type:           doneType,
					SequenceNumber: sequenceNumber + len(responses),
					OutputIndex:    schemas.Ptr(outputIndex),
					ContentIndex:   chunk.Index,
					Arguments:      &accumulatedArgs,
				}
				if itemID != "" {
					response.ItemID = &itemID
				}
				responses = append(responses, response)
				// Clear the buffer and MCP tracking
				delete(state.ToolArgumentBuffers, outputIndex)
				delete(state.MCPCallOutputIndices, outputIndex)
			}

			// Emit output_item.done for all content blocks (text, tool, etc.)
			statusCompleted := "completed"
			doneItemID := state.ItemIDs[outputIndex]
			var doneItem *schemas.ResponsesMessage
			if storedItem, exists := state.OutputItems[outputIndex]; exists {
				copied := *storedItem
				if storedItem.ResponsesToolMessage != nil {
					toolMsgCopy := *storedItem.ResponsesToolMessage
					copied.ResponsesToolMessage = &toolMsgCopy
				}
				doneItem = &copied
			} else {
				// Build content blocks from accumulated text (captured above)
				contentBlocks := []schemas.ResponsesMessageContentBlock{}
				if accText != "" {
					textCopy := accText
					contentBlocks = []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesOutputMessageContentTypeText,
							Text: &textCopy,
							ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
								Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
								LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
							},
						},
					}
				}
				delete(state.TextBuffers, outputIndex)
				doneItem = &schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:   schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
					Status: &statusCompleted,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: contentBlocks,
					},
				}
				if doneItemID != "" {
					doneItem.ID = &doneItemID
				}
				// Only persist synthesized items that actually have text content — reasoning
				// and MCP blocks fall through here without storedItems but must not pollute
				// response.completed with empty assistant message shells.
				if len(contentBlocks) > 0 {
					cloned := *doneItem
					clonedContent := *doneItem.Content
					cloned.Content = &clonedContent
					state.OutputItems[outputIndex] = &cloned
				}
			}
			responses = append(responses, &schemas.BifrostResponsesStreamResponse{
				Type:           schemas.ResponsesStreamResponseTypeOutputItemDone,
				SequenceNumber: sequenceNumber + len(responses),
				OutputIndex:    schemas.Ptr(outputIndex),
				ContentIndex:   chunk.Index,
				Item:           doneItem,
			})

			return responses, nil, false
		}

	case AnthropicStreamEventTypeMessageDelta:
		if done := state.closeDeferredCodeExec(sequenceNumber); done != nil {
			rest, bErr, end := chunk.ToBifrostResponsesStream(ctx, sequenceNumber+1, state)
			return append([]*schemas.BifrostResponsesStreamResponse{done}, rest...), bErr, end
		}
		// A search still open here was deferred: close it before the message-level events.
		if done := state.closeDeferredWebSearch(sequenceNumber); done != nil {
			rest, bErr, end := chunk.ToBifrostResponsesStream(ctx, sequenceNumber+1, state)
			return append([]*schemas.BifrostResponsesStreamResponse{done}, rest...), bErr, end
		}
		// The delta object is REQUIRED on this event, and a well-formed upstream
		// always sends it -- but reading it unconditionally made a malformed one
		// fatal rather than merely wrong: this streaming goroutine has no
		// recover(), so an upstream `message_delta` carrying usage and no delta
		// object took the whole process down on a nil dereference (reproduced
		// against a running gateway, and covered by
		// TestMessageDeltaWithoutAnUpstreamDeltaObjectIsServed). The event
		// still carries usage worth relaying, and the egress supplies the stop
		// fields the client requires, so the turn is served instead.
		if chunk.Delta != nil {
			// The sandbox container is delivered here, after all content blocks; fold
			// it onto the code_interpreter_call(s) at message_stop.
			if chunk.Delta.Container != nil {
				state.Container = chunk.Delta.Container
			}
			if chunk.Delta.StopReason != nil {
				mapped := ConvertAnthropicFinishReasonToBifrost(*chunk.Delta.StopReason)
				if state.UsedStructuredOutputTool && !state.SeenRealToolCall &&
					mapped == string(schemas.BifrostFinishReasonToolCalls) {
					mapped = string(schemas.BifrostFinishReasonStop)
				}
				state.StopReason = &mapped
				if *chunk.Delta.StopReason == AnthropicStopReasonStopSequence {
					state.StopSequence = chunk.Delta.StopSequence
				}
			}
			if chunk.Delta.StopDetails != nil {
				state.StopDetails = stopDetailsToBifrost(chunk.Delta.StopDetails)
			}
			if len(chunk.Delta.SafeguardResults) > 0 {
				state.SafeguardResults = chunk.Delta.SafeguardResults
			}
		}
		// Check if integration type in ctx is anthropic
		if ctx.Value(schemas.BifrostContextKeyIntegrationType) == "anthropic" {
			// Convert usage from Anthropic format to Bifrost. Anthropic's usage
			// counters are per-request totals rather than per-event increments, so
			// a message_delta that reports only output_tokens still describes a
			// request whose input tokens were stated on message_start. Converting
			// the delta alone would send input_tokens: 0 to a native client, and a
			// client that applies delta fields whenever present (the Anthropic SDK
			// accumulator does) would overwrite the real count with zero. Fill the
			// input side back in, keeping everything this event actually carried.
			usageForConversion := usageWithStartInputTokens(chunk.Usage, state.StartUsage)
			bifrostUsage := ConvertAnthropicUsageToBifrostUsage(usageForConversion)

			// Use the already-remapped stop reason so SO overrides are preserved.
			var stopReason *string
			if state.StopReason != nil {
				stopReason = state.StopReason
			}

			// Create response object with usage and stop reason
			response := &schemas.BifrostResponsesResponse{
				CreatedAt: state.CreatedAt,
			}
			if state.MessageID != nil {
				response.ID = state.MessageID
			}
			if state.Model != nil {
				response.Model = *state.Model
			}
			if stopReason != nil {
				response.StopReason = stopReason
			}
			response.StopDetails = state.StopDetails
			response.StopSequence = state.StopSequence
			if bifrostUsage != nil {
				response.Usage = bifrostUsage
				response.Speed = chunk.Usage.Speed
				response.InferenceGeo = chunk.Usage.InferenceGeo
			}
			// Carry the sandbox container on the message_delta event so the reverse
			// converter can re-emit it (Anthropic delivers it here, not earlier).
			if state.Container != nil {
				response.Container = &schemas.ResponsesResponseContainer{
					ID:        state.Container.ID,
					ExpiresAt: state.Container.ExpiresAt,
				}
			}

			response.SafeguardResults = state.SafeguardResults

			// Mark that we already emitted a message_delta so response.completed
			// doesn't synthesize a duplicate one.
			state.HasEmittedMessageDelta = true

			return []*schemas.BifrostResponsesStreamResponse{{
				Type:           "message_delta",
				SequenceNumber: sequenceNumber,
				Response:       response,
			}}, nil, false
		}
		// Message-level updates (like stop reason, usage, etc.)
		// Note: We don't emit output_item.done here because items are already closed
		// by content_block_stop. This event is informational only.
		return nil, nil, false

	case AnthropicStreamEventTypeMessageStop:
		if done := state.closeDeferredCodeExec(sequenceNumber); done != nil {
			rest, bErr, end := chunk.ToBifrostResponsesStream(ctx, sequenceNumber+1, state)
			return append([]*schemas.BifrostResponsesStreamResponse{done}, rest...), bErr, end
		}
		// A stream with no message_delta still closes a deferred search before completing.
		if done := state.closeDeferredWebSearch(sequenceNumber); done != nil {
			rest, bErr, end := chunk.ToBifrostResponsesStream(ctx, sequenceNumber+1, state)
			return append([]*schemas.BifrostResponsesStreamResponse{done}, rest...), bErr, end
		}
		// Message stop - emit response.completed (OpenAI-style)
		response := &schemas.BifrostResponsesResponse{
			CreatedAt: state.CreatedAt,
		}
		if state.MessageID != nil {
			response.ID = state.MessageID
		}
		if state.Model != nil {
			response.Model = *state.Model
		}
		if state.StopReason != nil {
			response.StopReason = state.StopReason
		}
		response.StopDetails = state.StopDetails
		response.StopSequence = state.StopSequence
		response.SafeguardResults = state.SafeguardResults

		// Fold the sandbox container (delivered on the final message_delta) onto
		// every code_interpreter_call so response.completed carries it (mirrors the
		// non-streaming container lift in ToBifrostResponsesResponse). Also expose it
		// at the response level so the reverse converter can re-emit it if it builds
		// the message_delta from this completed event.
		if state.Container != nil {
			response.Container = &schemas.ResponsesResponseContainer{
				ID:        state.Container.ID,
				ExpiresAt: state.Container.ExpiresAt,
			}
			for _, item := range state.OutputItems {
				if item == nil || item.Type == nil ||
					*item.Type != schemas.ResponsesMessageTypeCodeInterpreterCall ||
					item.ResponsesToolMessage == nil {
					continue
				}
				if item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall == nil {
					item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall = &schemas.ResponsesCodeInterpreterToolCall{}
				}
				item.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.ContainerID = state.Container.ID
				if state.Container.ExpiresAt != nil {
					if item.ResponsesToolMessage.ResponsesCodeExecutionCall == nil {
						item.ResponsesToolMessage.ResponsesCodeExecutionCall = &schemas.ResponsesCodeExecutionCall{}
					}
					item.ResponsesToolMessage.ResponsesCodeExecutionCall.ContainerExpiresAt = state.Container.ExpiresAt
				}
			}
		}

		// Populate the Output array from accumulated items for response.completed
		// This is needed for clients that check Output for function_call items
		if len(state.OutputItems) > 0 {
			// Sort by output index to maintain order
			response.Output = make([]schemas.ResponsesMessage, 0, len(state.OutputItems))
			for i := 0; i < state.CurrentOutputIndex; i++ {
				if item, exists := state.OutputItems[i]; exists {
					response.Output = append(response.Output, *item)
				}
			}
		}

		// A truncated or refused turn terminates with response.incomplete, not response.completed.
		terminalType := schemas.ResponsesStreamResponseTypeCompleted
		response.Status, response.IncompleteDetails = anthropicResponsesStatus(response.StopReason)
		if response.Status != nil && *response.Status == schemas.ResponsesResponseStatusIncomplete {
			terminalType = schemas.ResponsesStreamResponseTypeIncomplete
			schemas.MarkTruncatedOutputItem(response.Output)
		}

		return []*schemas.BifrostResponsesStreamResponse{{
			Type:           terminalType,
			SequenceNumber: sequenceNumber,
			Response:       response,
		}}, nil, true // Indicate stream is complete

	case AnthropicStreamEventTypePing:
		return []*schemas.BifrostResponsesStreamResponse{{
			Type:           schemas.ResponsesStreamResponseTypePing,
			SequenceNumber: sequenceNumber,
		}}, nil, false

	case AnthropicStreamEventTypeError:
		if chunk.Error != nil {
			// Send error event
			bifrostErr := &schemas.BifrostError{
				IsBifrostError: false,
				StatusCode:     schemas.Ptr(streamErrorStatus(chunk.Error.Type)),
				Error: &schemas.ErrorField{
					Type:    &chunk.Error.Type,
					Message: chunk.Error.Message,
				},
			}

			return []*schemas.BifrostResponsesStreamResponse{{
				Type:           schemas.ResponsesStreamResponseTypeError,
				SequenceNumber: sequenceNumber,
				Message:        &chunk.Error.Message,
			}}, bifrostErr, false
		}
	}

	return nil, nil, false
}

// ToAnthropicResponsesStreamResponse converts a Bifrost Responses stream response
// to Anthropic SSE frames, enforcing the content-block invariant every Anthropic
// client assembles against: a content_block_delta must match the type its
// content_block_start opened.
//
// This is the single frame source for every non-Claude model -- the raw passthrough
// path that interleaves verbatim upstream frames only applies to Claude models (see
// shouldUsePassthrough in the transport) -- so guarding here covers the whole
// surface. The branches below each choose a block type independently and cannot see
// what the others opened, which is how a reasoning block opened as redacted_thinking
// and a tool call opened as thinking both reached clients and aborted their turns.
func ToAnthropicResponsesStreamResponse(ctx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesStreamResponse) []*AnthropicStreamEvent {
	var state *anthropicToResponsesStreamState
	var released []*schemas.BifrostResponsesStreamResponse
	if ctx != nil {
		state = getOrCreateAnthropicToResponsesStreamState(ctx)
	}
	if state != nil && bifrostResp != nil {
		var held bool
		if released, held = state.holdTrailingSignature(bifrostResp); held {
			return nil
		}
	}
	// Record each released block before converting the next event. A late summary
	// needs the redacted block's type to reopen it as thinking.
	var prior []*AnthropicStreamEvent
	for _, resp := range released {
		frames := toAnthropicResponsesStreamEvents(ctx, resp)
		prior = append(prior, enforceStreamBlockTypes(state, frames)...)
	}
	events := toAnthropicResponsesStreamEvents(ctx, bifrostResp)
	// Restore safeguard_results (Claude Code auto-mode classifier) captured from
	// the upstream event onto the first re-rendered frame, so re-rendering does
	// not strip it.
	if len(events) > 0 && events[0] != nil && bifrostResp != nil && len(bifrostResp.SafeguardResults) > 0 {
		events[0].SafeguardResults = bifrostResp.SafeguardResults
	}
	if state == nil {
		return events
	}
	events = enforceStreamBlockTypes(state, events)
	if len(prior) > 0 {
		events = append(prior, events...)
	}
	if len(events) == 0 {
		return events
	}
	state.recordEmittedTextEvents(events)
	// The terminal frame is the last one that can carry usage worth reshaping, so
	// the prompt-usage readings are released once it has been rendered -- here,
	// rather than when the reader goroutine returned, because this frame is
	// marshalled from the chunk channel after that goroutine has already exited.
	for _, event := range events {
		if event != nil && event.Type == AnthropicStreamEventTypeMessageStop {
			closeAnthropicStreamDeltaPromptUsageLedger(ctx)
			break
		}
	}
	return events
}

// enforceStreamBlockTypes tracks the type each content_block_start opens and drops
// any content_block_delta that block cannot accept.
//
// Dropping is deliberately asymmetric with the damage: a suppressed delta costs one
// fragment of reasoning or one signature, while forwarding it ends the client's turn
// with a hard error.
//
// This is a seatbelt, not the fix. A converter branch that trips it has a bug of its
// own -- the branch chose a block type the delta it later emits cannot land on -- so
// the tests in streamblocktype_test.go assert the emitted shape directly rather than
// relying on this to launder it.
func enforceStreamBlockTypes(state *anthropicToResponsesStreamState, events []*AnthropicStreamEvent) []*AnthropicStreamEvent {
	kept := events[:0]
	for _, event := range events {
		if event == nil || event.Index == nil {
			kept = append(kept, event)
			continue
		}
		index := *event.Index

		switch event.Type {
		case AnthropicStreamEventTypeContentBlockStart:
			if event.ContentBlock != nil {
				state.setBlockType(index, event.ContentBlock.Type)
				if event.ContentBlock.Type == AnthropicContentBlockTypeToolUse {
					state.emittedToolUse = true
				}
			}
		case AnthropicStreamEventTypeContentBlockDelta:
			// An index with no recorded start is left alone: block-index bookkeeping
			// desyncs are blockIndexMisses' job to surface, and dropping the delta
			// here would mask that separate defect behind this one.
			if blockType := state.blockType(index); blockType != "" && event.Delta != nil &&
				!blockAcceptsDeltaType(blockType, event.Delta.Type) {
				continue
			}
		case AnthropicStreamEventTypeContentBlockStop:
			state.setBlockType(index, "")
		}

		kept = append(kept, event)
	}
	return kept
}

// toAnthropicResponsesStreamEvents maps a single Bifrost Responses stream chunk to the
// raw Anthropic stream events it represents, including the stop_reason/stop_sequence
// carried on message_delta. ToAnthropicResponsesStreamResponse post-processes the result.
func toAnthropicResponsesStreamEvents(ctx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesStreamResponse) []*AnthropicStreamEvent {
	if bifrostResp == nil {
		return nil
	}

	streamResp := &AnthropicStreamEvent{}

	// Map ResponsesStreamResponse types to Anthropic stream events
	switch bifrostResp.Type {
	case schemas.ResponsesStreamResponseTypeSafeguardsUpdate:
		return []*AnthropicStreamEvent{{Type: AnthropicStreamEventTypeSafeguardsUpdate, SafeguardResults: bifrostResp.SafeguardResults}}
	case schemas.ResponsesStreamResponseTypeCreated:
		// Only convert response.created back to message_start (not response.in_progress to avoid duplicates)
		streamResp.Type = AnthropicStreamEventTypeMessageStart
		{
			// The message object is built unconditionally, even when the created event
			// carries no BifrostResponsesResponse at all: a bare {"type":"message_start"}
			// fails the same strict-client validation as one missing usage, and there is
			// always enough in ExtraFields to render a usable frame.
			//
			// Use actual usage if available (forwarded from upstream message_start).
			// When unknown — Bedrock Converse reports usage only on its terminal event,
			// and every provider routed through providerUtils.SendCreatedEventResponsesChunk
			// hands us an empty BifrostResponsesResponse — the key must still be emitted.
			// message_start.usage is not optional in practice: Anthropic populates it on
			// every real stream, and @ai-sdk/anthropic's message_start schema marks
			// usage.input_tokens required (id/model/role are nullish), so omitting it
			// aborts the stream before the first token reaches the client (see #5885).
			//
			// Zeros rather than Anthropic's own output_tokens:1 placeholder: the frame is
			// provisional either way, but Bifrost's Bedrock message_delta carries absolute
			// totals rather than Anthropic's cumulative deltas, so a client that sums the
			// two would over-count. Zero is neutral under both readings, and the terminal
			// message_delta remains the authoritative source of the real figures.
			var messageUsage *AnthropicUsage
			if bifrostResp.Response != nil && bifrostResp.Response.Usage != nil {
				messageUsage = ConvertBifrostUsageToAnthropicUsage(bifrostResp.Response.Usage)
			}
			if messageUsage == nil {
				messageUsage = &AnthropicUsage{
					InputTokens:              0,
					OutputTokens:             0,
					CacheReadInputTokens:     0,
					CacheCreationInputTokens: 0,
					CacheCreation: AnthropicUsageCacheCreation{
						Ephemeral5mInputTokens: 0,
						Ephemeral1hInputTokens: 0,
					},
				}
			}
			streamMessage := &AnthropicMessageResponse{
				Type:    "message",
				Role:    "assistant",
				Content: []AnthropicContentBlock{}, // Always empty array in message_start
				Usage:   messageUsage,
			}
			if bifrostResp.Response != nil && bifrostResp.Response.ID != nil {
				streamMessage.ID = *bifrostResp.Response.ID
			}
			// Prefer Response.Model, then ResolvedModelUsed, then OriginalModelRequested
			if bifrostResp.Response != nil && bifrostResp.Response.Model != "" {
				streamMessage.Model = bifrostResp.Response.Model
			} else if bifrostResp.ExtraFields.ResolvedModelUsed != "" {
				streamMessage.Model = bifrostResp.ExtraFields.ResolvedModelUsed
			} else if bifrostResp.ExtraFields.OriginalModelRequested != "" {
				streamMessage.Model = bifrostResp.ExtraFields.OriginalModelRequested
			}
			// Cache diagnostics arrives on message_start (cache-diagnosis-2026-04-07).
			if bifrostResp.Response != nil && bifrostResp.Response.Diagnostics != nil {
				streamMessage.Diagnostics = bifrostResp.Response.Diagnostics
			}
			if bifrostResp.Response != nil && bifrostResp.Response.InputTransformations != nil {
				streamMessage.InputTransformations = bifrostResp.Response.InputTransformations
			}
			// safeguard_results nested in message_start.message (Claude Code
			// auto-mode classifier) — restore from the created chunk's carry.
			if bifrostResp.Response != nil && len(bifrostResp.Response.SafeguardResults) > 0 {
				streamMessage.SafeguardResults = bifrostResp.Response.SafeguardResults
			}
			streamResp.Message = streamMessage
		}
	case schemas.ResponsesStreamResponseTypeInProgress:
		// Skip converting response.in_progress back to avoid duplicate message_start events
		// This is an OpenAI-style lifecycle event that doesn't map directly to Anthropic events
		return nil

	case schemas.ResponsesStreamResponseTypeOutputItemAdded:
		// Every output item starts exactly one primary Anthropic content block here;
		// allocate its index once (deltas/stops look it up, result blocks get fresh
		// indices). This is the single source of truth for block numbering.
		// OpenAI tool search items carry their whole payload on output_item.done, so
		// their blocks, and the indices for them, are all decided there: some render no
		// block, and a reserved but unused index would skip a number.
		if isVerbatimToolSearchItem(bifrostResp.Item) {
			return nil
		}
		addedState := getOrCreateAnthropicToResponsesStreamState(ctx)
		blockIdx := addedState.allocBlockIndex(reverseStreamItemKey(bifrostResp))

		// A computer call's actions only arrive on output_item.done, and a batched call
		// becomes several tool_use blocks, so its blocks are all emitted there. On the
		// passthrough path Claude's raw deltas and stop follow, so only the start is ours.
		if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeComputerCall {
			if !addedState.passthrough {
				return nil
			}
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx
			streamResp.ContentBlock = &AnthropicContentBlock{
				Type:  AnthropicContentBlockTypeToolUse,
				ID:    providerUtils.SanitizeAnthropicToolUseIDPtr(bifrostResp.Item.ID),
				Name:  schemas.Ptr(string(AnthropicToolNameComputer)),
				Input: json.RawMessage("{}"),
			}
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebSearchCall {

			// A result-only call opens no server_tool_use (that block was in the previous
			// message); its web_search_tool_result is emitted at the reserved index on done.
			if isWebSearchResultOnlyCall(bifrostResp.Item) {
				return nil
			}

			// Web search call - emit content_block_start with server_tool_use
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx

			// Build the content_block as server_tool_use
			contentBlock := &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeServerToolUse,
				ID:   providerUtils.SanitizeAnthropicToolUseIDPtr(bifrostResp.Item.ID), // The tool use ID
				Name: schemas.Ptr(string(AnthropicToolNameWebSearch)),                  // "web_search"
			}

			// Direct searches stream their query after this event; programmatic
			// searches may already have it. Emit both at output_item.done so the
			// client receives the complete input exactly once, before block stop.
			contentBlock.Input = json.RawMessage("{}")

			// Preserve the caller (set when this search was spawned from inside the
			// code execution sandbox — programmatic tool calling).
			if tm := bifrostResp.Item.ResponsesToolMessage; tm != nil && tm.Caller != nil {
				contentBlock.Caller = &AnthropicToolCaller{
					Type:   AnthropicToolCallerType(tm.Caller.Type),
					ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(tm.Caller.ToolID),
				}
			}

			streamResp.ContentBlock = contentBlock
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeAdvisorCall {

			// Advisor call - emit content_block_start with server_tool_use (input is always empty)
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx
			toolUseID := bifrostResp.Item.ID
			if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.CallID != nil {
				toolUseID = bifrostResp.Item.ResponsesToolMessage.CallID
			}
			toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)
			streamResp.ContentBlock = &AnthropicContentBlock{
				Type:  AnthropicContentBlockTypeServerToolUse,
				ID:    toolUseID,
				Name:  schemas.Ptr(string(AnthropicToolNameAdvisor)),
				Input: json.RawMessage("{}"),
			}
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeCodeInterpreterCall {

			// A result-only call opens no server_tool_use; see output_item.done.
			if isCodeExecResultOnlyCall(bifrostResp.Item) {
				return nil
			}

			// Code interpreter call - emit content_block_start with server_tool_use.
			// Input is empty here; the verbatim input is streamed at output_item.done.
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx
			toolUseID := bifrostResp.Item.ID
			toolName := string(AnthropicToolNameCodeExecution)
			if tm := bifrostResp.Item.ResponsesToolMessage; tm != nil {
				if tm.CallID != nil {
					toolUseID = tm.CallID
				}
				if tm.ResponsesCodeExecutionCall != nil && tm.ResponsesCodeExecutionCall.ToolName != "" {
					toolName = tm.ResponsesCodeExecutionCall.ToolName
				}
			}
			// Remember the sub-tool so code.done can rebuild {"code"|"command": …}.
			if addedState.codeExecToolNameByItem == nil {
				addedState.codeExecToolNameByItem = make(map[string]string)
			}
			addedState.codeExecToolNameByItem[reverseStreamItemKey(bifrostResp)] = toolName
			streamResp.ContentBlock = &AnthropicContentBlock{
				Type:  AnthropicContentBlockTypeServerToolUse,
				ID:    providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID),
				Name:  schemas.Ptr(toolName),
				Input: json.RawMessage("{}"),
			}
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebFetchCall {

			// Web fetch call - emit content_block_start with server_tool_use. The
			// paired web_fetch_tool_result block is emitted at output_item.done when
			// the typed result payload is available.
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx
			if blocks := convertBifrostWebFetchCallToAnthropicBlocks(bifrostResp.Item); len(blocks) > 0 {
				streamResp.ContentBlock = &blocks[0]
			}
		} else {
			// Text or other content blocks - emit content_block_start
			streamResp.Type = AnthropicStreamEventTypeContentBlockStart
			streamResp.Index = blockIdx

			// Build content_block based on item type
			if bifrostResp.Item != nil {
				contentBlock := &AnthropicContentBlock{}

				// Check if this is a compaction item (message with compaction content block)
				if isCompactionItem(bifrostResp.Item) {
					contentBlock.Type = AnthropicContentBlockTypeCompaction
					contentBlock.Content = &AnthropicContent{ContentStr: schemas.Ptr("")}
					if bifrostResp.Item.Content.ContentBlocks[0].CacheControl != nil {
						contentBlock.CacheControl = bifrostResp.Item.Content.ContentBlocks[0].CacheControl
					}
					if cmp := bifrostResp.Item.Content.ContentBlocks[0].ResponsesOutputMessageContentCompaction; cmp != nil {
						// Inline definitions are rebuilt by the regular tool converter, which picks
						// dated server-tool versions from the model, so resolve the attempt's caps
						// instead of passing empty ones (which would downgrade web_search_20260209).
						caps := schemas.ResolveModelCaps(attemptProvider(bifrostResp.ExtraFields), attemptModel(bifrostResp.ExtraFields))
						contentBlock.ToolChanges = convertBifrostContentBlocksToAnthropic(caps, cmp.ToolChanges)
					}
				} else if isFallbackItem(bifrostResp.Item) {
					contentBlock.Type = AnthropicContentBlockTypeFallback
					if fb := bifrostResp.Item.Content.ContentBlocks[0].ResponsesOutputMessageContentFallback; fb != nil {
						contentBlock.From = &AnthropicFallbackModel{Model: fb.FromModel}
						contentBlock.To = &AnthropicFallbackModel{Model: fb.ToModel}
						if fb.TriggerType != "" {
							contentBlock.Trigger = &AnthropicFallbackTrigger{Type: fb.TriggerType, Category: fb.TriggerCategory}
						}
					}
				} else if bifrostResp.Item.Type != nil {
					switch *bifrostResp.Item.Type {
					case schemas.ResponsesMessageTypeMessage:
						contentBlock.Type = AnthropicContentBlockTypeText
						contentBlock.Text = schemas.Ptr("")
					case schemas.ResponsesMessageTypeReasoning:
						// embedID gates smuggling the real OpenAI reasoning item id into
						// signature/data (see providerUtils.ShouldEmbedReasoningItemID and
						// convertBifrostReasoningToAnthropicThinking for why).
						embedID := streamEmbedsReasoningItemID(ctx, bifrostResp.ExtraFields)
						encrypted, hasSummary := reasoningPayloadAndSummary(bifrostResp.Item)
						// Redacted-only reasoning (encrypted payload, nothing visible) is an
						// atomic block: the payload rides in `data` on this very frame and no
						// delta ever follows. Anything with visible reasoning -- or an item
						// that has not accumulated its payload yet, the normal incremental
						// case -- must open as `thinking`, because the summary deltas that
						// follow are only legal against a thinking block. Opening it as
						// redacted_thinking here made clients discard every thinking_delta
						// and abort the turn outright on a signature_delta.
						//
						// The encrypted half is not dropped: output_item.done emits it as its
						// own redacted_thinking block, mirroring the non-streaming converter
						// (see convertBifrostReasoningToAnthropicThinking, which emits the
						// summary and the encrypted payload as separate blocks for exactly
						// the same reason).
						if encrypted != "" && !hasSummary {
							contentBlock.Type = AnthropicContentBlockTypeRedactedThinking
							data := encrypted
							if embedID {
								data = providerUtils.EmbedReasoningItemID(bifrostResp.Item.ID, data)
							}
							contentBlock.Data = &data
						} else {
							contentBlock.Type = AnthropicContentBlockTypeThinking
							contentBlock.Thinking = schemas.Ptr("")
							signature := ""
							if embedID {
								signature = providerUtils.EmbedReasoningItemID(bifrostResp.Item.ID, "")
							}
							contentBlock.Signature = &signature
						}
					case schemas.ResponsesMessageTypeFunctionCall:
						// Check if this item actually has reasoning content (misclassified)
						// When thinking is enabled, reasoning content might be incorrectly classified as FunctionCall
						if bifrostResp.Item.ResponsesReasoning != nil {
							// This is actually reasoning content, not a function call, so it
							// follows the same rule as the reasoning branch above: open
							// redacted_thinking only when the encrypted payload is all the item
							// has. Judging on "has encrypted content" alone downgraded a
							// summary-bearing item to an atomic block, and the signature_delta
							// that follows is the frame the client throws
							// "Content block is not a thinking block" on. The encrypted half is
							// not dropped -- output_item.done splits it into its own
							// redacted_thinking block, which is why isReasoningItem has to route
							// this shape there as well.
							embedID := streamEmbedsReasoningItemID(ctx, bifrostResp.ExtraFields)
							encrypted, hasSummary := reasoningPayloadAndSummary(bifrostResp.Item)
							if encrypted != "" && !hasSummary {
								contentBlock.Type = AnthropicContentBlockTypeRedactedThinking
								data := encrypted
								if embedID {
									data = providerUtils.EmbedReasoningItemID(bifrostResp.Item.ID, data)
								}
								contentBlock.Data = &data
							} else {
								contentBlock.Type = AnthropicContentBlockTypeThinking
								contentBlock.Thinking = schemas.Ptr("")
								signature := ""
								if embedID {
									signature = providerUtils.EmbedReasoningItemID(bifrostResp.Item.ID, "")
								}
								contentBlock.Signature = &signature
							}
						} else {
							// A real function call. It always opens as tool_use: the
							// input_json_delta events that follow are only legal against a
							// tool_use block, so guessing "this first-position call is really
							// thinking" whenever the response happened to carry reasoning
							// stranded the call and aborted the client's turn. Reasoning
							// genuinely misclassified as a function call is already caught by
							// the ResponsesReasoning != nil branch above, which has the actual
							// reasoning payload to go on rather than a positional guess.
							contentBlock.Type = AnthropicContentBlockTypeToolUse
							if bifrostResp.Item.ResponsesToolMessage != nil {
								contentBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(bifrostResp.Item.ResponsesToolMessage.CallID)
								contentBlock.Name = bifrostResp.Item.ResponsesToolMessage.Name
								contentBlock.ToolsetName = bifrostResp.Item.ResponsesToolMessage.ToolsetName
								// Always start with empty input for streaming compatibility
								contentBlock.Input = json.RawMessage("{}")

								// Track WebSearch tools so we can skip their argument deltas
								// and regenerate them synthetically (with sanitization) at output_item.done
								if bifrostResp.Item.ResponsesToolMessage.Name != nil &&
									*bifrostResp.Item.ResponsesToolMessage.Name == "WebSearch" {
									streamState := getOrCreateAnthropicToResponsesStreamState(ctx)
									if streamState.webSearchItemIDs == nil {
										streamState.webSearchItemIDs = make(map[string]bool)
									}
									streamState.webSearchItemIDs[reverseStreamItemKey(bifrostResp)] = true
								}
							}
						}
					case schemas.ResponsesMessageTypeMCPCall:
						contentBlock.Type = AnthropicContentBlockTypeMCPToolUse
						if bifrostResp.Item.ResponsesToolMessage != nil {
							contentBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(bifrostResp.Item.ID)
							contentBlock.Name = bifrostResp.Item.ResponsesToolMessage.Name
							contentBlock.ServerName = bifrostResp.Item.ResponsesToolMessage.ServerLabel
							// Always start with empty input for streaming compatibility
							contentBlock.Input = json.RawMessage("{}")
						}
					}
				}
				if contentBlock.Type != "" {
					streamResp.ContentBlock = contentBlock
				}
			}
		}

		// Generate synthetic input_json_delta events for tool calls with arguments
		var events []*AnthropicStreamEvent
		events = append(events, streamResp)

		// Generate compaction_delta event for compaction items
		if isCompactionItem(bifrostResp.Item) {
			block := bifrostResp.Item.Content.ContentBlocks[0]
			if block.ResponsesOutputMessageContentCompaction != nil {
				events = append(events, &AnthropicStreamEvent{
					Type:  AnthropicStreamEventTypeContentBlockDelta,
					Index: blockIdx,
					Delta: &AnthropicStreamDelta{
						Type:    AnthropicStreamDeltaTypeCompaction,
						Content: &block.ResponsesOutputMessageContentCompaction.Summary,
					},
				})
			}
		}

		// Check if this is a tool call with arguments that need to be streamed
		if bifrostResp.Item != nil && bifrostResp.Item.ResponsesToolMessage != nil {
			var argumentsJSON string
			var shouldGenerateDeltas bool

			switch *bifrostResp.Item.Type {
			case schemas.ResponsesMessageTypeFunctionCall:
				if bifrostResp.Item.ResponsesToolMessage.Arguments != nil && *bifrostResp.Item.ResponsesToolMessage.Arguments != "" {
					argumentsJSON = *bifrostResp.Item.ResponsesToolMessage.Arguments
					shouldGenerateDeltas = true
				}
			case schemas.ResponsesMessageTypeMCPCall:
				if bifrostResp.Item.ResponsesToolMessage.Arguments != nil && *bifrostResp.Item.ResponsesToolMessage.Arguments != "" {
					argumentsJSON = *bifrostResp.Item.ResponsesToolMessage.Arguments
					shouldGenerateDeltas = true
				}
			}
			if shouldGenerateDeltas && argumentsJSON != "" {
				// Generate synthetic input_json_delta events by chunking the JSON.
				deltaEvents := generateSyntheticInputJSONDeltas(argumentsJSON, blockIdx)
				events = append(events, deltaEvents...)
			}
		}

		return events
	case schemas.ResponsesStreamResponseTypeContentPartAdded:
		return nil

	case schemas.ResponsesStreamResponseTypeOutputTextDelta:
		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
		if bifrostResp.Delta != nil {
			streamResp.Delta = &AnthropicStreamDelta{
				Type: AnthropicStreamDeltaTypeText,
				Text: bifrostResp.Delta,
			}
		}

	case schemas.ResponsesStreamResponseTypeOutputTextDone:
		// Runtime redaction may hold every output_text.delta and release the safe
		// cumulative text only in output_text.done. Anthropic has no equivalent
		// cumulative text event, so emit only the verified suffix before the block
		// closes; passthrough streams keep their raw upstream frames authoritative.
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		if state.passthrough || bifrostResp.Text == nil || *bifrostResp.Text == "" {
			return nil
		}
		blockIndex, ok := state.blockIndexByItem[reverseStreamItemKey(bifrostResp)]
		if !ok || state.blockType(blockIndex) != AnthropicContentBlockTypeText {
			return nil
		}
		missing, ok := state.missingTerminalText(blockIndex, *bifrostResp.Text)
		if !ok {
			return nil
		}
		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = schemas.Ptr(blockIndex)
		streamResp.Delta = &AnthropicStreamDelta{
			Type: AnthropicStreamDeltaTypeText,
			Text: schemas.Ptr(missing),
		}

	case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta:
		// Skip WebSearch tool argument deltas - they will be sent synthetically in output_item.done
		if getOrCreateAnthropicToResponsesStreamState(ctx).webSearchItemIDs[reverseStreamItemKey(bifrostResp)] {
			return nil
		}

		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
		if bifrostResp.Arguments != nil {
			streamResp.Delta = &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: bifrostResp.Arguments,
			}
		} else if bifrostResp.Delta != nil {
			// Handle cases where Delta field is used instead of Arguments
			streamResp.Delta = &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: bifrostResp.Delta,
			}
		}

	case schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDone,
		schemas.ResponsesStreamResponseTypeMCPCallArgumentsDone:
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		arguments := bifrostResp.Arguments
		if arguments == nil {
			arguments = bifrostResp.Delta
		}
		key := reverseStreamItemKey(bifrostResp)
		if state.passthrough || arguments == nil || *arguments == "" || state.webSearchItemIDs[key] {
			return nil
		}
		blockIndex, ok := state.blockIndexByItem[key]
		if !ok {
			return nil
		}
		expectedBlockType := AnthropicContentBlockTypeToolUse
		if bifrostResp.Type == schemas.ResponsesStreamResponseTypeMCPCallArgumentsDone {
			expectedBlockType = AnthropicContentBlockTypeMCPToolUse
		}
		if state.blockType(blockIndex) != expectedBlockType || state.hasEmittedInputJSON(blockIndex) {
			return nil
		}
		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = schemas.Ptr(blockIndex)
		streamResp.Delta = &AnthropicStreamDelta{
			Type:        AnthropicStreamDeltaTypeInputJSON,
			PartialJSON: arguments,
		}

	case schemas.ResponsesStreamResponseTypeReasoningSummaryTextDelta, schemas.ResponsesStreamResponseTypeReasoningTextDelta:
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		key := reverseStreamItemKey(bifrostResp)
		idx := state.blockIndexFor(key)

		// A delta arriving for a block opened as redacted_thinking means the item had
		// visible reasoning after all. Close it and reopen as thinking, else this delta
		// is discarded (thinking_delta) or aborts the turn (signature_delta).
		prefix, idx := upgradeLateSummaryToThinkingBlock(ctx, state, bifrostResp, key, idx)

		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = idx

		// Check if this is a signature delta or text delta
		if bifrostResp.Signature != nil {
			// This is a signature_delta
			if state.reasoningSignaturesByItem == nil {
				state.reasoningSignaturesByItem = make(map[string]string)
			}
			state.reasoningSignaturesByItem[key] += *bifrostResp.Signature
			streamResp.Delta = &AnthropicStreamDelta{
				Type:      AnthropicStreamDeltaTypeSignature,
				Signature: bifrostResp.Signature,
			}
		} else if bifrostResp.Delta != nil {
			// This is a thinking_delta
			streamResp.Delta = &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeThinking,
				Thinking: bifrostResp.Delta,
			}
		}

		if len(prefix) > 0 {
			return append(prefix, streamResp)
		}

	case schemas.ResponsesStreamResponseTypeOutputTextAnnotationAdded:
		// Convert OpenAI annotation to Anthropic citation
		if bifrostResp.Annotation != nil {
			streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
			streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))

			citation := convertAnnotationToAnthropicCitation(*bifrostResp.Annotation)

			streamResp.Delta = &AnthropicStreamDelta{
				Type:     AnthropicStreamDeltaTypeCitations,
				Citation: &citation,
			}
		}

	case schemas.ResponsesStreamResponseTypeContentPartDone:
		return nil

	case schemas.ResponsesStreamResponseTypeOutputItemDone:
		getOrCreateAnthropicToResponsesStreamState(ctx).clearEmittedTextProgress(reverseStreamItemKey(bifrostResp))
		if isVerbatimToolSearchItem(bifrostResp.Item) {
			return openAIToolSearchItemStreamEvents(ctx, bifrostResp)
		}
		// Handle WebSearch tool completion with sanitization and synthetic delta generation
		if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeFunctionCall &&
			bifrostResp.Item.ResponsesToolMessage != nil &&
			bifrostResp.Item.ResponsesToolMessage.Name != nil &&
			*bifrostResp.Item.ResponsesToolMessage.Name == "WebSearch" &&
			bifrostResp.Item.ResponsesToolMessage.Arguments != nil {

			argumentsJSON := sanitizeWebSearchArguments(*bifrostResp.Item.ResponsesToolMessage.Arguments)
			bifrostResp.Item.ResponsesToolMessage.Arguments = &argumentsJSON

			// Generate synthetic input_json_delta events for the sanitized WebSearch arguments
			// This replaces the delta events that were skipped earlier
			var events []*AnthropicStreamEvent

			indexToUse := getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
			deltaEvents := generateSyntheticInputJSONDeltas(argumentsJSON, indexToUse)
			events = append(events, deltaEvents...)

			// Add the content_block_stop event at the end
			stopEvent := &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: indexToUse,
			}
			events = append(events, stopEvent)

			// Clean up the tracking for this WebSearch item
			delete(getOrCreateAnthropicToResponsesStreamState(ctx).webSearchItemIDs, reverseStreamItemKey(bifrostResp))

			return events
		}

		if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeComputerCall {

			// Same blocks as the non-streaming path: one complete tool_use per action, the
			// first at the index reserved on output_item.added.
			state := getOrCreateAnthropicToResponsesStreamState(ctx)
			if state.passthrough {
				// Claude's raw input deltas already filled the block opened on output_item.added.
				return []*AnthropicStreamEvent{{
					Type:  AnthropicStreamEventTypeContentBlockStop,
					Index: state.blockIndexFor(reverseStreamItemKey(bifrostResp)),
				}}
			}
			item := *bifrostResp.Item
			if item.ResponsesToolMessage == nil {
				item.ResponsesToolMessage = &schemas.ResponsesToolMessage{}
			}
			if item.ResponsesToolMessage.CallID == nil {
				toolMsg := *item.ResponsesToolMessage
				toolMsg.CallID = item.ID
				item.ResponsesToolMessage = &toolMsg
			}
			var events []*AnthropicStreamEvent
			for i, block := range convertBifrostComputerCallToAnthropicToolUse(&item) {
				idx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))
				if i > 0 {
					idx = state.allocBlockIndex("")
				}
				input := block.Input
				block.Input = json.RawMessage("{}")
				events = append(events, &AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStart, Index: idx, ContentBlock: &block})
				if len(input) > 0 {
					partial := string(input)
					events = append(events, &AnthropicStreamEvent{
						Type:  AnthropicStreamEventTypeContentBlockDelta,
						Index: idx,
						Delta: &AnthropicStreamDelta{Type: AnthropicStreamDeltaTypeInputJSON, PartialJSON: &partial},
					})
				}
				events = append(events, &AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: idx})
			}
			return events
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebSearchCall {

			// Web search call complete - generate synthetic input_json_delta events, then emit content_block_stop
			var events []*AnthropicStreamEvent
			state := getOrCreateAnthropicToResponsesStreamState(ctx)
			serverIdx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))

			tm := bifrostResp.Item.ResponsesToolMessage
			wsAction := (*schemas.ResponsesWebSearchToolCallAction)(nil)
			if tm != nil && tm.Action != nil {
				wsAction = tm.Action.ResponsesWebSearchToolCallAction
			}

			// The result of a search called in the previous message: only its
			// web_search_tool_result, at the index reserved on output_item.added. When
			// output_item.added did open a server_tool_use here (an in_progress item that
			// finished without a query), close it and emit the result below instead, so
			// no second block starts at an open index.
			if isWebSearchResultOnlyCall(bifrostResp.Item) &&
				state.blockType(*serverIdx) != AnthropicContentBlockTypeServerToolUse {
				resultBlock := webSearchToolResultStreamBlock(bifrostResp.Item, wsAction)
				return []*AnthropicStreamEvent{
					{Type: AnthropicStreamEventTypeContentBlockStart, Index: serverIdx, ContentBlock: resultBlock},
					{Type: AnthropicStreamEventTypeContentBlockStop, Index: serverIdx},
				}
			}

			// Deliver the completed query before closing the server_tool_use.
			// It may not have been available on output_item.added.
			if wsAction != nil && wsAction.Query != nil {
				input := struct {
					Query string `json:"query"`
				}{Query: *wsAction.Query}
				if inputBytes, err := providerUtils.MarshalSorted(input); err == nil {
					events = append(events, &AnthropicStreamEvent{
						Type:  AnthropicStreamEventTypeContentBlockDelta,
						Index: serverIdx,
						Delta: &AnthropicStreamDelta{
							Type:        AnthropicStreamDeltaTypeInputJSON,
							PartialJSON: schemas.Ptr(string(inputBytes)),
						},
					})
				}
			}

			// 1. Stop the server_tool_use after its input has been delivered.
			events = append(events, &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: serverIdx,
			})

			// 2. Emit the paired web_search_tool_result block at a fresh index, also when
			// the search found nothing: Anthropic sends one for every finished search, and
			// a server_tool_use without it is rejected when the turn is sent back. A
			// deferred search (closeDeferredWebSearch) has no result yet: the client sends
			// the bare server_tool_use back and Anthropic runs the search then.
			if !isWebSearchPendingCall(bifrostResp.Item) {
				resultIndex := state.allocBlockIndex("")
				resultBlock := webSearchToolResultStreamBlock(bifrostResp.Item, wsAction)
				events = append(events,
					&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStart, Index: resultIndex, ContentBlock: resultBlock},
					&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: resultIndex},
				)
			}

			return events
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeWebFetchCall {

			// Web fetch call complete - close the server_tool_use block, then emit
			// the paired web_fetch_tool_result block when present.
			state := getOrCreateAnthropicToResponsesStreamState(ctx)
			serverIdx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))
			events := []*AnthropicStreamEvent{{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: serverIdx,
			}}
			if blocks := convertBifrostWebFetchCallToAnthropicBlocks(bifrostResp.Item); len(blocks) > 1 {
				resultIdx := state.allocBlockIndex("")
				resultBlock := blocks[1]
				events = append(events,
					&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStart, Index: resultIdx, ContentBlock: &resultBlock},
					&AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: resultIdx},
				)
			} else if state.passthrough {
				// Older/partial replay items can lack the typed web_fetch result even
				// though upstream consumed a result-block index. Keep later raw
				// passthrough frames aligned with the converter's allocator.
				_ = state.allocBlockIndex("")
			}
			return events
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeCodeInterpreterCall {

			// Code interpreter call complete.
			var events []*AnthropicStreamEvent
			blocks := convertBifrostCodeExecCallToAnthropicBlocks(bifrostResp.Item)
			state := getOrCreateAnthropicToResponsesStreamState(ctx)

			// The result of a call from the previous message: only its *_tool_result,
			// at the index reserved on output_item.added.
			if isCodeExecResultOnlyCall(bifrostResp.Item) && len(blocks) == 1 {
				idx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))
				return []*AnthropicStreamEvent{
					{Type: AnthropicStreamEventTypeContentBlockStart, Index: idx, ContentBlock: &blocks[0]},
					{Type: AnthropicStreamEventTypeContentBlockStop, Index: idx},
				}
			}

			// For python/bash the server_tool_use block was already closed early on
			// code.done. text_editor (and any item not closed there) is still open —
			// close it now from the verbatim carry input, which carries its full
			// multi-key payload (command/path/file_text/…) that Code can't.
			if !state.codeExecServerClosedByItem[reverseStreamItemKey(bifrostResp)] {
				serverIdx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))
				if len(blocks) > 0 && len(blocks[0].Input) > 0 {
					events = append(events, generateSyntheticInputJSONDeltas(string(blocks[0].Input), serverIdx)...)
				}
				events = append(events, &AnthropicStreamEvent{
					Type:  AnthropicStreamEventTypeContentBlockStop,
					Index: serverIdx,
				})
			}

			if len(blocks) > 1 {
				resultIdx := state.allocBlockIndex("")
				resultBlock := blocks[1]
				events = append(events,
					&AnthropicStreamEvent{
						Type:         AnthropicStreamEventTypeContentBlockStart,
						Index:        resultIdx,
						ContentBlock: &resultBlock,
					},
					&AnthropicStreamEvent{
						Type:  AnthropicStreamEventTypeContentBlockStop,
						Index: resultIdx,
					},
				)
			}

			return events
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			*bifrostResp.Item.Type == schemas.ResponsesMessageTypeAdvisorCall {

			// Advisor call complete - emit content_block_stop for the server_tool_use
			// block, then the advisor_tool_result block (start + stop) at a fresh index.
			var events []*AnthropicStreamEvent
			state := getOrCreateAnthropicToResponsesStreamState(ctx)

			toolUseID := bifrostResp.Item.ID
			if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.CallID != nil {
				toolUseID = bifrostResp.Item.ResponsesToolMessage.CallID
			}
			toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)

			serverIdx := state.blockIndexFor(reverseStreamItemKey(bifrostResp))

			// 1. content_block_stop for the server_tool_use block.
			events = append(events, &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: serverIdx,
			})

			// 2. content_block_start for advisor_tool_result at a fresh index.
			resultIdx := state.allocBlockIndex("")
			resultBlock := &AnthropicContentBlock{
				Type:      AnthropicContentBlockTypeAdvisorToolResult,
				ToolUseID: toolUseID,
			}
			if bifrostResp.Item.ResponsesToolMessage != nil && bifrostResp.Item.ResponsesToolMessage.ResponsesAdvisorCall != nil {
				adv := bifrostResp.Item.ResponsesToolMessage.ResponsesAdvisorCall
				resultType := adv.ResultType
				if resultType == "" {
					resultType = "advisor_result"
				}
				resultBlock.Content = &AnthropicContent{
					ContentObj: &AnthropicContentBlock{
						Type:             AnthropicContentBlockType(resultType),
						Text:             adv.Text,
						EncryptedContent: adv.EncryptedContent,
						ErrorCode:        adv.ErrorCode,
						StopReason:       adv.StopReason,
					},
				}
			}
			events = append(events, &AnthropicStreamEvent{
				Type:         AnthropicStreamEventTypeContentBlockStart,
				Index:        resultIdx,
				ContentBlock: resultBlock,
			})

			// 3. content_block_stop for the advisor_tool_result block.
			events = append(events, &AnthropicStreamEvent{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: resultIdx,
			})

			return events
		} else if isReasoningItem(bifrostResp.Item) {

			// Reasoning complete. Close the block opened at output_item.added, then --
			// when that block was a thinking block and the finished item carries an
			// encrypted payload -- emit the payload as its own redacted_thinking block
			// at a fresh index.
			//
			// Two shapes land here. An item that already held both halves at
			// output_item.added opened as thinking so its summary deltas were legal,
			// leaving the encrypted half to be emitted here. An incrementally streamed
			// item had no payload at all at output_item.added and only accumulates it
			// by the time it is done -- previously that payload never reached the
			// client, so a replayed turn lost the reasoning state entirely.
			//
			// Splitting rather than flipping the block's type is what the non-streaming
			// converter already does (convertBifrostReasoningToAnthropicThinking):
			// redacted_thinking is atomic on the wire, carrying its payload in `data`
			// on the start frame, which is why it never receives deltas.
			state := getOrCreateAnthropicToResponsesStreamState(ctx)
			key := reverseStreamItemKey(bifrostResp)
			idx := state.blockIndexFor(key)
			events := []*AnthropicStreamEvent{{
				Type:  AnthropicStreamEventTypeContentBlockStop,
				Index: idx,
			}}

			encrypted, _ := reasoningPayloadAndSummary(bifrostResp.Item)
			signatureSent := state.reasoningSignaturesByItem[key]
			delete(state.reasoningSignaturesByItem, key)
			openedAsThinking := idx != nil && state.blockType(*idx) == AnthropicContentBlockTypeThinking
			// An item upgraded mid-stream (upgradeLateSummaryToThinkingBlock) also reads
			// as "opened as thinking" here, because its key now points at the reopened
			// block -- but its payload already went out in `data` on the redacted block
			// that was closed. Emitting it again would duplicate the reasoning state.
			if encrypted != "" && encrypted != signatureSent && openedAsThinking && !state.reasoningPayloadSent(key) {
				data := encrypted
				if streamEmbedsReasoningItemID(ctx, bifrostResp.ExtraFields) {
					data = providerUtils.EmbedReasoningItemID(bifrostResp.Item.ID, data)
				}
				redactedIdx := state.allocBlockIndex("")
				events = append(events,
					&AnthropicStreamEvent{
						Type:  AnthropicStreamEventTypeContentBlockStart,
						Index: redactedIdx,
						ContentBlock: &AnthropicContentBlock{
							Type: AnthropicContentBlockTypeRedactedThinking,
							Data: &data,
						},
					},
					&AnthropicStreamEvent{
						Type:  AnthropicStreamEventTypeContentBlockStop,
						Index: redactedIdx,
					},
				)
			}
			return events
		} else if bifrostResp.Item != nil &&
			bifrostResp.Item.Type != nil &&
			(*bifrostResp.Item.Type == schemas.ResponsesMessageTypeFunctionCall ||
				*bifrostResp.Item.Type == schemas.ResponsesMessageTypeMCPCall) {

			// Function call or MCP call complete - just emit content_block_stop
			streamResp.Type = AnthropicStreamEventTypeContentBlockStop
			streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
		} else {
			// For text blocks and other content blocks, emit content_block_stop
			streamResp.Type = AnthropicStreamEventTypeContentBlockStop
			streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
		}
	case schemas.ResponsesStreamResponseTypeWebSearchCallInProgress,
		schemas.ResponsesStreamResponseTypeWebSearchCallSearching,
		schemas.ResponsesStreamResponseTypeWebSearchCallCompleted:
		// Web search lifecycle events - these are OpenAI-style events that don't have Anthropic equivalents
		// Skip them to avoid cluttering the stream
		return nil

	case schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDone:
		// Close the code server_tool_use block early — before any nested web_search
		// blocks — only for python/bash, whose entire input reconstructs from the
		// neutral Code (`{"code"|"command": …}`) and which can spawn nested blocks
		// (programmatic tool calling), so sequential ordering requires the early
		// close. text_editor has a multi-key input that Code can't carry (Code is
		// empty) and never spawns nested blocks, so leave its block open and let
		// output_item.done close it from the verbatim carry input.
		if bifrostResp.Code == nil || *bifrostResp.Code == "" {
			return nil
		}
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		key := reverseStreamItemKey(bifrostResp)
		idx := state.blockIndexFor(key)
		inputKey := "code"
		if AnthropicToolName(state.codeExecToolNameByItem[key]) == AnthropicToolNameBashCodeExecution {
			inputKey = "command"
		}
		var events []*AnthropicStreamEvent
		if inputBytes, err := providerUtils.MarshalSorted(map[string]interface{}{inputKey: *bifrostResp.Code}); err == nil {
			events = append(events, generateSyntheticInputJSONDeltas(string(inputBytes), idx)...)
		}
		events = append(events, &AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: idx})
		if state.codeExecServerClosedByItem == nil {
			state.codeExecServerClosedByItem = make(map[string]bool)
		}
		state.codeExecServerClosedByItem[key] = true
		return events

	case schemas.ResponsesStreamResponseTypeCodeInterpreterCallInProgress,
		schemas.ResponsesStreamResponseTypeCodeInterpreterCallCodeDelta,
		schemas.ResponsesStreamResponseTypeCodeInterpreterCallInterpreting,
		schemas.ResponsesStreamResponseTypeCodeInterpreterCallCompleted:
		// Other code interpreter lifecycle events have no Anthropic equivalent.
		return nil

	case schemas.ResponsesStreamResponseTypeProviderRawEvent, schemas.ResponsesStreamResponseTypeInteractionEvent:
		// Raw-only carrier for an unmodeled provider event; it has no typed
		// rendering. The integration's passthrough branch forwards the raw frame
		// before this converter runs, so reaching here means the surface cannot
		// use it — drop it.
		return nil

	case schemas.ResponsesStreamResponseTypePing:
		streamResp.Type = AnthropicStreamEventTypePing

	// response.incomplete is terminal too: a turn cut short by the output-token cap
	// or a content filter still has to close with message_delta + message_stop, or the
	// client is left holding a half-written tool_use with no stop_reason to explain it.
	case schemas.ResponsesStreamResponseTypeCompleted,
		schemas.ResponsesStreamResponseTypeIncomplete:
		streamResp.Type = AnthropicStreamEventTypeMessageStop
		// If a message_delta was already emitted from the upstream event, only emit message_stop
		// to avoid sending a duplicate message_delta to the client.
		if alreadyEmitted, ok := ctx.Value(schemas.BifrostContextKeyHasEmittedMessageDelta).(bool); ok && alreadyEmitted {
			return []*AnthropicStreamEvent{streamResp}
		}
		anthropicContentDeltaEvent := &AnthropicStreamEvent{
			Type: AnthropicStreamEventTypeMessageDelta,
			Delta: &AnthropicStreamDelta{
				StopReason:   schemas.Ptr(AnthropicStopReasonEndTurn),
				StopSequence: schemas.Ptr(""),
			},
		}
		// Convert usage from Bifrost to Anthropic
		if bifrostResp.Response != nil {
			anthropicContentDeltaEvent.Usage = ConvertBifrostUsageToAnthropicUsage(bifrostResp.Response.Usage)
			if bifrostResp.Response.StopReason != nil {
				reason, stopSequence := anthropicStopReasonWithSequence(ConvertBifrostFinishReasonToAnthropic(*bifrostResp.Response.StopReason), bifrostResp.Response.StopSequence)
				anthropicContentDeltaEvent.Delta = &AnthropicStreamDelta{
					StopReason:   schemas.Ptr(reason),
					StopSequence: stopSequence,
				}
			} else if reason := AnthropicStopReasonFromIncompleteDetails(bifrostResp.Response.IncompleteDetails); reason != "" {
				// A truncated turn carrying only incomplete_details must not report end_turn.
				anthropicContentDeltaEvent.Delta = &AnthropicStreamDelta{
					StopReason:   schemas.Ptr(reason),
					StopSequence: nil,
				}
			} else if getOrCreateAnthropicToResponsesStreamState(ctx).emittedToolUse {
				// OpenAI-shaped upstreams send no stop reason; a turn that handed the client
				// a tool_use (a function call or a client tool search) ends on tool_use, as
				// the non-streaming conversion infers.
				anthropicContentDeltaEvent.Delta.StopReason = schemas.Ptr(AnthropicStopReasonToolUse)
			}
			if sd := stopDetailsToAnthropic(bifrostResp.Response.StopDetails); sd != nil {
				if anthropicContentDeltaEvent.Delta == nil {
					anthropicContentDeltaEvent.Delta = &AnthropicStreamDelta{}
				}
				anthropicContentDeltaEvent.Delta.StopDetails = sd
			}
			// Re-emit the code-execution sandbox container on the message_delta.
			if bifrostResp.Response.Container != nil {
				if anthropicContentDeltaEvent.Delta == nil {
					anthropicContentDeltaEvent.Delta = &AnthropicStreamDelta{}
				}
				anthropicContentDeltaEvent.Delta.Container = &AnthropicResponseContainer{
					ID:        bifrostResp.Response.Container.ID,
					ExpiresAt: bifrostResp.Response.Container.ExpiresAt,
				}
			}
			if len(bifrostResp.Response.SafeguardResults) > 0 {
				if anthropicContentDeltaEvent.Delta == nil {
					anthropicContentDeltaEvent.Delta = &AnthropicStreamDelta{}
				}
				anthropicContentDeltaEvent.Delta.SafeguardResults = bifrostResp.Response.SafeguardResults
			}
		}
		return []*AnthropicStreamEvent{anthropicContentDeltaEvent, streamResp}

	case schemas.ResponsesStreamResponseTypeMCPCallArgumentsDelta:
		// MCP call arguments delta - convert to content_block_delta with input_json
		streamResp.Type = AnthropicStreamEventTypeContentBlockDelta
		streamResp.Index = getOrCreateAnthropicToResponsesStreamState(ctx).blockIndexFor(reverseStreamItemKey(bifrostResp))
		if bifrostResp.Delta != nil {
			streamResp.Delta = &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: bifrostResp.Delta,
			}
		} else if bifrostResp.Arguments != nil {
			// Handle cases where Arguments field is used instead of Delta
			streamResp.Delta = &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: bifrostResp.Arguments,
			}
		}

	case schemas.ResponsesStreamResponseTypeMCPCallCompleted:
		// MCP call completed - emit content_block_stop
		state := getOrCreateAnthropicToResponsesStreamState(ctx)
		key := reverseStreamItemKey(bifrostResp)
		state.clearEmittedTextProgress(key)
		streamResp.Type = AnthropicStreamEventTypeContentBlockStop
		streamResp.Index = state.blockIndexFor(key)

	case schemas.ResponsesStreamResponseTypeMCPCallFailed:
		// MCP call failed - emit error event
		getOrCreateAnthropicToResponsesStreamState(ctx).clearEmittedTextProgress(reverseStreamItemKey(bifrostResp))
		streamResp.Type = AnthropicStreamEventTypeError
		errorMsg := "MCP call failed"
		if bifrostResp.Message != nil {
			errorMsg = *bifrostResp.Message
		}
		streamResp.Error = &AnthropicStreamError{
			Type:    "error",
			Message: errorMsg,
		}

	case "message_delta":
		// Check if integration type in ctx is anthropic
		if ctx.Value(schemas.BifrostContextKeyIntegrationType) == "anthropic" {
			streamResp.Type = AnthropicStreamEventTypeMessageDelta

			// Convert usage from Bifrost format to Anthropic format using common converter
			if bifrostResp.Response != nil {
				streamResp.Usage = ConvertBifrostUsageToAnthropicUsage(bifrostResp.Response.Usage)
				// Report no prompt-side counter the upstream event behind this chunk
				// did not report. The neutral usage cannot tell an omitted counter
				// from a zero one, and `input_tokens: 0` on a terminal frame erases
				// the message_start figure in every accumulating client, while
				// Bifrost's own accumulated usage stays correct -- so the client's
				// final prompt count disagreed with the one Bifrost billed. A real
				// reported zero is still reported. See streamdeltausage.go.
				applyAnthropicStreamDeltaPromptUsage(ctx, bifrostResp.SequenceNumber, streamResp.Usage)
			}

			// Convert stop reason from Bifrost format to Anthropic format
			if bifrostResp.Response != nil && bifrostResp.Response.StopReason != nil {
				reason, stopSequence := anthropicStopReasonWithSequence(ConvertBifrostFinishReasonToAnthropic(*bifrostResp.Response.StopReason), bifrostResp.Response.StopSequence)
				streamResp.Delta = &AnthropicStreamDelta{
					StopReason:   schemas.Ptr(reason),
					StopSequence: stopSequence,
				}
			} else if bifrostResp.Delta != nil {
				// Handle text delta if present
				streamResp.Delta = &AnthropicStreamDelta{
					Type: AnthropicStreamDeltaTypeText,
					Text: bifrostResp.Delta,
				}
			}
			if bifrostResp.Response != nil {
				if sd := stopDetailsToAnthropic(bifrostResp.Response.StopDetails); sd != nil {
					if streamResp.Delta == nil {
						streamResp.Delta = &AnthropicStreamDelta{}
					}
					streamResp.Delta.StopDetails = sd
				}
			}

			// Re-emit the code-execution sandbox container on message_delta (read
			// straight off the event — Anthropic delivers it here natively).
			if bifrostResp.Response != nil && bifrostResp.Response.Container != nil {
				if streamResp.Delta == nil {
					streamResp.Delta = &AnthropicStreamDelta{}
				}
				streamResp.Delta.Container = &AnthropicResponseContainer{
					ID:        bifrostResp.Response.Container.ID,
					ExpiresAt: bifrostResp.Response.Container.ExpiresAt,
				}
			}
			if bifrostResp.Response != nil && len(bifrostResp.Response.SafeguardResults) > 0 {
				if streamResp.Delta == nil {
					streamResp.Delta = &AnthropicStreamDelta{}
				}
				streamResp.Delta.SafeguardResults = bifrostResp.Response.SafeguardResults
			}

			// A `message_delta` ALWAYS carries a delta object WITH the two
			// message-level stop fields: the event declares `stop_reason` and
			// `stop_sequence` as required-and-nullable and the supported clients
			// read `event.delta.stop_reason` unguarded. An ABSENT object throws
			// there and aborts the stream; an object that merely omits the key
			// reads as `undefined` and is ASSIGNED: that read is unconditional on
			// every message_delta, so the LAST one decides the turn's stop state
			// and an earlier frame's reported reason does not survive a later
			// omission. Both are required-field omissions, measured, and only the
			// first is the exception. An upstream reporting its running usage on several
			// message_delta frames sets no stop reason on the non-final ones, so
			// every branch above left Delta nil and `delta,omitempty` dropped the
			// key: a correctly relayed, correctly billed turn a supported client
			// could not consume. This reports the stop state the upstream actually
			// reported -- a null stop_reason, never a fabricated end_turn. See
			// streamdeltaframe.go.
			//
			// The null is set on an object the branches above ALREADY built, not
			// only on one supplied here: `stop_details`, `container` and a text
			// delta each allocate one, so such a frame with no stop reason rendered
			// without `stop_reason` -- the same omission. An empty reason renders
			// as JSON null (AnthropicStopReason.MarshalJSON) and only frames that
			// set it pay for that, so content_block_delta keeps stock encoding and
			// a terminal frame with its own reason is byte-unchanged.
			if streamResp.Delta == nil {
				streamResp.Delta = &AnthropicStreamDelta{}
			}
			if streamResp.Delta.StopReason == nil {
				streamResp.Delta.StopReason = new(AnthropicStopReason(""))
			}
		}

	// response.failed is terminal as well, and Anthropic spells a failed turn as an
	// error event rather than message_stop. Dropping it stalls the client silently.
	case schemas.ResponsesStreamResponseTypeError,
		schemas.ResponsesStreamResponseTypeFailed:
		streamResp.Type = AnthropicStreamEventTypeError
		message := ""
		if bifrostResp.Message != nil {
			message = *bifrostResp.Message
		} else if bifrostResp.Response != nil && bifrostResp.Response.Error != nil {
			message = bifrostResp.Response.Error.Message
		}
		if message != "" {
			streamResp.Error = &AnthropicStreamError{
				Type:    "error",
				Message: message,
			}
		}

	default:
		// Unknown event type, return empty
		return nil
	}

	return []*AnthropicStreamEvent{streamResp}
}

// ToBifrostResponsesRequest converts an Anthropic message request to Bifrost format
func (req *AnthropicMessageRequest) ToBifrostResponsesRequest(ctx *schemas.BifrostContext) *schemas.BifrostResponsesRequest {
	provider, model := schemas.ParseModelString(req.Model, "")

	bifrostReq := &schemas.BifrostResponsesRequest{
		Provider:  provider,
		Model:     model,
		Fallbacks: schemas.ParseFallbacks(req.bifrostFallbackModels()),
	}

	// Convert basic parameters
	params := &schemas.ResponsesParameters{
		ExtraParams: make(map[string]interface{}),
	}
	if ctx != nil && ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
		maps.Copy(params.ExtraParams, req.ExtraParams)
	}

	// Anthropic native server-side fallback ("fallbacks" objects) is forwarded to
	// the provider verbatim, distinct from Bifrost cross-provider fallback above.
	// The bare-string preset (fallbacks:"default", Opus 5 default routing) is
	// forwarded the same way so the rebuild re-adds it and injects the -2026-07-01
	// beta header; without this the preset is lost and Anthropic 400s the array-only
	// wire form.
	if native := req.nativeFallbacks(); len(native) > 0 {
		params.ExtraParams["fallbacks"] = native
	} else if req.Fallbacks != nil && req.Fallbacks.Preset != "" {
		params.ExtraParams["fallbacks"] = req.Fallbacks.Preset
	}

	// Fallback credit token — carried verbatim so the retry can redeem it.
	if req.FallbackCreditToken != nil {
		params.ExtraParams["fallback_credit_token"] = *req.FallbackCreditToken
	}

	if req.MaxTokens > 0 {
		params.MaxOutputTokens = &req.MaxTokens
	}
	if req.Temperature != nil {
		params.Temperature = req.Temperature
	}
	if req.TopP != nil {
		params.TopP = req.TopP
	}
	if req.Metadata != nil && req.Metadata.UserID != nil {
		params.User = req.Metadata.UserID
		key := strings.TrimSpace(*req.Metadata.UserID)
		if key != "" {
			if len(key) > 64 {
				sum := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
				key = sum
			}
			params.PromptCacheKey = &key
		}
	}
	if req.ContextManagement != nil {
		params.ExtraParams["context_management"] = req.ContextManagement
	}
	if req.InferenceGeo != nil {
		params.ExtraParams["inference_geo"] = *req.InferenceGeo
	}
	if req.CacheControl != nil {
		params.ExtraParams["cache_control"] = req.CacheControl
	}
	if req.Diagnostics != nil {
		params.ExtraParams["diagnostics"] = req.Diagnostics
	}
	// Safeguards (Claude Code auto-mode classifier) — carried opaque so the
	// Anthropic egress can restore it; stripped fail-closed for other providers.
	if len(req.Safeguards) > 0 {
		params.ExtraParams["safeguards"] = req.Safeguards
	}
	if req.Container != nil {
		params.ExtraParams["container"] = req.Container
	}
	if req.TopK != nil {
		params.ExtraParams["top_k"] = *req.TopK
	}
	if req.Speed != nil {
		params.ExtraParams["speed"] = *req.Speed
	}
	if req.StopSequences != nil {
		params.ExtraParams["stop"] = req.StopSequences
	}
	if req.OutputFormat != nil {
		params.Text = convertAnthropicOutputFormatToResponsesTextConfig(req.OutputFormat)
	} else if req.OutputConfig != nil && req.OutputConfig.Format != nil {
		// GA structured outputs - OutputConfig.Format has same structure as OutputFormat
		params.Text = convertAnthropicOutputFormatToResponsesTextConfig(req.OutputConfig.Format)
	}
	if req.OutputConfig != nil && req.OutputConfig.TaskBudget != nil {
		params.ExtraParams["task_budget"] = req.OutputConfig.TaskBudget
	}
	// output_config.effort is independent of thinking. Anthropic's effort docs are
	// explicit -- "It doesn't require thinking to be enabled" and "Effort works with
	// or without thinking" -- and effort "affects all tokens in the response",
	// including text and tool calls, so it stays meaningful even with thinking off.
	// Record it before the thinking branch below, which can only express it as part
	// of a reasoning configuration.
	if req.OutputConfig != nil && req.OutputConfig.Effort != nil {
		setAnthropicNativeEffort(ctx, *req.OutputConfig.Effort, req.Thinking == nil)
	}
	if req.Thinking != nil {
		if req.Thinking.Type == "enabled" || req.Thinking.Type == "adaptive" {
			var summary *string
			if summaryValue, ok := schemas.SafeExtractStringPointer(req.ExtraParams["reasoning_summary"]); ok {
				summary = summaryValue
			}
			// check if user agent in ctx is claude-cli
			if ctx != nil {
				if IsClaudeCodeRequest(ctx) {
					summary = schemas.Ptr("detailed")
				}
			}
			// If the request was sent with display:"omitted"
			if req.Thinking.Display != nil && *req.Thinking.Display == "omitted" {
				summary = schemas.Ptr("none")
			}
			if req.OutputConfig != nil && req.OutputConfig.Effort != nil {
				// Native effort present — map to Bifrost enum (e.g., "max" → "high")
				params.Reasoning = &schemas.ResponsesParametersReasoning{
					Effort:    schemas.Ptr(*req.OutputConfig.Effort),
					MaxTokens: req.Thinking.BudgetTokens,
					Summary:   summary,
				}
			} else if req.Thinking.BudgetTokens != nil {
				// Fallback: convert budget_tokens to effort
				params.Reasoning = &schemas.ResponsesParametersReasoning{
					Effort:    schemas.Ptr(providerUtils.GetReasoningEffortFromBudgetTokens(*req.Thinking.BudgetTokens, MinimumReasoningMaxTokens, providerUtils.GetMaxOutputTokensOrDefault(provider, model, AnthropicDefaultMaxTokens))),
					MaxTokens: req.Thinking.BudgetTokens,
					Summary:   summary,
				}
			} else {
				// Adaptive with no explicit effort — default to "high"
				params.Reasoning = &schemas.ResponsesParametersReasoning{
					Effort:  schemas.Ptr("high"),
					Summary: summary,
				}
			}
			params.Reasoning.BlockBinding = neutralThinkingBlockBinding(req.Thinking.BlockBinding)
		} else if req.Thinking.Type == "between_tools" {
			params.Reasoning = &schemas.ResponsesParametersReasoning{
				Type: schemas.Ptr("between_tools"),
			}
			if req.OutputConfig != nil && req.OutputConfig.Effort != nil {
				params.Reasoning.Effort = schemas.Ptr(*req.OutputConfig.Effort)
			}
		} else {
			params.Reasoning = &schemas.ResponsesParametersReasoning{
				Effort: schemas.Ptr("none"),
			}
		}
	} else if req.OutputConfig != nil && req.OutputConfig.Effort != nil {
		// Effort with no thinking parameter. The neutral request carries the effort
		// so non-Anthropic providers still honour it (they have no equivalent of the
		// "omitted" state and treat an effort as reasoning-on); the Anthropic egress
		// reads the recorded native intent instead and leaves thinking untouched.
		params.Reasoning = &schemas.ResponsesParametersReasoning{
			Effort: schemas.Ptr(*req.OutputConfig.Effort),
		}
	}
	// Record the caller's own reasoning surface, so the Anthropic egress can
	// rebuild it verbatim instead of collapsing thinking into "disabled" or
	// rewriting it to adaptive. Recorded for EVERY native
	// Anthropic Messages request: the witness's presence is also what
	// distinguishes this ingress from an OpenAI-shaped one at egress.
	//
	// It runs AFTER the thinking branch above, not before it, because the
	// witness carries the reasoning projection that branch produces as well as
	// the caller's own surface. That projection is what lets the egress tell a
	// parameter a later layer dropped from one it deliberately changed; taken
	// any earlier it would not exist yet.
	setAnthropicNativeRequestSurface(ctx, req, params.Reasoning)
	if include, ok := schemas.SafeExtractStringSlice(req.ExtraParams["include"]); ok {
		params.Include = include
	}
	// Lift the mixed server/client tool opt-in onto the typed parameter: the
	// Gemini declaration-drop gate reads Params.IncludeServerSideToolInvocations,
	// so leaving it in ExtraParams silently drops function tools when a request
	// combines them with a server-side tool (issue #5679). Unregistered fields
	// are captured as json.RawMessage holding the bare true/false token, so a
	// string comparison is enough.
	if raw, exists := req.ExtraParams["include_server_side_tool_invocations"]; exists {
		switch v := raw.(type) {
		case bool:
			params.IncludeServerSideToolInvocations = schemas.Ptr(v)
		case json.RawMessage:
			switch strings.TrimSpace(string(v)) {
			case "true":
				params.IncludeServerSideToolInvocations = schemas.Ptr(true)
			case "false":
				params.IncludeServerSideToolInvocations = schemas.Ptr(false)
			}
		}
	}
	if req.ServiceTier != nil {
		mapped := MapAnthropicRequestServiceTierToBifrost(*req.ServiceTier)
		params.ServiceTier = &mapped
	}

	// Add truncation parameter if computer tool is being used
	if provider == schemas.OpenAI && req.Tools != nil {
		for _, tool := range req.Tools {
			if tool.Type == nil {
				continue
			}
			switch *tool.Type {
			case AnthropicToolTypeComputer20250124, AnthropicToolTypeComputer20251124:
				params.Truncation = schemas.Ptr("auto")
			case AnthropicToolTypeWebSearch20250305, AnthropicToolTypeWebSearch20260209:
				params.Include = []string{"web_search_call.action.sources"}
			}
		}
	}

	bifrostReq.Params = params

	// Convert messages directly to ChatMessage format
	var bifrostMessages []schemas.ResponsesMessage

	// Convert regular messages using the new conversion method
	// A bare Claude id converts before governance picks a provider, so it may still be routed
	// to Bedrock; keep signed thinking blocks where the client sent them for every Claude id.
	convertedMessages := convertAnthropicMessagesToBifrostMessages(ctx, req.Messages, req.System, false, provider == schemas.Bedrock, schemas.IsAnthropicModel(model))
	bifrostMessages = append(bifrostMessages, convertedMessages...)

	// Convert tools if present
	if req.Tools != nil {
		var bifrostTools []schemas.ResponsesTool
		for _, tool := range req.Tools {
			bifrostTool := convertAnthropicToolToBifrost(&tool)
			if bifrostTool != nil {
				applyAnthropicToolFlagsToResponsesTool(&tool, bifrostTool)
				bifrostTools = append(bifrostTools, *bifrostTool)
			}
		}
		if len(bifrostTools) > 0 {
			bifrostReq.Params.Tools = bifrostTools
		}
	}

	if req.MCPServers != nil {
		// Build a map of mcp_toolset entries from tools[] keyed by mcp_server_name.
		// Stores the full *AnthropicTool (not just *AnthropicMCPToolsetTool) so
		// top-level Anthropic tool flags (DeferLoading, AllowedCallers,
		// InputExamples, EagerInputStreaming) survive the mcp_servers merge path —
		// without this, mcp_toolset tools bypass applyAnthropicToolFlagsToResponsesTool
		// because convertAnthropicToolToBifrost skips them.
		toolsetByServer := make(map[string]*AnthropicTool)
		if req.Tools != nil {
			for i := range req.Tools {
				if req.Tools[i].MCPToolset != nil {
					toolsetByServer[req.Tools[i].MCPToolset.MCPServerName] = &req.Tools[i]
				}
			}
		}

		var bifrostMCPTools []schemas.ResponsesTool
		for _, mcpServer := range req.MCPServers {
			bifrostMCPTool := convertAnthropicMCPServerV2ToBifrostTool(&mcpServer)
			if bifrostMCPTool != nil {
				// Merge mcp_toolset configs (allowed tools) + Anthropic tool flags if present
				if toolWithFlags, ok := toolsetByServer[mcpServer.Name]; ok {
					applyMCPToolsetConfigToBifrostTool(bifrostMCPTool, toolWithFlags.MCPToolset)
					applyAnthropicToolFlagsToResponsesTool(toolWithFlags, bifrostMCPTool)
				}
				bifrostMCPTools = append(bifrostMCPTools, *bifrostMCPTool)
			}
		}
		if len(bifrostMCPTools) > 0 {
			bifrostReq.Params.Tools = append(bifrostReq.Params.Tools, bifrostMCPTools...)
		}
	}

	// Convert tool choice if present
	if req.ToolChoice != nil {
		bifrostToolChoice := convertAnthropicToolChoiceToBifrost(req.ToolChoice)
		if bifrostToolChoice != nil {
			bifrostReq.Params.ToolChoice = bifrostToolChoice
		}
		if req.ToolChoice.DisableParallelToolUse != nil {
			bifrostReq.Params.ParallelToolCalls = new(!*req.ToolChoice.DisableParallelToolUse)
		}
	}

	// Set the converted messages
	if len(bifrostMessages) > 0 {
		bifrostReq.Input = bifrostMessages
	}

	if bifrostReq.Params != nil {
		setAnthropicClientToolSearch(ctx, schemas.ClientToolSearchFunctionName(bifrostReq.Params.Tools, bifrostReq.Input))
	}

	return bifrostReq
}

// ToAnthropicResponsesRequest converts a BifrostRequest with Responses structure back to AnthropicMessageRequest
func ToAnthropicResponsesRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest) (*AnthropicMessageRequest, error) {
	return toAnthropicResponsesRequest(ctx, bifrostReq, false)
}

// toAnthropicResponsesRequest is ToAnthropicResponsesRequest; nativeStructuredOutput sends text.format
// as output_config.format on hosts that otherwise get the synthetic tool.
func toAnthropicResponsesRequest(ctx *schemas.BifrostContext, bifrostReq *schemas.BifrostResponsesRequest, nativeStructuredOutput bool) (*AnthropicMessageRequest, error) {
	if bifrostReq == nil {
		return nil, fmt.Errorf("bifrost request is nil")
	}

	// capModel is the canonical model string used only for capability/version
	// lookups; the wire Model below stays exactly as the caller sent it.
	capModel := schemas.ResolveCanonicalModel(ctx, bifrostReq.Model)
	// A custom provider resolves to the built-in provider it wraps, so its datasheet row
	// applies here as it already does in the request builder's re-strip.
	caps := schemas.ResolveModelCaps(schemas.ResolveBaseProvider(ctx, bifrostReq.Provider), capModel)
	var requestTools []schemas.ResponsesTool
	if bifrostReq.Params != nil {
		requestTools = bifrostReq.Params.Tools
	}
	input, err := prepareInlineToolDefinitions(bifrostReq.Input, requestTools, caps, bifrostReq.Provider)
	if err != nil {
		return nil, err
	}
	// A client-run tool_search, declared in tools or added by a tool_addition block, goes
	// upstream as a function; see clienttoolsearch.go.
	tools := requestTools
	var inlineSearch *schemas.ResponsesTool
	var searchName string
	// A context reused from an earlier request must not restore by that request's name.
	if ctx != nil && ctx.Value(anthropicEgressClientToolSearchKey) != nil {
		ctx.ClearValue(anthropicEgressClientToolSearchKey)
	}
	if declared := hasClientToolSearchTool(requestTools); declared || inlineClientToolSearch(input) != nil {
		if !declared {
			inlineSearch = inlineClientToolSearch(input)
		}
		searchName = clientToolSearchName(requestTools, input)
		if ctx != nil {
			ctx.SetValue(anthropicEgressClientToolSearchKey, searchName)
		}
		tools, input = lowerClientToolSearch(requestTools, input, searchName)
		input = rewriteClientToolSearchHistory(input, searchName, bifrostReq.NamespaceToolAliases)
	}
	input = providerUtils.ResponsesBreakpointsAsCacheControl(input, bifrostReq.Params, AnthropicMaxCacheBreakpoints)
	// Fable 5.1+ rejects tool_choice "any"/"tool" outright, so every forced
	// choice below — the caller's and the synthetic structured-output pin — is
	// dropped and the model answers under the default "auto".
	forcedToolChoiceSupported := caps.SupportsForcedToolChoice(schemas.DefaultSupportsForcedToolChoice(capModel))

	anthropicReq := &AnthropicMessageRequest{
		Model:     bifrostReq.Model,
		MaxTokens: providerUtils.GetMaxOutputTokensOrDefault(bifrostReq.Provider, capModel, AnthropicDefaultMaxTokens),
	}

	// Convert basic parameters
	if bifrostReq.Params != nil {
		if bifrostReq.Params.MaxOutputTokens != nil {
			anthropicReq.MaxTokens = clampToModelOutputCeiling(caps, *bifrostReq.Params.MaxOutputTokens)
		}
		// Opus 4.7+ and the Fable/Mythos family reject temperature, top_p, and
		// top_k with a 400 error.
		if !caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
			// Anthropic doesn't allow both temperature and top_p to be specified.
			// If both are present, prefer temperature (more commonly used).
			if bifrostReq.Params.Temperature != nil {
				anthropicReq.Temperature = bifrostReq.Params.Temperature
			} else if bifrostReq.Params.TopP != nil {
				anthropicReq.TopP = bifrostReq.Params.TopP
			}
		}
		if bifrostReq.Params.User != nil {
			anthropicReq.Metadata = &AnthropicMetaData{
				UserID: bifrostReq.Params.User,
			}
		}
		if bifrostReq.Params.Text != nil {
			synthetic := ProviderRequiresSyntheticStructuredOutput(bifrostReq.Provider)
			// Citations cannot be used together with Structured Outputs in anthropic.
			hasCitationsEnabled := !synthetic && responsesInputHasCitations(bifrostReq.Input)
			native := nativeStructuredOutput && useNativeStructuredOutput(ctx, caps, capModel)
			// Vertex, Bedrock Mantle, and Azure don't accept native structured outputs
			// (output_config.format) unless the key opts in, so convert to a tool instead.
			if synthetic && !native {
				if bifrostReq.Params.Text.Format != nil {
					responseFormatTool, err := convertResponsesTextFormatToTool(ctx, bifrostReq.Params.Text)
					if err != nil {
						return nil, err
					}
					if responseFormatTool != nil {
						if anthropicReq.Tools == nil {
							anthropicReq.Tools = []AnthropicTool{}
						}
						anthropicReq.Tools = append(anthropicReq.Tools, *responseFormatTool)
						thinkingEnabled := bifrostReq.Params.Reasoning != nil &&
							(bifrostReq.Params.Reasoning.MaxTokens != nil ||
								(bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none"))
						if !thinkingEnabled && forcedToolChoiceSupported {
							anthropicReq.ToolChoice = &AnthropicToolChoice{
								Type: "tool",
								Name: responseFormatTool.Name,
							}
						}
					}
				}
			} else if !hasCitationsEnabled {
				// Use GA structured outputs (output_config.format) instead of beta (output_format)
				outputFormat := convertResponsesTextConfigToAnthropicOutputFormat(bifrostReq.Params.Text)
				if outputFormat != nil {
					anthropicReq.OutputConfig = &AnthropicOutputConfig{
						Format: outputFormat,
					}
				}
			}
		}
		if bifrostReq.Params.Reasoning != nil {
			if bifrostReq.Params.Reasoning.Type != nil && *bifrostReq.Params.Reasoning.Type == "between_tools" &&
				schemas.IsAnthropicModelFamily(ctx, bifrostReq.Model) {
				// A thinking type, independent of effort: the caller's effort is forwarded as-is.
				anthropicReq.Thinking = BetweenToolsThinking(caps, bifrostReq.Params.Reasoning.Effort)
				if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" &&
					caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
					setEffortOnOutputConfig(anthropicReq, MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort))
				}
			} else if bifrostReq.Params.Reasoning.MaxTokens != nil {
				if caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
					// Opus 4.7+ and Fable/Mythos: budget_tokens removed; adaptive thinking is the only thinking-on mode.
					anthropicReq.Thinking = &AnthropicThinking{Type: "adaptive"}
					// Preserve a co-present effort — these models support
					// output_config.effort, and the budget is otherwise dropped.
					if bifrostReq.Params.Reasoning.Effort != nil && *bifrostReq.Params.Reasoning.Effort != "none" {
						setEffortOnOutputConfig(anthropicReq, MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort))
					}
				} else {
					budgetTokens := *bifrostReq.Params.Reasoning.MaxTokens
					if *bifrostReq.Params.Reasoning.MaxTokens == -1 {
						// anthropic does not support dynamic reasoning budget like gemini
						// setting it to default max tokens
						budgetTokens = MinimumReasoningMaxTokens
					}
					if budgetTokens < MinimumReasoningMaxTokens {
						return nil, fmt.Errorf("reasoning.max_tokens must be >= %d for anthropic: %w", MinimumReasoningMaxTokens, ErrReasoningMaxTokensTooLow)
					}
					// The output clamp can leave the caller's budget at or above max_tokens; refit it below.
					if requested := bifrostReq.Params.MaxOutputTokens; requested != nil && *requested > anthropicReq.MaxTokens {
						if fitted, ok := fitThinkingBudget(&budgetTokens, bifrostReq.Params.Reasoning.Effort, anthropicReq.MaxTokens); ok {
							budgetTokens = fitted
						}
					}
					anthropicReq.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: schemas.Ptr(budgetTokens),
					}
				}
			} else if native, ok := anthropicNativeEffortFrom(ctx); ok && native.ThinkingOmitted {
				// The caller sent output_config.effort and no thinking parameter.
				// Forward exactly that: the effort alone, with thinking left absent so
				// the model applies its own default. Synthesizing thinking here would
				// turn it on against the caller's request on every model that defaults
				// it off (Opus 4.6/4.7/4.8, Sonnet 4.6).
				if caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
					setEffortOnOutputConfig(anthropicReq, MapBifrostEffortToAnthropic(native.Effort))
				}
			} else {
				if bifrostReq.Params.Reasoning.Effort != nil {
					if *bifrostReq.Params.Reasoning.Effort != "none" {
						effort := MapBifrostEffortToAnthropic(*bifrostReq.Params.Reasoning.Effort)

						if caps.SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(caps.Model())) {
							// Opus 4.6+ and Opus 4.7+: adaptive thinking + native effort
							anthropicReq.Thinking = &AnthropicThinking{Type: "adaptive"}
							setEffortOnOutputConfig(anthropicReq, effort)
						} else if SupportsNativeEffort(caps) {
							// Opus 4.5: native effort + budget_tokens thinking
							setEffortOnOutputConfig(anthropicReq, effort)
							budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(effort, MinimumReasoningMaxTokens, anthropicReq.MaxTokens)
							if err != nil {
								return nil, fmt.Errorf("%w: %w", ErrReasoningMaxTokensTooLow, err)
							}
							anthropicReq.Thinking = &AnthropicThinking{
								Type:         "enabled",
								BudgetTokens: schemas.Ptr(budgetTokens),
							}
						} else {
							// Older models: budget_tokens only
							budgetTokens, err := providerUtils.GetBudgetTokensFromReasoningEffort(effort, MinimumReasoningMaxTokens, anthropicReq.MaxTokens)
							if err != nil {
								return nil, fmt.Errorf("%w: %w", ErrReasoningMaxTokensTooLow, err)
							}
							anthropicReq.Thinking = &AnthropicThinking{
								Type:         "enabled",
								BudgetTokens: schemas.Ptr(budgetTokens),
							}
						}
					} else {
						if caps.CanDisableReasoning(DefaultCanDisableReasoning(capModel)) {
							// Fable/Mythos reject thinking:{type:"disabled"} with a 400 —
							// adaptive thinking is always on and cannot be disabled. Omit
							// the thinking param entirely for that family; all other
							// models take the explicit disabled path.
							anthropicReq.Thinking = &AnthropicThinking{
								Type: "disabled",
							}
						}
						// Thinking off does not mean effort off: effort "affects all
						// tokens in the response", tool calls and text included, and
						// Opus 5 accepts thinking:{disabled} at effort high or below.
						// The neutral params collapsed the caller's effort into "none"
						// to signal reasoning-off, so restore it from what they sent.
						if native, ok := anthropicNativeEffortFrom(ctx); ok && native.Effort != "" &&
							caps.SupportsNativeEffort(DefaultSupportsNativeEffort(caps.Model())) {
							setEffortOnOutputConfig(anthropicReq, MapBifrostEffortToAnthropic(native.Effort))
						}
					}
				}
			}
			// between_tools takes no display field.
			if anthropicReq.Thinking != nil && anthropicReq.Thinking.Type != "disabled" && anthropicReq.Thinking.Type != "between_tools" {
				if bifrostReq.Params.Reasoning != nil &&
					bifrostReq.Params.Reasoning.Summary != nil {
					if *bifrostReq.Params.Reasoning.Summary == "none" {
						anthropicReq.Thinking.Display = schemas.Ptr("omitted")
					} else {
						anthropicReq.Thinking.Display = schemas.Ptr("summarized")
					}
				} else if caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
					anthropicReq.Thinking.Display = schemas.Ptr("summarized")
				}
			}
		}
		// Convert service tier
		if bifrostReq.Params.ServiceTier != nil {
			mapped := MapBifrostServiceTierToAnthropicRequest(*bifrostReq.Params.ServiceTier)
			anthropicReq.ServiceTier = &mapped
		}

		if bifrostReq.Params.ExtraParams != nil {
			anthropicReq.ExtraParams = make(map[string]any, len(bifrostReq.Params.ExtraParams))
			maps.Copy(anthropicReq.ExtraParams, bifrostReq.Params.ExtraParams)
			if cacheControlRaw, exists := anthropicReq.ExtraParams["cache_control"]; exists {
				parsed := false
				switch v := cacheControlRaw.(type) {
				case *schemas.CacheControl:
					anthropicReq.CacheControl = v
					parsed = true
				case schemas.CacheControl:
					anthropicReq.CacheControl = &v
					parsed = true
				default:
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						var cc schemas.CacheControl
						if sonic.Unmarshal(data, &cc) == nil {
							anthropicReq.CacheControl = &cc
							parsed = true
						}
					}
				}
				if parsed {
					delete(anthropicReq.ExtraParams, "cache_control")
				}
			}
			if diagnosticsRaw, exists := anthropicReq.ExtraParams["diagnostics"]; exists {
				parsed := false
				switch v := diagnosticsRaw.(type) {
				case *AnthropicDiagnostics:
					anthropicReq.Diagnostics = v
					parsed = true
				case AnthropicDiagnostics:
					anthropicReq.Diagnostics = &v
					parsed = true
				default:
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						var d AnthropicDiagnostics
						if sonic.Unmarshal(data, &d) == nil {
							anthropicReq.Diagnostics = &d
							parsed = true
						}
					}
				}
				if parsed {
					delete(anthropicReq.ExtraParams, "diagnostics")
				}
			}
			if safeguardsRaw, exists := anthropicReq.ExtraParams["safeguards"]; exists {
				// Always consume the provider-specific key; restore the opaque payload
				// onto the typed field so the strip gate can apply per-provider support.
				delete(anthropicReq.ExtraParams, "safeguards")
				switch v := safeguardsRaw.(type) {
				case json.RawMessage:
					anthropicReq.Safeguards = v
				case []byte:
					anthropicReq.Safeguards = json.RawMessage(v)
				default:
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						anthropicReq.Safeguards = json.RawMessage(data)
					}
				}
			}
			if containerRaw, exists := anthropicReq.ExtraParams["container"]; exists {
				parsed := false
				switch v := containerRaw.(type) {
				case *AnthropicContainer:
					anthropicReq.Container = v
					parsed = true
				case AnthropicContainer:
					anthropicReq.Container = &v
					parsed = true
				default:
					// Raw forms from other surfaces: a bare string id or an
					// object map both decode via the AnthropicContainer union.
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						var c AnthropicContainer
						if sonic.Unmarshal(data, &c) == nil {
							anthropicReq.Container = &c
							parsed = true
						}
					}
				}
				if parsed {
					delete(anthropicReq.ExtraParams, "container")
				}
			}
			topK, ok := schemas.SafeExtractIntPointer(bifrostReq.Params.ExtraParams["top_k"])
			if ok {
				delete(anthropicReq.ExtraParams, "top_k")
				if !caps.AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(caps.Model())) {
					anthropicReq.TopK = topK
				}
			}
			if speed, ok := schemas.SafeExtractStringPointer(bifrostReq.Params.ExtraParams["speed"]); ok {
				delete(anthropicReq.ExtraParams, "speed")
				if caps.SupportsFastMode(DefaultSupportsFastMode(schemas.ResolveBaseProvider(ctx, bifrostReq.Provider), capModel)) {
					anthropicReq.Speed = speed
				}
			}
			if stop, ok := schemas.SafeExtractStringSlice(bifrostReq.Params.ExtraParams["stop"]); ok {
				delete(anthropicReq.ExtraParams, "stop")
				anthropicReq.StopSequences = stop
			}
			if inferenceGeo, ok := schemas.SafeExtractStringPointer(bifrostReq.Params.ExtraParams["inference_geo"]); ok {
				delete(anthropicReq.ExtraParams, "inference_geo")
				anthropicReq.InferenceGeo = inferenceGeo
			}
			if tbVal, exists := bifrostReq.Params.ExtraParams["task_budget"]; exists {
				// Always consume provider-specific key from passthrough extras.
				delete(anthropicReq.ExtraParams, "task_budget")
				var taskBudget *AnthropicTaskBudget
				switch v := tbVal.(type) {
				case *AnthropicTaskBudget:
					taskBudget = v
				case AnthropicTaskBudget:
					taskBudget = &v
				default:
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						var tb AnthropicTaskBudget
						if sonic.Unmarshal(data, &tb) == nil {
							taskBudget = &tb
						}
					}
				}
				if taskBudget == nil {
					return nil, fmt.Errorf("invalid task_budget format for anthropic")
				}
				if anthropicReq.OutputConfig == nil {
					anthropicReq.OutputConfig = &AnthropicOutputConfig{}
				}
				anthropicReq.OutputConfig.TaskBudget = taskBudget
			}
			// Anthropic native server-side fallback: rebuild the typed field so it
			// marshals as native "fallbacks" objects and drives beta-header injection.
			if fbVal, exists := bifrostReq.Params.ExtraParams["fallbacks"]; exists {
				delete(anthropicReq.ExtraParams, "fallbacks")
				var natives []AnthropicNativeFallback
				switch v := fbVal.(type) {
				case string:
					// fallbacks:"default" (Opus 5 default fallback routing) — promote onto
					// the typed field so it marshals natively and drives the -07-01 header.
					anthropicReq.Fallbacks = &AnthropicFallbacks{Preset: v}
				case []AnthropicNativeFallback:
					natives = v
				default:
					if data, err := providerUtils.MarshalSorted(v); err == nil {
						_ = sonic.Unmarshal(data, &natives)
					}
				}
				if len(natives) > 0 {
					entries := make([]AnthropicFallbackEntry, len(natives))
					for i := range natives {
						n := natives[i]
						entries[i] = AnthropicFallbackEntry{Native: &n}
					}
					anthropicReq.Fallbacks = &AnthropicFallbacks{Entries: entries}
				}
			}
			// Fallback credit token: promote onto the typed field so it marshals
			// top-level and drives beta-header injection.
			if tokenVal, exists := bifrostReq.Params.ExtraParams["fallback_credit_token"]; exists {
				delete(anthropicReq.ExtraParams, "fallback_credit_token")
				if token, ok := tokenVal.(string); ok && token != "" {
					anthropicReq.FallbackCreditToken = &token
				}
			}
		}

		extraContextManagement := bifrostReq.Params.ExtraParams["context_management"]
		delete(anthropicReq.ExtraParams, "context_management")

		if features, ok := ProviderFeatures[bifrostReq.Provider]; !ok || features.ContextManagementField {
			if len(bifrostReq.Params.ContextManagement) > 0 {
				var cm ContextManagement
				if err := sonic.Unmarshal(bifrostReq.Params.ContextManagement, &cm); err == nil {
					anthropicReq.ContextManagement = &cm
				}
			}
			// Use the captured extra only when the neutral field didn't already
			// produce a typed value.
			if anthropicReq.ContextManagement == nil && extraContextManagement != nil {
				if cm, ok := extraContextManagement.(*ContextManagement); ok && cm != nil {
					anthropicReq.ContextManagement = cm
				} else if data, err := providerUtils.MarshalSorted(extraContextManagement); err == nil {
					var cm ContextManagement
					if sonic.Unmarshal(data, &cm) == nil {
						anthropicReq.ContextManagement = &cm
					}
				}
			}
		}

		// Convert tools
		if bifrostReq.Params.Tools != nil {
			anthropicTools, mcpServers, err := convertBifrostToolsToAnthropic(caps, tools, bifrostReq.Provider)
			if err != nil {
				return nil, err
			}
			if len(anthropicTools) > 0 {
				if anthropicReq.Tools == nil {
					anthropicReq.Tools = anthropicTools
				} else {
					anthropicReq.Tools = append(anthropicReq.Tools, anthropicTools...)
				}
			}
			if len(mcpServers) > 0 {
				anthropicReq.MCPServers = mcpServers
			}
		}

		forcedToolChoiceRejected := !forcedToolChoiceSupported && bifrostReq.Params.ToolChoice.IsForced()

		// Convert tool choice. allowed_tools narrows the declarations even when the model rejects a
		// forced choice; only a forced choice itself is then dropped.
		if bifrostReq.Params.ToolChoice != nil {
			anthropicToolChoice := convertResponsesToolChoiceToAnthropic(bifrostReq.Params.ToolChoice)
			if choice := bifrostReq.Params.ToolChoice.ResponsesToolChoiceStruct; anthropicToolChoice != nil && choice != nil &&
				choice.Type == schemas.ResponsesToolChoiceTypeAllowedTools {
				// Function/custom selectors narrow by name; any other selector (mcp, image_generation)
				// permits a server tool, which is never filtered, so it rules out "none".
				named := make([]schemas.ChatToolChoiceAllowedToolsTool, 0, len(choice.Tools))
				otherSelected := false
				for _, allowedTool := range choice.Tools {
					switch allowedTool.Type {
					case "", string(schemas.ResponsesToolTypeFunction), string(schemas.ResponsesToolTypeCustom):
						if allowedTool.Name != nil && *allowedTool.Name != "" {
							named = append(named, schemas.ChatToolChoiceAllowedToolsTool{Type: allowedTool.Type, Function: schemas.ChatToolChoiceFunction{Name: *allowedTool.Name}})
						}
					default:
						otherSelected = true
					}
				}
				if len(named) > 0 || otherSelected {
					// The synthetic structured-output tool is the gateway's, not the caller's to exclude.
					if structuredOutputTool, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok && structuredOutputTool != "" {
						named = append(named, schemas.ChatToolChoiceAllowedToolsTool{Function: schemas.ChatToolChoiceFunction{Name: structuredOutputTool}})
					}
					if len(named) > 0 {
						anthropicReq.Tools = filterToolsByAllowed(anthropicReq.Tools, named)
					} else {
						serverTools := make([]AnthropicTool, 0, len(anthropicReq.Tools))
						for _, tool := range anthropicReq.Tools {
							if tool.Type != nil || tool.MCPToolset != nil {
								serverTools = append(serverTools, tool)
							}
						}
						anthropicReq.Tools = serverTools
					}
					if !otherSelected && countFunctionTools(anthropicReq.Tools) == 0 {
						anthropicToolChoice.Type = "none"
					}
				}
			}
			if anthropicToolChoice != nil && (!forcedToolChoiceRejected || anthropicToolChoice.Type == "none") {
				anthropicReq.ToolChoice = anthropicToolChoice
			}
		}

		// Anthropic carries parallel_tool_calls on tool_choice only; "auto" is its default.
		if anthropicReq.ToolChoice != nil {
			applyParallelToolUse(anthropicReq.ToolChoice, bifrostReq.Params.ParallelToolCalls)
		} else if len(anthropicReq.Tools) > 0 &&
			bifrostReq.Params.ParallelToolCalls != nil && !*bifrostReq.Params.ParallelToolCalls {
			anthropicReq.ToolChoice = &AnthropicToolChoice{Type: "auto"}
			applyParallelToolUse(anthropicReq.ToolChoice, bifrostReq.Params.ParallelToolCalls)
		}

		// DeepSeek rejects a forced tool_choice while thinking is on. Force thinking
		// off when tool_choice pins a specific tool.
		if bifrostReq.Provider == schemas.DeepSeek && anthropicReq.ToolChoice != nil &&
			anthropicReq.ToolChoice.Type == "tool" {
			anthropicReq.Thinking = &AnthropicThinking{Type: "disabled"}
		}

		// Attached once the thinking mode is final; stripUnsupportedAnthropicFields drops it on a
		// host without the beta.
		if bifrostReq.Params.Reasoning != nil && bifrostReq.Params.Reasoning.BlockBinding != nil &&
			anthropicReq.Thinking != nil && thinkingTypeTakesBlockBinding(anthropicReq.Thinking.Type) {
			anthropicReq.Thinking.BlockBinding = anthropicThinkingBlockBinding(bifrostReq.Params.Reasoning.BlockBinding)
		}
	}

	if bifrostReq.Input != nil {
		anthropicMessages, systemContent := ConvertBifrostMessagesToAnthropicMessages(ctx, input, true, caps)
		// A search added only by a tool_addition the model or its placement cannot take
		// would leave the history and the restore naming an undeclared tool, so it is
		// declared in tools instead.
		// It goes through the regular conversion so its own flags (cache_control,
		// defer_loading, allowed_callers) carry over as they do from tools.
		if inlineSearch != nil && !messagesAddTool(anthropicMessages, searchName) {
			searchTools, _, err := convertBifrostToolsToAnthropic(caps, []schemas.ResponsesTool{clientToolSearchAsFunction(inlineSearch, searchName)}, bifrostReq.Provider)
			if err != nil {
				return nil, err
			}
			anthropicReq.Tools = append(anthropicReq.Tools, searchTools...)
		}

		// Instructions lead the system prompt, ahead of any system/developer input (OpenAI semantics)
		if bifrostReq.Params != nil && bifrostReq.Params.Instructions != nil && *bifrostReq.Params.Instructions != "" {
			instructions := &AnthropicContent{
				ContentBlocks: []AnthropicContentBlock{
					{
						Type: AnthropicContentBlockTypeText,
						Text: bifrostReq.Params.Instructions,
					},
				},
			}
			if systemContent != nil {
				instructions = appendToSystemContent(instructions, *systemContent)
			}
			systemContent = instructions
		}

		// Set system message if present
		if systemContent != nil {
			anthropicReq.System = systemContent
		}

		// Set regular messages
		anthropicReq.Messages = anthropicMessages
	}

	// An opted-in request whose messages Claude rejects beside output_config.format is built
	// again with the synthetic tool.
	if nativeStructuredOutput && anthropicReq.OutputConfig != nil && anthropicReq.OutputConfig.Format != nil &&
		!nativeStructuredOutputAccepted(anthropicReq.Messages) {
		return toAnthropicResponsesRequest(ctx, bifrostReq, false)
	}

	// See the same call in ToAnthropicChatRequest: over the cap the provider rejects the request
	// outright, so trim the earliest markers instead of failing.
	clampAnthropicCacheBreakpoints(anthropicReq)

	return anthropicReq, nil
}

// ConvertAnthropicUsageToBifrostUsage converts Anthropic usage format to Bifrost usage format
// Handles iterations recursively
func ConvertAnthropicUsageToBifrostUsage(anthropicUsage *AnthropicUsage) *schemas.ResponsesResponseUsage {
	if anthropicUsage == nil {
		return nil
	}

	billable := billableAnthropicUsage(anthropicUsage)

	bifrostUsage := &schemas.ResponsesResponseUsage{
		Type:         anthropicUsage.Type,
		Model:        anthropicUsage.Model,
		InputTokens:  billable.InputTokens,
		OutputTokens: billable.OutputTokens,
		TotalTokens:  billable.InputTokens + billable.OutputTokens,
	}

	// Handle cache read tokens
	if billable.CacheReadInputTokens > 0 {
		if bifrostUsage.InputTokensDetails == nil {
			bifrostUsage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
		}
		bifrostUsage.InputTokensDetails.CachedReadTokens = billable.CacheReadInputTokens
		bifrostUsage.InputTokens = bifrostUsage.InputTokens + billable.CacheReadInputTokens
		bifrostUsage.TotalTokens = bifrostUsage.TotalTokens + billable.CacheReadInputTokens
	}

	// Handle cache creation tokens
	if cacheCreation := anthropicCacheCreationTotal(billable); cacheCreation > 0 {
		if bifrostUsage.InputTokensDetails == nil {
			bifrostUsage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
		}
		bifrostUsage.InputTokensDetails.CachedWriteTokens = cacheCreation
		if billable.CacheCreation.Ephemeral5mInputTokens > 0 || billable.CacheCreation.Ephemeral1hInputTokens > 0 {
			bifrostUsage.InputTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: billable.CacheCreation.Ephemeral5mInputTokens,
				CachedWriteTokens1h: billable.CacheCreation.Ephemeral1hInputTokens,
			}
		}
		bifrostUsage.InputTokens = bifrostUsage.InputTokens + cacheCreation
		bifrostUsage.TotalTokens = bifrostUsage.TotalTokens + cacheCreation
	}

	// Propagate server tool use (web search) counts
	if billable.ServerToolUse != nil && billable.ServerToolUse.WebSearchRequests > 0 {
		if bifrostUsage.OutputTokensDetails == nil {
			bifrostUsage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
		}
		bifrostUsage.OutputTokensDetails.NumSearchQueries = schemas.Ptr(billable.ServerToolUse.WebSearchRequests)
		bifrostUsage.ToolUsage = &schemas.ToolUsage{WebSearch: &schemas.WebSearchToolUsage{NumRequests: billable.ServerToolUse.WebSearchRequests}}
	}

	// Extended-thinking token count. Already a subset of OutputTokens upstream, so it
	// carries across unchanged and OutputTokens/TotalTokens are left alone. Presence is
	// the signal: Anthropic reports an explicit thinking_tokens: 0 when thinking was
	// requested but adaptive thinking chose not to think, and that breakdown must reach
	// the client too (#7649).
	if billable.OutputTokensDetails != nil {
		if bifrostUsage.OutputTokensDetails == nil {
			bifrostUsage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
		}
		bifrostUsage.OutputTokensDetails.ReasoningTokens = billable.OutputTokensDetails.ThinkingTokens
	}

	// Recursively convert iterations
	if len(anthropicUsage.Iterations) > 0 {
		bifrostUsage.Iterations = make([]schemas.ResponsesResponseUsage, len(anthropicUsage.Iterations))
		for i, iteration := range anthropicUsage.Iterations {
			if converted := ConvertAnthropicUsageToBifrostUsage(&iteration); converted != nil {
				bifrostUsage.Iterations[i] = *converted
			}
		}
	}

	return bifrostUsage
}

// usageWithStartInputTokens returns delta usage with its *absent* input-side
// counters completed from message_start.
//
// Anthropic reports usage as per-request totals, and the final message_delta may
// carry only output_tokens. Because AnthropicUsage holds these counters as plain
// ints, an omitted field is indistinguishable from zero after unmarshalling and
// would be re-emitted as an explicit `input_tokens: 0`.
//
// The input side is completed only when the delta left *all* of it at zero,
// which is the omitted-field case this exists for. A delta that reports any
// input counter is describing the input itself and is left alone -- including
// the fully-cached shape, `input_tokens: 0` with `cache_read_input_tokens: N`,
// where filling input_tokens from message_start would be counted twice, since
// ConvertAnthropicUsageToBifrostUsage adds cache-read on top of it (a 100-token
// cached request would bill as 200). The same reasoning covers a delta carrying
// compaction `usage.iterations`: its top-level input counter describes that pass
// alone, so it is reported rather than replaced.
//
// The output side is never touched: the delta is authoritative for it. Everything
// else the event carried (iterations, service tier, thinking breakdown) is
// preserved, so this cannot drop a field the upstream sent. Returns delta
// unchanged when there is nothing to complete.
func usageWithStartInputTokens(delta, start *AnthropicUsage) *AnthropicUsage {
	if delta == nil || start == nil {
		return delta
	}

	if delta.InputTokens != 0 ||
		delta.CacheReadInputTokens != 0 ||
		delta.CacheCreationInputTokens != 0 ||
		delta.CacheCreation.Ephemeral5mInputTokens != 0 ||
		delta.CacheCreation.Ephemeral1hInputTokens != 0 {
		return delta
	}

	completed := *delta
	completed.InputTokens = start.InputTokens
	completed.CacheReadInputTokens = start.CacheReadInputTokens
	completed.CacheCreationInputTokens = start.CacheCreationInputTokens
	completed.CacheCreation.Ephemeral5mInputTokens = start.CacheCreation.Ephemeral5mInputTokens
	completed.CacheCreation.Ephemeral1hInputTokens = start.CacheCreation.Ephemeral1hInputTokens
	return &completed
}

// ConvertBifrostUsageToAnthropicUsage converts Bifrost usage format to Anthropic usage format
// Handles iterations recursively
func ConvertBifrostUsageToAnthropicUsage(bifrostUsage *schemas.ResponsesResponseUsage) *AnthropicUsage {
	if bifrostUsage == nil {
		return nil
	}

	anthropicUsage := &AnthropicUsage{
		Type:         bifrostUsage.Type,
		Model:        bifrostUsage.Model,
		InputTokens:  bifrostUsage.InputTokens,
		OutputTokens: bifrostUsage.OutputTokens,
	}

	// Handle cache read tokens
	if bifrostUsage.InputTokensDetails != nil {
		if bifrostUsage.InputTokensDetails.CachedReadTokens > 0 {
			anthropicUsage.CacheReadInputTokens = bifrostUsage.InputTokensDetails.CachedReadTokens
			anthropicUsage.InputTokens = anthropicUsage.InputTokens - bifrostUsage.InputTokensDetails.CachedReadTokens
		}
		if bifrostUsage.InputTokensDetails.CachedWriteTokens > 0 {
			anthropicUsage.CacheCreationInputTokens = bifrostUsage.InputTokensDetails.CachedWriteTokens
			anthropicUsage.InputTokens = anthropicUsage.InputTokens - bifrostUsage.InputTokensDetails.CachedWriteTokens
			if bifrostUsage.InputTokensDetails.CachedWriteTokenDetails != nil {
				anthropicUsage.CacheCreation = AnthropicUsageCacheCreation{
					Ephemeral5mInputTokens: bifrostUsage.InputTokensDetails.CachedWriteTokenDetails.CachedWriteTokens5m,
					Ephemeral1hInputTokens: bifrostUsage.InputTokensDetails.CachedWriteTokenDetails.CachedWriteTokens1h,
				}
			}
		}
	}

	// Handle server tool use statistics (e.g., web search)
	if bifrostUsage.ToolUsage != nil && bifrostUsage.ToolUsage.WebSearch != nil && bifrostUsage.ToolUsage.WebSearch.NumRequests > 0 {
		anthropicUsage.ServerToolUse = &AnthropicServerToolUseUsage{WebSearchRequests: bifrostUsage.ToolUsage.WebSearch.NumRequests}
	}

	// Reasoning tokens map back to Anthropic's thinking-token breakdown. Unlike the
	// cache counters above, OutputTokens is not adjusted: thinking tokens are already
	// inside it on both sides. An explicit zero is forwarded as well; details that only
	// carry web-search counts are not a thinking breakdown and stay omitted, matching
	// Anthropic's own non-thinking responses.
	if bifrostUsage.OutputTokensDetails != nil &&
		(bifrostUsage.OutputTokensDetails.ReasoningTokens > 0 || bifrostUsage.OutputTokensDetails.NumSearchQueries == nil) {
		anthropicUsage.OutputTokensDetails = &AnthropicOutputTokensDetails{
			ThinkingTokens: bifrostUsage.OutputTokensDetails.ReasoningTokens,
		}
	}

	// Recursively convert iterations
	if len(bifrostUsage.Iterations) > 0 {
		anthropicUsage.Iterations = make([]AnthropicUsage, len(bifrostUsage.Iterations))
		for i, iteration := range bifrostUsage.Iterations {
			if converted := ConvertBifrostUsageToAnthropicUsage(&iteration); converted != nil {
				anthropicUsage.Iterations[i] = *converted
			}
		}
	}

	return anthropicUsage
}

// stopDetailsToBifrost converts Anthropic stop_details to the neutral form (nil-safe).
func stopDetailsToBifrost(d *AnthropicStopDetails) *schemas.ResponsesStopDetails {
	if d == nil {
		return nil
	}
	return &schemas.ResponsesStopDetails{
		Type:                    d.Type,
		Category:                d.Category,
		Explanation:             d.Explanation,
		RecommendedModel:        d.RecommendedModel,
		FallbackCreditToken:     d.FallbackCreditToken,
		FallbackHasPrefillClaim: d.FallbackHasPrefillClaim,
	}
}

// stopDetailsToAnthropic converts neutral stop_details back to Anthropic form (nil-safe).
func stopDetailsToAnthropic(d *schemas.ResponsesStopDetails) *AnthropicStopDetails {
	if d == nil {
		return nil
	}
	return &AnthropicStopDetails{
		Type:                    d.Type,
		Category:                d.Category,
		Explanation:             d.Explanation,
		RecommendedModel:        d.RecommendedModel,
		FallbackCreditToken:     d.FallbackCreditToken,
		FallbackHasPrefillClaim: d.FallbackHasPrefillClaim,
	}
}

// ToBifrostResponsesResponse converts an Anthropic response to BifrostResponse with Responses structure
func (response *AnthropicMessageResponse) ToBifrostResponsesResponse(ctx *schemas.BifrostContext) *schemas.BifrostResponsesResponse {
	if response == nil {
		return nil
	}

	// Create the BifrostResponse with Responses structure
	bifrostResp := &schemas.BifrostResponsesResponse{
		ID:        schemas.Ptr(response.ID),
		CreatedAt: int(time.Now().Unix()),
	}

	// Convert usage information using common converter (handles iterations recursively)
	bifrostResp.Usage = ConvertAnthropicUsageToBifrostUsage(response.Usage)

	// Record the model that actually served the turn when server-side fallback
	// handed off mid-request. Routing cannot see this, so pricing reads it here.
	bifrostResp.ExtraFields.RoutingInfo.ServerSideFallbackModel = response.Usage.ServerSideFallbackModel()

	// Convert content to Responses output messages using the new conversion method
	if len(response.Content) > 0 {
		// Create a temporary message to use the conversion method
		tempMsg := AnthropicMessage{
			Role: AnthropicMessageRoleAssistant,
			Content: AnthropicContent{
				ContentBlocks: response.Content,
			},
		}
		// A Claude turn keeps each thinking run at its position, so the output replayed as
		// the next request's input (or returned on /anthropic/v1/messages) keeps every
		// signed thinking block after the content it was produced after.
		outputMessages := providerUtils.ClaudeThinkingOutputItems(convertAnthropicMessagesToBifrostMessages(ctx, []AnthropicMessage{tempMsg}, nil, true, false, schemas.IsAnthropicModel(response.Model)))
		if len(outputMessages) > 0 {
			// Lift the response-level code-execution container onto every
			// code_interpreter_call so it round-trips (id is neutral; expiry is carried).
			if response.Container != nil {
				for i := range outputMessages {
					m := &outputMessages[i]
					if m.Type == nil || *m.Type != schemas.ResponsesMessageTypeCodeInterpreterCall || m.ResponsesToolMessage == nil {
						continue
					}
					if m.ResponsesToolMessage.ResponsesCodeInterpreterToolCall == nil {
						m.ResponsesToolMessage.ResponsesCodeInterpreterToolCall = &schemas.ResponsesCodeInterpreterToolCall{}
					}
					m.ResponsesToolMessage.ResponsesCodeInterpreterToolCall.ContainerID = response.Container.ID
					if response.Container.ExpiresAt != nil {
						if m.ResponsesToolMessage.ResponsesCodeExecutionCall == nil {
							m.ResponsesToolMessage.ResponsesCodeExecutionCall = &schemas.ResponsesCodeExecutionCall{}
						}
						m.ResponsesToolMessage.ResponsesCodeExecutionCall.ContainerExpiresAt = response.Container.ExpiresAt
					}
				}
			}
			if searchName := clientToolSearchFrom(ctx); searchName != "" {
				for i := range outputMessages {
					restoreClientToolSearchCall(&outputMessages[i], searchName)
				}
			}
			bifrostResp.Output = outputMessages
		}
	}

	bifrostResp.Model = response.Model

	if response.StopReason != "" {
		mapped := ConvertAnthropicFinishReasonToBifrost(response.StopReason)
		if mapped == string(schemas.BifrostFinishReasonToolCalls) {
			if soToolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok && soToolName != "" {
				hasRealToolUse := false
				for _, block := range response.Content {
					if block.Type == AnthropicContentBlockTypeServerToolUse ||
						block.Type == AnthropicContentBlockTypeMCPToolUse ||
						(block.Type == AnthropicContentBlockTypeToolUse && block.Name != nil && *block.Name != soToolName) {
						hasRealToolUse = true
						break
					}
				}
				if !hasRealToolUse {
					mapped = string(schemas.BifrostFinishReasonStop)
				}
			}
		}
		bifrostResp.StopReason = &mapped
		if response.StopReason == AnthropicStopReasonStopSequence {
			bifrostResp.StopSequence = response.StopSequence
		}
	}
	// Surface truncation/refusal per the Responses contract; without Status a
	// max_tokens turn is indistinguishable from a complete one.
	bifrostResp.Status, bifrostResp.IncompleteDetails = anthropicResponsesStatus(bifrostResp.StopReason)
	if bifrostResp.Status != nil && *bifrostResp.Status == schemas.ResponsesResponseStatusIncomplete {
		schemas.MarkTruncatedOutputItem(bifrostResp.Output)
	}
	// Surface truncation/refusal per the Responses contract; without Status a
	// max_tokens turn is indistinguishable from a complete one.
	bifrostResp.Status, bifrostResp.IncompleteDetails = anthropicResponsesStatus(bifrostResp.StopReason)
	if bifrostResp.Status != nil && *bifrostResp.Status == schemas.ResponsesResponseStatusIncomplete {
		schemas.MarkTruncatedOutputItem(bifrostResp.Output)
	}
	bifrostResp.StopDetails = stopDetailsToBifrost(response.StopDetails)

	if response.Usage != nil && response.Usage.ServiceTier != nil {
		mapped := MapAnthropicServiceTierToBifrost(*response.Usage.ServiceTier)
		bifrostResp.ServiceTier = &mapped
	}

	// Forward the speed actually served (fast mode) — drives fast-mode billing.
	if response.Usage != nil && response.Usage.Speed != nil {
		bifrostResp.Speed = response.Usage.Speed
	}

	// Forward the inference geography served — drives the data-residency multiplier.
	if response.Usage != nil && response.Usage.InferenceGeo != nil {
		bifrostResp.InferenceGeo = response.Usage.InferenceGeo
	}

	// Forward cache diagnostics (cache-diagnosis-2026-04-07) to the client.
	if response.Diagnostics != nil {
		bifrostResp.Diagnostics = response.Diagnostics
	}
	if response.InputTransformations != nil {
		bifrostResp.InputTransformations = response.InputTransformations
	}

	// Forward safeguard_results (Claude Code auto-mode classifier) opaquely so the
	// Anthropic egress can restore it byte-for-byte.
	if len(response.SafeguardResults) > 0 {
		bifrostResp.SafeguardResults = response.SafeguardResults
	}

	return bifrostResp
}

// ToAnthropicResponsesResponse converts a BifrostResponse with Responses structure back to AnthropicMessageResponse
func ToAnthropicResponsesResponse(ctx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesResponse) *AnthropicMessageResponse {
	anthropicResp := &AnthropicMessageResponse{
		Type: "message",
		Role: "assistant",
	}
	if bifrostResp.ID != nil {
		anthropicResp.ID = *bifrostResp.ID
	}

	// Carry Bifrost's extra_fields only when a raw capture is present. See the field's
	// doc on AnthropicMessageResponse: this route's whole purpose is byte-conformance
	// with Anthropic's Messages schema, so the extension appears exclusively for callers
	// who asked for the capture and is absent for everyone else.
	anthropicResp.ExtraFields = rawCaptureExtraFields(bifrostResp.ExtraFields)

	// Convert usage information using common converter (handles iterations recursively)
	anthropicResp.Usage = ConvertBifrostUsageToAnthropicUsage(bifrostResp.Usage)

	// Convert output messages to Anthropic content blocks using the new conversion method
	var contentBlocks []AnthropicContentBlock
	if bifrostResp.Output != nil {
		anthropicMessages, _ := convertBifrostMessagesToAnthropicMessages(ctx, bifrostResp.Output, false,
			schemas.ResolveModelCaps(attemptProvider(bifrostResp.ExtraFields), bifrostResp.Model),
			bifrostResp.ExtraFields.ConvertedRequestType == schemas.ChatCompletionRequest)
		// Extract content blocks from the converted messages
		for _, msg := range anthropicMessages {
			if msg.Content.ContentBlocks != nil {
				contentBlocks = append(contentBlocks, msg.Content.ContentBlocks...)
			} else if msg.Content.ContentStr != nil {
				contentBlocks = append(contentBlocks, AnthropicContentBlock{
					Type: AnthropicContentBlockTypeText,
					Text: msg.Content.ContentStr,
				})
			}
		}
	}

	if len(contentBlocks) > 0 {
		anthropicResp.Content = contentBlocks
	} else {
		anthropicResp.Content = []AnthropicContentBlock{}
	}

	// Restore the response-level code-execution container from the first
	// code_interpreter_call that carries one.
	for i := range bifrostResp.Output {
		m := &bifrostResp.Output[i]
		if m.Type == nil || *m.Type != schemas.ResponsesMessageTypeCodeInterpreterCall || m.ResponsesToolMessage == nil {
			continue
		}
		ci := m.ResponsesToolMessage.ResponsesCodeInterpreterToolCall
		if ci == nil || ci.ContainerID == "" {
			continue
		}
		container := &AnthropicResponseContainer{ID: ci.ContainerID}
		if cec := m.ResponsesToolMessage.ResponsesCodeExecutionCall; cec != nil {
			container.ExpiresAt = cec.ContainerExpiresAt
		}
		anthropicResp.Container = container
		break
	}

	// Stop reason precedence: StopReason > IncompleteDetails > tool_use inference > end_turn.
	if bifrostResp.StopReason != nil {
		anthropicResp.StopReason, anthropicResp.StopSequence = anthropicStopReasonWithSequence(ConvertBifrostFinishReasonToAnthropic(*bifrostResp.StopReason), bifrostResp.StopSequence)
	} else if reason := AnthropicStopReasonFromIncompleteDetails(bifrostResp.IncompleteDetails); reason != "" {
		// OpenAI-shaped providers never send stop_reason; a turn truncated by the
		// output cap or a content filter carries only incomplete_details. Reporting
		// end_turn there hides the truncation from the client (#6782).
		anthropicResp.StopReason = reason
	} else {
		anthropicResp.StopReason = AnthropicStopReasonEndTurn
		for _, block := range contentBlocks {
			if block.Type == AnthropicContentBlockTypeToolUse {
				anthropicResp.StopReason = AnthropicStopReasonToolUse
				break
			}
		}
	}
	anthropicResp.StopDetails = stopDetailsToAnthropic(bifrostResp.StopDetails)

	anthropicResp.Model = bifrostResp.Model

	if bifrostResp.ServiceTier != nil {
		if anthropicResp.Usage == nil {
			anthropicResp.Usage = &AnthropicUsage{}
		}
		mapped := MapBifrostServiceTierToAnthropicResponse(*bifrostResp.ServiceTier)
		anthropicResp.Usage.ServiceTier = &mapped
	}

	if bifrostResp.Speed != nil {
		if anthropicResp.Usage == nil {
			anthropicResp.Usage = &AnthropicUsage{}
		}
		anthropicResp.Usage.Speed = bifrostResp.Speed
	}

	if bifrostResp.Diagnostics != nil {
		anthropicResp.Diagnostics = bifrostResp.Diagnostics
	}
	if bifrostResp.InputTransformations != nil {
		anthropicResp.InputTransformations = bifrostResp.InputTransformations
	}

	// Restore safeguard_results (Claude Code auto-mode classifier) forwarded
	// opaquely from the provider response.
	if len(bifrostResp.SafeguardResults) > 0 {
		anthropicResp.SafeguardResults = bifrostResp.SafeguardResults
	}

	return anthropicResp
}

// ConvertAnthropicMessagesToBifrostMessages converts an array of Anthropic messages to Bifrost ResponsesMessage format
func ConvertAnthropicMessagesToBifrostMessages(ctx *schemas.BifrostContext, anthropicMessages []AnthropicMessage, systemContent *AnthropicContent, isOutputMessage bool, keepToolsGrouped bool) []schemas.ResponsesMessage {
	return convertAnthropicMessagesToBifrostMessages(ctx, anthropicMessages, systemContent, isOutputMessage, keepToolsGrouped, false)
}

// convertAnthropicMessagesToBifrostMessages is ConvertAnthropicMessagesToBifrostMessages with
// preserveThinkingOrder, which makes the ungrouped path emit each thinking run at its wire
// position instead of merging every thinking block into one item at the front of the turn.
func convertAnthropicMessagesToBifrostMessages(ctx *schemas.BifrostContext, anthropicMessages []AnthropicMessage, systemContent *AnthropicContent, isOutputMessage bool, keepToolsGrouped bool, preserveThinkingOrder bool) []schemas.ResponsesMessage {
	var bifrostMessages []schemas.ResponsesMessage

	// Get structured output tool name from context if present
	var structuredOutputToolName string
	if ctx != nil {
		if toolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok {
			structuredOutputToolName = toolName
		}
	}

	// Handle system message first if present
	if systemContent != nil {
		systemMessages := convertAnthropicSystemToBifrostMessages(systemContent)
		bifrostMessages = append(bifrostMessages, systemMessages...)
	}

	// Convert regular messages
	for _, msg := range anthropicMessages {
		var convertedMessages []schemas.ResponsesMessage
		if keepToolsGrouped {
			convertedMessages = convertSingleAnthropicMessageToBifrostMessagesGrouped(&msg, isOutputMessage, structuredOutputToolName)
		} else {
			convertedMessages = convertSingleAnthropicMessageToBifrostMessages(ctx, &msg, isOutputMessage, structuredOutputToolName, preserveThinkingOrder)
		}
		bifrostMessages = append(bifrostMessages, convertedMessages...)
	}

	return bifrostMessages
}

// ConvertBifrostMessagesToAnthropicMessages converts an array of Bifrost ResponsesMessage to Anthropic message format
// This is the main conversion method from Bifrost to Anthropic - handles all message types and returns messages + system content.
// provider and model are used to gate mid-conversation system message support (Anthropic + Opus 4.8+ only).
func ConvertBifrostMessagesToAnthropicMessages(ctx *schemas.BifrostContext, bifrostMessages []schemas.ResponsesMessage, isRequestMessage bool, caps schemas.ModelCaps) ([]AnthropicMessage, *AnthropicContent) {
	return convertBifrostMessagesToAnthropicMessages(ctx, bifrostMessages, isRequestMessage, caps, false)
}

// convertBifrostMessagesToAnthropicMessages is ConvertBifrostMessagesToAnthropicMessages
// for a response render: bridgedFromChat marks output converted from a Chat Completions
// response (see convertBifrostReasoningToAnthropicThinking).
func convertBifrostMessagesToAnthropicMessages(ctx *schemas.BifrostContext, bifrostMessages []schemas.ResponsesMessage, isRequestMessage bool, caps schemas.ModelCaps, bridgedFromChat bool) ([]AnthropicMessage, *AnthropicContent) {
	bifrostMessages = normalizeOpenAIToolSearchItems(ctx, bifrostMessages, isRequestMessage)
	// If only a single system message is present, convert it user message (since openai allows it)
	if len(bifrostMessages) == 1 && bifrostMessages[0].Role != nil && (*bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleSystem || *bifrostMessages[0].Role == schemas.ResponsesInputMessageRoleDeveloper) {
		if systemContent := convertBifrostMessageToAnthropicSystemContent(caps, &bifrostMessages[0]); systemContent != nil {
			return []AnthropicMessage{{
				Role:    AnthropicMessageRoleUser,
				Content: *systemContent,
			}}, nil
		}
	}

	// seenConversation tracks whether any user/assistant message has been appended.
	// A system message encountered after the conversation starts is emitted as
	// role:"system" in the messages array when the provider+model supports it.
	seenConversation := false
	midConvSystemSupported := isRequestMessage && midConversationSystemSupported(caps)
	// Per-message effort (output_config.effort on a role:"system" message) is a separate,
	// narrower gate: models without per-turn effort 400 on the field, so the override is
	// dropped fail-soft for them rather than forwarded.
	midConvOutputConfigSupported := isRequestMessage && supportsPerMessageOutputConfig(caps)
	// When the native role:"system" form isn't available, inline the reminder as a user turn
	// rather than hoisting it into the top-level system block: hoisting preserves the
	// breakpoint but invalidates the cached prefix behind it, costing roughly half the prompt on
	// a warm conversation. Every family, not only Claude: these call sites also serve
	// DeepSeek/Fireworks/SGL over the Anthropic wire shape, and DeepSeek's context cache is
	// automatic and prefix-based (a request must fully match a cached prefix unit,
	// api-docs.deepseek.com/guides/kv_cache), so hoisting collapses it the same way. The
	// <system-reminder> envelope is plain text those models read fine.
	inlineMidConvSystem := isRequestMessage
	trimInlineJoin := caps.StripsUserTurnTrailingWhitespace(DefaultStripsUserTurnTrailingWhitespace(caps.Model()))

	var anthropicMessages []AnthropicMessage
	var systemContent *AnthropicContent
	var pendingToolCalls []AnthropicContentBlock
	var pendingToolResultBlocks []AnthropicContentBlock
	var pendingToolOutputTexts []AnthropicMessage
	var pendingReasoningContentBlocks []AnthropicContentBlock
	// How many of the pending blocks come up to the last item with visible thinking. The ones after it are
	// signature-only items.
	pendingThroughThinking := 0
	var currentAssistantMessage *AnthropicMessage

	// Track tool call IDs for each assistant turn to properly match tool results
	// Each assistant turn that contains tool_use blocks should have its tool results
	// grouped in a corresponding user message
	type toolCallGroup struct {
		toolCallIDs map[string]bool // Set of tool call IDs in this group
		flushed     bool            // Whether the tool results for this group have been flushed
	}
	var toolCallGroups []toolCallGroup
	var currentToolCallIDs map[string]bool // IDs of tool calls in the current pending batch

	// knownToolUseIDs is the set of tool_use ids that are actually committed to the
	// output as tool_use/server_tool_use blocks. A tool_result whose id is not in
	// this set is "orphaned" (e.g. a function_call_output sent via the OpenAI
	// previous_response_id pattern without its originating function_call) and must
	// NOT be emitted as a tool_result, or Anthropic rejects the whole request.
	knownToolUseIDs := make(map[string]bool)

	// toolsetNameByToolUseID carries each member tool_use's toolset_name so the
	// matching tool_result can be tagged with it. Anthropic rejects a pair whose
	// halves disagree, and a client speaking a dialect without the field (an
	// OpenAI-shaped function_call_output, say) returns only the call id, so the
	// value is restored here rather than trusted to survive the round trip.
	toolsetNameByToolUseID := make(map[string]string)

	// computerCallFillerIDs maps a batched computer_call's id to the tool_use ids of
	// its earlier actions, which need a filler tool_result beside the one screenshot.
	computerCallFillerIDs := make(map[string][]string)

	// droppedAsEmpty reports whether a user/assistant input item leaves no message on the
	// wire because all of its text is empty (convertBifrostMessageToAnthropicMessage returns
	// nil for it). Turn-shape checks below must not count it. Pending thinking flushes at a
	// system message, so it cannot attach to the item a lookahead skips.
	droppedAsEmpty := func(m *schemas.ResponsesMessage) bool {
		if m.Type != nil && *m.Type != schemas.ResponsesMessageTypeMessage {
			return false
		}
		if m.Role != nil && (*m.Role == schemas.ResponsesInputMessageRoleSystem || *m.Role == schemas.ResponsesInputMessageRoleDeveloper) {
			return false
		}
		if m.Content == nil {
			return true
		}
		if m.Content.ContentStr != nil {
			return *m.Content.ContentStr == ""
		}
		for _, block := range m.Content.ContentBlocks {
			// Text decides without converting, so the common prefill-trim check allocates nothing.
			if block.Type == schemas.ResponsesInputMessageContentBlockTypeText || block.Type == schemas.ResponsesOutputMessageContentTypeText {
				if block.Text != nil && *block.Text != "" {
					return false
				}
				continue
			}
			if convertContentBlockToAnthropicWithCaps(caps, block) != nil {
				return false
			}
		}
		return true
	}

	// hasConversationTurn reports whether a user or assistant message has been emitted. An
	// effort-only system message emitted at the top of messages is not a conversation turn,
	// so it must not flip the system prompt that follows it into mid-conversation handling.
	hasConversationTurn := func() bool {
		for _, m := range anthropicMessages {
			if m.Role != AnthropicMessageRoleSystem {
				return true
			}
		}
		return false
	}

	// Helper to emit orphaned tool results (no matching tool_use) as a single user
	// text message so their content is preserved without violating Anthropic's
	// requirement that every tool_result have a corresponding tool_use.
	appendOrphanToolResultsAsUserText := func(blocks []AnthropicContentBlock) {
		if len(blocks) == 0 {
			return
		}
		var textBlocks []AnthropicContentBlock
		for i := range blocks {
			text := toolResultBlockToText(&blocks[i])
			if text == "" {
				continue
			}
			textBlocks = append(textBlocks, AnthropicContentBlock{
				Type: AnthropicContentBlockTypeText,
				Text: schemas.Ptr(text),
			})
		}
		if len(textBlocks) > 0 {
			anthropicMessages = append(anthropicMessages, AnthropicMessage{
				Role:    AnthropicMessageRoleUser,
				Content: AnthropicContent{ContentBlocks: textBlocks},
			})
		}
	}

	// Helper to flush pending tool result blocks into user messages.
	// Results are partitioned into those with a real matching tool_use (emitted as
	// tool_result, grouped by their originating assistant turn) and orphans, which
	// are converted to user text. Anthropic rejects a tool_result block that has no
	// corresponding tool_use block in the previous message:
	// https://platform.claude.com/docs/en/agents-and-tools/tool-use/how-tool-use-works
	flushPendingToolResults := func() {
		// Anthropic rejects a user turn that opens with text, so held outputs follow the results.
		defer func() {
			anthropicMessages = append(anthropicMessages, pendingToolOutputTexts...)
			pendingToolOutputTexts = nil
		}()
		if len(pendingToolResultBlocks) == 0 {
			return
		}

		var matched []AnthropicContentBlock
		var orphaned []AnthropicContentBlock
		for _, block := range pendingToolResultBlocks {
			if block.ToolUseID != nil && knownToolUseIDs[*block.ToolUseID] {
				if block.ToolsetName == nil {
					if name, ok := toolsetNameByToolUseID[*block.ToolUseID]; ok {
						block.ToolsetName = &name
					}
				}
				matched = append(matched, block)
			} else {
				orphaned = append(orphaned, block)
			}
		}
		pendingToolResultBlocks = nil

		// Group matched tool results by their corresponding (not-yet-flushed) tool
		// call group so each assistant turn's results land in their own user message.
		remaining := matched
		for i := range toolCallGroups {
			if toolCallGroups[i].flushed {
				continue
			}

			var groupResults []AnthropicContentBlock
			var rest []AnthropicContentBlock
			for _, block := range remaining {
				if block.ToolUseID != nil && toolCallGroups[i].toolCallIDs[*block.ToolUseID] {
					groupResults = append(groupResults, block)
				} else {
					rest = append(rest, block)
				}
			}

			if len(groupResults) > 0 {
				anthropicMessages = append(anthropicMessages, AnthropicMessage{
					Role:    AnthropicMessageRoleUser,
					Content: AnthropicContent{ContentBlocks: groupResults},
				})
				toolCallGroups[i].flushed = true
				remaining = rest
			}
		}

		// Matched results whose group was already flushed in an earlier call still
		// have a valid tool_use, so emit them as a standalone tool_result message.
		if len(remaining) > 0 {
			anthropicMessages = append(anthropicMessages, AnthropicMessage{
				Role:    AnthropicMessageRoleUser,
				Content: AnthropicContent{ContentBlocks: remaining},
			})
		}

		// Orphans (no matching tool_use anywhere) become user text.
		appendOrphanToolResultsAsUserText(orphaned)
	}

	// openGroupCallIDs returns the call ids of the latest tool call group whose results are not yet flushed.
	openGroupCallIDs := func() map[string]bool {
		for i := len(toolCallGroups) - 1; i >= 0; i-- {
			if !toolCallGroups[i].flushed {
				return toolCallGroups[i].toolCallIDs
			}
		}
		return nil
	}

	// Helper to flush pending tool calls with tool call ID tracking
	flushPendingToolCallsWithTracking := func() {
		if len(pendingToolCalls) > 0 && currentAssistantMessage != nil {
			// Copy the slice to avoid aliasing issues
			copied := make([]AnthropicContentBlock, len(pendingToolCalls))
			copy(copied, pendingToolCalls)
			currentAssistantMessage.Content = AnthropicContent{
				ContentBlocks: copied,
			}
			anthropicMessages = append(anthropicMessages, *currentAssistantMessage)

			// Record this tool call group for matching with tool results
			if len(currentToolCallIDs) > 0 {
				toolCallGroups = append(toolCallGroups, toolCallGroup{
					toolCallIDs: currentToolCallIDs,
					flushed:     false,
				})
				// These ids are now committed as tool_use blocks in the output, so
				// any later tool_result referencing them is legitimate.
				for id := range currentToolCallIDs {
					knownToolUseIDs[id] = true
				}
				currentToolCallIDs = nil
			}

			pendingToolCalls = nil
			currentAssistantMessage = nil
		}
	}

	// queuePendingReasoning moves buffered reasoning into the assistant turn being built,
	// after any tool block already queued. Reasoning is still buffered only if it arrived
	// after those blocks, and a thinking block's signature binds to the content before it,
	// so moving it ahead of an earlier call makes Anthropic reject the replayed turn
	// ("thinking blocks ... cannot be modified"). With nothing queued it opens the turn,
	// which satisfies the rule that a thinking turn starts with thinking, not tool_use.
	queuePendingReasoning := func() {
		if len(pendingReasoningContentBlocks) > 0 {
			pendingToolCalls = append(pendingToolCalls, pendingReasoningContentBlocks...)
			pendingReasoningContentBlocks = nil
		}
	}

	trimIndex := len(bifrostMessages)
	if isRequestMessage && ctx.Value(schemas.BifrostContextKeySupportsAssistantPrefill) == false {
		for trimIndex > 0 {
			m := bifrostMessages[trimIndex-1]
			if (m.Role != nil && *m.Role == schemas.ResponsesInputMessageRoleAssistant) || droppedAsEmpty(&m) {
				trimIndex--
			} else {
				break
			}
		}
	}

	for i, msg := range bifrostMessages {
		// Handle nil Type as regular message
		msgType := schemas.ResponsesMessageTypeMessage
		if msg.Type != nil {
			msgType = *msg.Type
		}
		// Codex's roleless agent_message has no Claude equivalent: send it as a user turn, as Gemini does (#10258).
		agentMessage := msgType == schemas.ResponsesMessageTypeAgentMessage && msg.Role == nil
		if agentMessage {
			msgType, msg.Type, msg.Role = schemas.ResponsesMessageTypeMessage, nil, new(schemas.ResponsesInputMessageRoleUser)
		}

		// Skip trailing assistant messages.
		if isRequestMessage && i >= trimIndex {
			continue
		}

		switch msgType {
		case schemas.ResponsesMessageTypeMessage:
			// A user message between the outputs of one turn's parallel calls (a client attaching a
			// file the first call read) waits for the outputs still to come: Anthropic needs every
			// tool_use answered in the next message, so the results lead and the user content follows.
			if (msg.Role == nil || *msg.Role == schemas.ResponsesInputMessageRoleUser) &&
				len(pendingToolResultBlocks) > 0 && openCallAnsweredLater(bifrostMessages[i+1:], pendingToolResultBlocks, openGroupCallIDs()) {
				// Reasoning still pending goes out as its own assistant message ahead of the held
				// content, the same place it takes when the user message follows the last output.
				if len(pendingReasoningContentBlocks) > 0 {
					pendingToolOutputTexts = append(pendingToolOutputTexts, AnthropicMessage{
						Role:    AnthropicMessageRoleAssistant,
						Content: AnthropicContent{ContentBlocks: pendingReasoningContentBlocks},
					})
					pendingReasoningContentBlocks = nil
				}
				if held := convertBifrostMessageToAnthropicMessage(caps, &msg, &pendingReasoningContentBlocks); held != nil {
					pendingToolOutputTexts = append(pendingToolOutputTexts, *held)
					seenConversation = true
				}
				continue
			}
			// Flush any pending tool results before processing other message types
			flushPendingToolResults()

			// Flush any pending tool calls first (with tracking for tool call groups)
			flushPendingToolCallsWithTracking()

			// Handle system messages
			if msg.Role != nil && (*msg.Role == schemas.ResponsesInputMessageRoleSystem || *msg.Role == schemas.ResponsesInputMessageRoleDeveloper) {
				// Flush any pending reasoning blocks into an assistant message first so
				// they are not reordered or lost when a system message interrupts the
				// reasoning → system → user sequence.
				if len(pendingReasoningContentBlocks) > 0 {
					copied := make([]AnthropicContentBlock, len(pendingReasoningContentBlocks))
					copy(copied, pendingReasoningContentBlocks)
					anthropicMessages = append(anthropicMessages, AnthropicMessage{
						Role:    AnthropicMessageRoleAssistant,
						Content: AnthropicContent{ContentBlocks: copied},
					})
					pendingReasoningContentBlocks = nil
				}
				if !seenConversation && (hasConversationTurn() ||
					len(pendingToolCalls) > 0 ||
					len(pendingToolResultBlocks) > 0 ||
					currentAssistantMessage != nil) {
					seenConversation = true
				}
				content := convertBifrostMessageToAnthropicSystemContent(caps, &msg)
				if msg.IsEffortOnlySystemItem() {
					// content:"" with an override is the effort-only form too; a non-nil empty
					// string must not fall through to the hoist branch and lose the effort.
					content = nil
				}
				// Per-message effort override (beta mid-conversation-output-config). The
				// effort-only form carries no text, is exempt from the placement rules and can
				// sit anywhere in messages, including as the first entry (Anthropic effort
				// docs), so it is emitted where it appears. A system message that also carries
				// text keeps the placement rules and carries the override itself only on the
				// native emission; on the inline and hoist fallbacks the text cannot carry it,
				// so the override goes out as a separate effort-only message instead.
				perMessageOutputConfig := perMessageOutputConfigFor(&msg, midConvOutputConfigSupported)
				appendEffortOnly := func() {
					if perMessageOutputConfig != nil {
						anthropicMessages = append(anthropicMessages, AnthropicMessage{
							Role:         AnthropicMessageRoleSystem,
							Content:      AnthropicContent{ContentBlocks: []AnthropicContentBlock{}},
							OutputConfig: perMessageOutputConfig,
						})
					}
				}
				if content == nil {
					appendEffortOnly()
					continue
				}
				switch {
				case seenConversation && midConvSystemSupported:
					// Mid-conversation system message — emit as role:"system" in messages array.
					// Placement is checked once the whole list is built, against the messages
					// actually emitted (enforceMidConversationSystemPlacement): the input item
					// after this one does not tell what lands next to it on the wire.
					anthropicMessages = append(anthropicMessages, AnthropicMessage{
						Role:         AnthropicMessageRoleSystem,
						Content:      *content,
						OutputConfig: perMessageOutputConfig,
					})
				case seenConversation && inlineMidConvSystem:
					// Native form unavailable (unsupported model, or a placement Anthropic
					// rejects). Inline in place so the cache anchor stays inside `messages`
					// instead of collapsing the prefix from the system block. The override goes
					// first: effort applies "from the next user turn on", so the reply to the
					// reminder turn already runs at the new level, as the native item would.
					if trimInlineJoin {
						trimUserTurnTail(anthropicMessages)
					}
					appendEffortOnly()
					if inlined := inlineMidConversationSystem(content); inlined != nil {
						anthropicMessages = append(anthropicMessages, *inlined)
					}
				default:
					// Leading system run, or a non-Anthropic model: hoist (historical behavior).
					systemContent = appendToSystemContent(systemContent, *content)
					appendEffortOnly()
				}
				continue
			}

			// If there are pending reasoning blocks and this is a user message,
			// flush them into a separate assistant message first
			// (thinking blocks can only appear in assistant messages in Anthropic)
			if len(pendingReasoningContentBlocks) > 0 && (msg.Role == nil || *msg.Role == schemas.ResponsesInputMessageRoleUser) {
				// Copy the pending reasoning content blocks
				copied := make([]AnthropicContentBlock, len(pendingReasoningContentBlocks))
				copy(copied, pendingReasoningContentBlocks)
				assistantReasoningMsg := AnthropicMessage{
					Role: AnthropicMessageRoleAssistant,
					Content: AnthropicContent{
						ContentBlocks: copied,
					},
				}
				anthropicMessages = append(anthropicMessages, assistantReasoningMsg)
				pendingReasoningContentBlocks = nil
			}

			// Regular user/assistant message
			anthropicMsg := convertBifrostMessageToAnthropicMessage(caps, &msg, &pendingReasoningContentBlocks)
			if anthropicMsg != nil {
				anthropicMessages = append(anthropicMessages, *anthropicMsg)
				// Register any tool_use ids carried on a regular assistant message so
				// later tool_result blocks referencing them are not treated as orphans.
				for _, b := range anthropicMsg.Content.ContentBlocks {
					if (b.Type == AnthropicContentBlockTypeToolUse || b.Type == AnthropicContentBlockTypeServerToolUse) && b.ID != nil {
						knownToolUseIDs[*b.ID] = true
						if b.ToolsetName != nil {
							toolsetNameByToolUseID[*b.ID] = *b.ToolsetName
						}
					}
				}
				seenConversation = true
			}

		case schemas.ResponsesMessageTypeReasoning:
			// Flush any pending tool results before processing reasoning
			flushPendingToolResults()

			// Handle reasoning as thinking content
			reasoningBlocks := convertBifrostReasoningToAnthropicThinking(ctx, &msg, caps.Provider(), caps.Model(), bridgedFromChat)
			if len(pendingReasoningContentBlocks) == 0 {
				pendingThroughThinking = 0
			}
			pendingReasoningContentBlocks = append(pendingReasoningContentBlocks, reasoningBlocks...)
			// An item's thinking comes before its encrypted content, which stays with it.
			if len(reasoningBlocks) > 0 && reasoningBlocks[0].Type == AnthropicContentBlockTypeThinking {
				pendingThroughThinking = len(pendingReasoningContentBlocks)
			}

		case schemas.ResponsesMessageTypeFunctionCall:
			// Flush any pending tool results before processing function calls
			flushPendingToolResults()

			// When thinking blocks exist, they MUST come first before tool_use blocks
			// If we have pending reasoning blocks, we need to prepend them to the assistant message
			if currentAssistantMessage == nil {
				currentAssistantMessage = &AnthropicMessage{
					Role: AnthropicMessageRoleAssistant,
				}
			}

			queuePendingReasoning()

			toolUseBlock := convertBifrostFunctionCallToAnthropicToolUse(ctx, &msg)
			if toolUseBlock != nil {
				// If there was a previous assistant message (text only) that was just added,
				// and we have no pending tool calls yet, we should merge the tool call into it.
				// This handles the case where an assistant text message precedes tool calls.
				if len(pendingToolCalls) == 0 && len(anthropicMessages) > 0 {
					lastMsgIdx := len(anthropicMessages) - 1
					lastMsg := &anthropicMessages[lastMsgIdx]

					// Check if the last message is an assistant message that could have text
					if lastMsg.Role == AnthropicMessageRoleAssistant {
						hasToolUse := false
						for _, block := range lastMsg.Content.ContentBlocks {
							if block.Type == AnthropicContentBlockTypeToolUse {
								hasToolUse = true
								break
							}
						}
						// If the last assistant message has no tool_use blocks, merge the tool call into it
						if !hasToolUse {
							// Copy existing content blocks and append the tool_use
							existingBlocks := lastMsg.Content.ContentBlocks
							existingBlocks = append(existingBlocks, *toolUseBlock)
							lastMsg.Content = AnthropicContent{
								ContentBlocks: existingBlocks,
							}
							// Track the tool call ID
							if currentToolCallIDs == nil {
								currentToolCallIDs = make(map[string]bool)
							}
							if toolUseBlock.ID != nil {
								currentToolCallIDs[*toolUseBlock.ID] = true
								if toolUseBlock.ToolsetName != nil {
									toolsetNameByToolUseID[*toolUseBlock.ID] = *toolUseBlock.ToolsetName
								}
							}
							// Use this message as the current one for subsequent tool calls
							pendingToolCalls = lastMsg.Content.ContentBlocks
							anthropicMessages = anthropicMessages[:lastMsgIdx] // Remove it, will be re-added on flush
							currentAssistantMessage = lastMsg
							continue
						}
					}
				}

				pendingToolCalls = append(pendingToolCalls, *toolUseBlock)

				// Track the tool call ID for matching with tool results
				if currentToolCallIDs == nil {
					currentToolCallIDs = make(map[string]bool)
				}
				if toolUseBlock.ID != nil {
					currentToolCallIDs[*toolUseBlock.ID] = true
					if toolUseBlock.ToolsetName != nil {
						toolsetNameByToolUseID[*toolUseBlock.ID] = *toolUseBlock.ToolsetName
					}
				}
			}

		case schemas.ResponsesMessageTypeFunctionCallOutput:
			// Flush any pending tool calls first before processing tool results (with tracking)
			flushPendingToolCallsWithTracking()

			// Accumulate tool result blocks - they will be merged into a single user message
			// This is required because Anthropic/Bedrock expect all tool results for parallel
			// tool calls to be in the same user message, in the same order as the tool calls
			toolResultBlock := convertBifrostFunctionCallOutputToAnthropicToolResultBlock(&msg)
			if toolResultBlock != nil {
				pendingToolResultBlocks = append(pendingToolResultBlocks, *toolResultBlock)
			}

		case schemas.ResponsesMessageTypeItemReference:
			// Flush any pending tool results before processing item reference
			flushPendingToolResults()

			// Handle item reference as regular text message
			referenceMsg := convertBifrostItemReferenceToAnthropicMessage(&msg)
			if referenceMsg != nil {
				anthropicMessages = append(anthropicMessages, *referenceMsg)
			}

		case schemas.ResponsesMessageTypeComputerCall:
			// Flush any pending tool results before processing computer calls
			flushPendingToolResults()

			// Start accumulating computer tool calls for assistant message
			if currentAssistantMessage == nil {
				currentAssistantMessage = &AnthropicMessage{
					Role: AnthropicMessageRoleAssistant,
				}
			}

			queuePendingReasoning()

			computerToolUseBlocks := convertBifrostComputerCallToAnthropicToolUse(&msg)
			for i, computerToolUseBlock := range computerToolUseBlocks {
				pendingToolCalls = append(pendingToolCalls, computerToolUseBlock)

				// Track the tool call ID for matching with tool results
				if currentToolCallIDs == nil {
					currentToolCallIDs = make(map[string]bool)
				}
				if computerToolUseBlock.ID != nil {
					currentToolCallIDs[*computerToolUseBlock.ID] = true
					if last := computerToolUseBlocks[len(computerToolUseBlocks)-1]; i < len(computerToolUseBlocks)-1 && last.ID != nil {
						computerCallFillerIDs[*last.ID] = append(computerCallFillerIDs[*last.ID], *computerToolUseBlock.ID)
					}
				}
			}

		case schemas.ResponsesMessageTypeMCPCall:
			// Check if this is a tool use (from assistant) or tool result (from user)
			if msg.ResponsesToolMessage != nil {
				if msg.ResponsesToolMessage.Name != nil {
					// Flush any pending tool results before processing MCP calls
					flushPendingToolResults()

					// This is a tool use call (assistant calling a tool)
					if currentAssistantMessage == nil {
						currentAssistantMessage = &AnthropicMessage{
							Role: AnthropicMessageRoleAssistant,
						}
					}

					queuePendingReasoning()

					mcpToolUseBlock := convertBifrostMCPCallToAnthropicToolUse(&msg)
					if mcpToolUseBlock != nil {
						pendingToolCalls = append(pendingToolCalls, *mcpToolUseBlock)

						// Track the tool call ID for matching with tool results
						if currentToolCallIDs == nil {
							currentToolCallIDs = make(map[string]bool)
						}
						if mcpToolUseBlock.ID != nil {
							currentToolCallIDs[*mcpToolUseBlock.ID] = true
						}
					}
				} else if msg.ResponsesToolMessage.CallID != nil {
					// This is a tool result (user providing result of tool execution)
					// Accumulate with other tool results
					mcpToolResultBlock := convertBifrostMCPCallOutputToAnthropicToolResultBlock(&msg)
					if mcpToolResultBlock != nil {
						pendingToolResultBlocks = append(pendingToolResultBlocks, *mcpToolResultBlock)
					}
				}
			}

		case schemas.ResponsesMessageTypeMCPApprovalRequest:
			// Flush any pending tool results before processing MCP approval requests
			flushPendingToolResults()

			// MCP approval request is OpenAI-specific for human-in-the-loop workflows
			// Convert to Anthropic's mcp_tool_use format (same as regular MCP calls)
			if currentAssistantMessage == nil {
				currentAssistantMessage = &AnthropicMessage{
					Role: AnthropicMessageRoleAssistant,
				}
			}

			queuePendingReasoning()

			mcpApprovalBlock := convertBifrostMCPApprovalToAnthropicToolUse(&msg)
			if mcpApprovalBlock != nil {
				pendingToolCalls = append(pendingToolCalls, *mcpApprovalBlock)

				// Track the tool call ID for matching with tool results
				if currentToolCallIDs == nil {
					currentToolCallIDs = make(map[string]bool)
				}
				if mcpApprovalBlock.ID != nil {
					currentToolCallIDs[*mcpApprovalBlock.ID] = true
				}
			}

		case schemas.ResponsesMessageTypeWebSearchCall:
			// Flush any pending tool results before processing web search calls
			flushPendingToolResults()

			// Web search calls need special handling: create server_tool_use + web_search_tool_result blocks
			webSearchBlocks := convertBifrostWebSearchCallToAnthropicBlocks(&msg)
			if len(webSearchBlocks) > 0 {
				// For web search, we create both server_tool_use and web_search_tool_result
				// These should appear in an assistant message
				if currentAssistantMessage == nil {
					currentAssistantMessage = &AnthropicMessage{
						Role: AnthropicMessageRoleAssistant,
					}
				}

				queuePendingReasoning()

				// Add the web search blocks (server_tool_use + web_search_tool_result)
				pendingToolCalls = append(pendingToolCalls, webSearchBlocks...)

				// Track the tool call ID for the server_tool_use block (first block)
				if len(webSearchBlocks) > 0 && webSearchBlocks[0].ID != nil {
					if currentToolCallIDs == nil {
						currentToolCallIDs = make(map[string]bool)
					}
					currentToolCallIDs[*webSearchBlocks[0].ID] = true
				}
			}

		case schemas.ResponsesMessageTypeAdvisorCall:
			// Advisor calls, like web search, emit a server_tool_use + result
			// pair that lives inside the assistant message.
			flushPendingToolResults()
			advisorBlocks := convertBifrostAdvisorCallToAnthropicBlocks(&msg)
			if len(advisorBlocks) > 0 {
				if currentAssistantMessage == nil {
					currentAssistantMessage = &AnthropicMessage{
						Role: AnthropicMessageRoleAssistant,
					}
				}
				queuePendingReasoning()
				pendingToolCalls = append(pendingToolCalls, advisorBlocks...)
				if advisorBlocks[0].ID != nil {
					if currentToolCallIDs == nil {
						currentToolCallIDs = make(map[string]bool)
					}
					currentToolCallIDs[*advisorBlocks[0].ID] = true
				}
			}

		case schemas.ResponsesMessageTypeToolSearchCall:
			// tool_search calls, like web search/advisor, emit a server_tool_use +
			// result pair (carrying the discovered tool_references) that lives inside
			// the assistant message, so a follow-up turn keeps the search context.
			flushPendingToolResults()
			toolSearchBlocks := convertBifrostToolSearchCallToAnthropicBlocks(&msg)
			if len(toolSearchBlocks) > 0 {
				if currentAssistantMessage == nil {
					currentAssistantMessage = &AnthropicMessage{
						Role: AnthropicMessageRoleAssistant,
					}
				}
				queuePendingReasoning()
				pendingToolCalls = append(pendingToolCalls, toolSearchBlocks...)
				if toolSearchBlocks[0].ID != nil {
					if currentToolCallIDs == nil {
						currentToolCallIDs = make(map[string]bool)
					}
					currentToolCallIDs[*toolSearchBlocks[0].ID] = true
				}
			}

		case schemas.ResponsesMessageTypeCodeInterpreterCall:
			// Code execution calls, like web search/advisor, emit a server_tool_use +
			// *_code_execution_tool_result pair inside the assistant message.
			flushPendingToolResults()
			codeExecBlocks := convertBifrostCodeExecCallToAnthropicBlocks(&msg)
			if len(codeExecBlocks) > 0 {
				if currentAssistantMessage == nil {
					currentAssistantMessage = &AnthropicMessage{
						Role: AnthropicMessageRoleAssistant,
					}
				}
				queuePendingReasoning()
				pendingToolCalls = append(pendingToolCalls, codeExecBlocks...)
				if codeExecBlocks[0].ID != nil {
					if currentToolCallIDs == nil {
						currentToolCallIDs = make(map[string]bool)
					}
					currentToolCallIDs[*codeExecBlocks[0].ID] = true
				}
			}

		case schemas.ResponsesMessageTypeWebFetchCall:
			flushPendingToolResults()
			webFetchBlocks := convertBifrostWebFetchCallToAnthropicBlocks(&msg)
			if len(webFetchBlocks) > 0 {
				if currentAssistantMessage == nil {
					currentAssistantMessage = &AnthropicMessage{
						Role: AnthropicMessageRoleAssistant,
					}
				}
				queuePendingReasoning()
				pendingToolCalls = append(pendingToolCalls, webFetchBlocks...)
				if webFetchBlocks[0].ID != nil {
					if currentToolCallIDs == nil {
						currentToolCallIDs = make(map[string]bool)
					}
					currentToolCallIDs[*webFetchBlocks[0].ID] = true
				}
			}

		// Handle other tool call types that are not natively supported by Anthropic
		case schemas.ResponsesMessageTypeFileSearchCall,
			schemas.ResponsesMessageTypeLocalShellCall,
			schemas.ResponsesMessageTypeShellCall,
			schemas.ResponsesMessageTypeApplyPatchCall,
			schemas.ResponsesMessageTypeCustomToolCall,
			schemas.ResponsesMessageTypeImageGenerationCall:
			// Flush any pending tool results and calls before processing unsupported tool calls
			flushPendingToolResults()
			flushPendingToolCallsWithTracking()

			// Convert unsupported tool calls to regular text messages
			unsupportedToolMsg := convertBifrostUnsupportedToolCallToAnthropicMessage(&msg, msgType)
			if unsupportedToolMsg != nil {
				// Thinking must lead the assistant turn it explains.
				if len(pendingReasoningContentBlocks) > 0 {
					blocks := make([]AnthropicContentBlock, 0, len(pendingReasoningContentBlocks)+len(unsupportedToolMsg.Content.ContentBlocks))
					blocks = append(append(blocks, pendingReasoningContentBlocks...), unsupportedToolMsg.Content.ContentBlocks...)
					unsupportedToolMsg.Content.ContentBlocks = blocks
					pendingReasoningContentBlocks = nil
				}
				anthropicMessages = append(anthropicMessages, *unsupportedToolMsg)
			}

		case schemas.ResponsesMessageTypeComputerCallOutput:
			// Flush any pending tool calls first before processing tool results (with tracking)
			flushPendingToolCallsWithTracking()

			// Accumulate computer call output with other tool results
			computerResultBlock := convertBifrostComputerCallOutputToAnthropicToolResultBlock(&msg)
			if computerResultBlock != nil {
				for _, fillerID := range computerCallFillerIDs[*computerResultBlock.ToolUseID] {
					pendingToolResultBlocks = append(pendingToolResultBlocks, AnthropicContentBlock{
						Type:      AnthropicContentBlockTypeToolResult,
						ToolUseID: schemas.Ptr(fillerID),
						Content:   &AnthropicContent{ContentStr: schemas.Ptr("ok")},
					})
				}
				pendingToolResultBlocks = append(pendingToolResultBlocks, *computerResultBlock)
			}

		case schemas.ResponsesMessageTypeLocalShellCallOutput,
			schemas.ResponsesMessageTypeShellCallOutput,
			schemas.ResponsesMessageTypeApplyPatchCallOutput,
			schemas.ResponsesMessageTypeCustomToolCallOutput:
			flushPendingToolCallsWithTracking()

			// Held until the next flush so a later function_call_output still leads the turn.
			toolOutputMsg := convertBifrostToolOutputToAnthropicMessage(&msg)
			if toolOutputMsg != nil {
				pendingToolOutputTexts = append(pendingToolOutputTexts, *toolOutputMsg)
			}

		default:
			// Skip unknown message types or log them for debugging
			continue
		}
	}

	// Flush any remaining pending tool results
	flushPendingToolResults()

	// Flush any remaining pending tool calls (with tracking)
	flushPendingToolCallsWithTracking()

	// A response can end in thinking (a max_tokens stop after the model thought), and that
	// reasoning has no later item to join. It goes out last, after every committed block, so
	// the response keeps what the model produced in order. A request leaves it out: a
	// replayed turn may not end in thinking. Signature-only items after the answer's text
	// carry no thinking and would end the answer in redacted_thinking, so they are left out,
	// as the stream drops them. Encrypted content stays with the thinking of its own item.
	if !isRequestMessage && len(pendingReasoningContentBlocks) > pendingThroughThinking && hasAnthropicText(anthropicMessages) {
		pendingReasoningContentBlocks = pendingReasoningContentBlocks[:pendingThroughThinking]
	}
	if !isRequestMessage && len(pendingReasoningContentBlocks) > 0 {
		anthropicMessages = append(anthropicMessages, AnthropicMessage{
			Role:    AnthropicMessageRoleAssistant,
			Content: AnthropicContent{ContentBlocks: pendingReasoningContentBlocks},
		})
		pendingReasoningContentBlocks = nil
	}

	if midConvSystemSupported {
		anthropicMessages = enforceMidConversationSystemPlacement(anthropicMessages, trimInlineJoin)
	}

	// Trim trailing whitespace from the last assistant message
	// ContentStr is converted to a single text ContentBlock during message conversion
	// so we trim the text of that block instead.
	lastMsgIndex := len(anthropicMessages) - 1
	if isRequestMessage && lastMsgIndex >= 0 && anthropicMessages[lastMsgIndex].Role == AnthropicMessageRoleAssistant {
		blocks := anthropicMessages[lastMsgIndex].Content.ContentBlocks
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Type == AnthropicContentBlockTypeText && blocks[j].Text != nil {
				anthropicMessages[lastMsgIndex].Content.ContentBlocks[j].Text = schemas.Ptr(strings.TrimRight(*blocks[j].Text, " \n\r\t"))
				break
			}
		}
	}

	return anthropicMessages, systemContent
}

// hasAnthropicText reports whether any of messages holds non-empty text, as a string or a text block.
func hasAnthropicText(messages []AnthropicMessage) bool {
	for _, message := range messages {
		if message.Content.ContentStr != nil && *message.Content.ContentStr != "" {
			return true
		}
		for _, block := range message.Content.ContentBlocks {
			if block.Type == AnthropicContentBlockTypeText && block.Text != nil && *block.Text != "" {
				return true
			}
		}
	}
	return false
}

// Helper function to convert Anthropic system content to Bifrost messages
func convertAnthropicSystemToBifrostMessages(systemContent *AnthropicContent) []schemas.ResponsesMessage {
	var bifrostMessages []schemas.ResponsesMessage

	if systemContent.ContentStr != nil && *systemContent.ContentStr != "" {
		bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
			Content: &schemas.ResponsesMessageContent{
				ContentStr: systemContent.ContentStr,
			},
		})
	} else if systemContent.ContentBlocks != nil {
		contentBlocks := []schemas.ResponsesMessageContentBlock{}
		for _, block := range systemContent.ContentBlocks {
			if block.Text != nil { // System messages will only have text content
				contentBlocks = append(contentBlocks, schemas.ResponsesMessageContentBlock{
					Type:         schemas.ResponsesInputMessageContentBlockTypeText,
					Text:         block.Text,
					CacheControl: block.CacheControl,
				})
			}
		}
		if len(contentBlocks) > 0 {
			bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: contentBlocks,
				},
			})
		}
	}

	return bifrostMessages
}

// Helper function to convert a single Anthropic message to Bifrost messages
func convertSingleAnthropicMessageToBifrostMessages(ctx *schemas.BifrostContext, msg *AnthropicMessage, isOutputMessage bool, structuredOutputToolName string, preserveThinkingOrder bool) []schemas.ResponsesMessage {
	// Determine if this message should use output types based on role
	// Assistant messages in conversation history should use output_text
	isOutput := isOutputMessage || msg.Role == AnthropicMessageRoleAssistant

	// Handle text content (simple case)
	if msg.Content.ContentStr != nil {
		roleVal := schemas.ResponsesMessageRoleType(msg.Role)
		bifrostMsg := schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: &roleVal,
			Content: &schemas.ResponsesMessageContent{
				ContentStr: msg.Content.ContentStr,
			},
		}
		if isOutput {
			// Replayed assistant items need status on strict OpenAI-compatible
			// validators (Bedrock Mantle, #7074), same as the block-content paths.
			bifrostMsg.Status = schemas.Ptr("completed")
		}
		return attachPerMessageEffort(msg, []schemas.ResponsesMessage{bifrostMsg})
	}

	// Handle content blocks
	if msg.Content.ContentBlocks != nil {
		roleVal := schemas.ResponsesMessageRoleType(msg.Role)
		converted := convertAnthropicContentBlocksToResponsesMessagesOrdered(ctx, msg.Content.ContentBlocks, &roleVal, isOutput, structuredOutputToolName, preserveThinkingOrder)
		if !isOutput {
			converted = mergeAdjacentUserInputMessages(converted)
		}
		return attachPerMessageEffort(msg, converted)
	}

	return attachPerMessageEffort(msg, nil)
}

// mergeAdjacentUserInputMessages folds consecutive input message items converted from one
// Anthropic user turn back into a single item. The block converters emit one item per text,
// image or document block, and egress maps items to messages one to one, so without this a
// three-block user turn went upstream as three user messages: the provider indexed its errors
// against messages the client never sent, and OpenAI-shaped egresses saw the same split.
// Only items from the same turn are merged; tool results, compaction and fallback items
// (which carry a type other than message, or an ID) stay where they are, so block order holds.
func mergeAdjacentUserInputMessages(msgs []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	if len(msgs) < 2 {
		return msgs
	}
	merged := msgs[:1]
	for i := 1; i < len(msgs); i++ {
		last := &merged[len(merged)-1]
		if isMergeableUserInputMessage(last) && isMergeableUserInputMessage(&msgs[i]) {
			last.Content.ContentBlocks = append(last.Content.ContentBlocks, msgs[i].Content.ContentBlocks...)
			continue
		}
		merged = append(merged, msgs[i])
	}
	return merged
}

// isMergeableUserInputMessage reports whether an item is a plain user message holding content
// blocks, the only shape mergeAdjacentUserInputMessages folds together.
func isMergeableUserInputMessage(msg *schemas.ResponsesMessage) bool {
	return msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeMessage &&
		msg.Role != nil && *msg.Role == schemas.ResponsesInputMessageRoleUser &&
		msg.ID == nil && msg.Status == nil && msg.OutputConfig == nil &&
		msg.Content != nil && msg.Content.ContentStr == nil && len(msg.Content.ContentBlocks) > 0
}

// attachPerMessageEffort carries an Anthropic per-message output_config (beta
// mid-conversation-output-config-2026-07-01) onto the neutral system item. The effort-only
// form has an empty content array and converts to no item at all, so one is synthesized
// with empty content; a system message that also carries text keeps its converted item and
// gains the override on it. Only role:"system" is documented to carry the field.
func attachPerMessageEffort(msg *AnthropicMessage, converted []schemas.ResponsesMessage) []schemas.ResponsesMessage {
	if msg.Role != AnthropicMessageRoleSystem || msg.OutputConfig == nil || msg.OutputConfig.Effort == nil {
		return converted
	}
	if len(converted) == 0 {
		converted = []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleSystem),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{}},
		}}
	}
	converted[0].OutputConfig = &schemas.ResponsesMessageOutputConfig{Effort: schemas.Ptr(*msg.OutputConfig.Effort)}
	return converted
}

// Helper function to convert a single Anthropic message to Bifrost messages, grouping text and tool calls
// This keeps assistant messages with mixed text and tool_use blocks together
func convertSingleAnthropicMessageToBifrostMessagesGrouped(msg *AnthropicMessage, isOutputMessage bool, structuredOutputToolName string) []schemas.ResponsesMessage {
	// Determine if this message should use output types based on role
	// Assistant messages in conversation history should use output_text
	isOutput := isOutputMessage || msg.Role == AnthropicMessageRoleAssistant

	// Handle text content (simple case)
	if msg.Content.ContentStr != nil {
		roleVal := schemas.ResponsesMessageRoleType(msg.Role)
		bifrostMsg := schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: &roleVal,
			Content: &schemas.ResponsesMessageContent{
				ContentStr: msg.Content.ContentStr,
			},
		}
		if isOutput {
			// Replayed assistant items need status on strict OpenAI-compatible
			// validators (Bedrock Mantle, #7074), same as the block-content paths.
			bifrostMsg.Status = schemas.Ptr("completed")
		}
		return attachPerMessageEffort(msg, []schemas.ResponsesMessage{bifrostMsg})
	}

	// Handle content blocks with grouping for text and tool calls
	if msg.Content.ContentBlocks != nil {
		roleVal := schemas.ResponsesMessageRoleType(msg.Role)
		converted := convertAnthropicContentBlocksToResponsesMessagesGrouped(msg.Content.ContentBlocks, &roleVal, isOutput)
		if !isOutput {
			converted = mergeAdjacentUserInputMessages(converted)
		}
		return attachPerMessageEffort(msg, converted)
	}

	return attachPerMessageEffort(msg, nil)
}

// anthropicToolUseBlockToResponsesMessage converts one tool_use / server_tool_use /
// mcp_tool_use block into the Responses item it maps to. Extracted so the grouped
// converter can emit tool calls at the position they occupied in the turn instead of
// replaying them all from a buffer at the end (see flushPendingToolUses).
func anthropicToolUseBlockToResponsesMessage(toolBlock *AnthropicContentBlock, isOutputMessage bool) schemas.ResponsesMessage {
	bifrostMsg := schemas.ResponsesMessage{
		Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
		Status:       schemas.Ptr("completed"),
		CacheControl: toolBlock.CacheControl,
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:      toolBlock.ID,
			Name:        toolBlock.Name,
			ToolsetName: toolBlock.ToolsetName,
		},
	}
	if isOutputMessage {
		bifrostMsg.ID = schemas.Ptr("fc_" + schemas.GetRandomString(50))
	}

	// Check for computer tool use
	if toolBlock.Name != nil && *toolBlock.Name == string(AnthropicToolNameComputer) {
		bifrostMsg.Type = schemas.Ptr(schemas.ResponsesMessageTypeComputerCall)
		bifrostMsg.ResponsesToolMessage.Name = nil
		if isOutputMessage {
			// OpenAI rejects a computer_call whose id does not begin with "cu".
			bifrostMsg.ID = schemas.Ptr("cu_" + schemas.GetRandomString(50))
		}
		var inputMap map[string]interface{}
		if err := sonic.Unmarshal(toolBlock.Input, &inputMap); err == nil {
			setResponsesComputerCallAction(bifrostMsg.ResponsesToolMessage, convertAnthropicToResponsesComputerAction(inputMap))
		}
	} else if toolBlock.Type == AnthropicContentBlockTypeServerToolUse && toolBlock.Name != nil && *toolBlock.Name == string(AnthropicToolNameWebSearch) {
		// Client tool_use blocks may reuse the web_search / web_fetch names; only
		// server_tool_use blocks are Anthropic's server tools.
		bifrostMsg.Type = schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall)
		bifrostMsg.ResponsesToolMessage.Name = nil
		if q := providerUtils.GetJSONField(toolBlock.Input, "query"); q.Exists() && q.Type == gjson.String {
			query := q.Str
			bifrostMsg.ResponsesToolMessage.Action = &schemas.ResponsesToolMessageActionStruct{
				ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
					Type:    "search",
					Query:   schemas.Ptr(query),
					Queries: []string{query},
				},
			}
		}
	} else if toolBlock.Type == AnthropicContentBlockTypeServerToolUse && toolBlock.Name != nil && *toolBlock.Name == string(AnthropicToolNameWebFetch) {
		bifrostMsg.Type = schemas.Ptr(schemas.ResponsesMessageTypeWebFetchCall)
		bifrostMsg.ResponsesToolMessage.Name = nil
		if u := providerUtils.GetJSONField(toolBlock.Input, "url"); u.Exists() && u.Type == gjson.String {
			bifrostMsg.ResponsesToolMessage.Action = &schemas.ResponsesToolMessageActionStruct{
				ResponsesWebFetchToolCallAction: &schemas.ResponsesWebFetchToolCallAction{
					URL: u.Str,
				},
			}
		}
	} else {
		if len(toolBlock.Input) > 0 {
			bifrostMsg.ResponsesToolMessage.Arguments = schemas.Ptr(string(toolBlock.Input))
		}
	}

	return bifrostMsg
}

// Helper function to convert Anthropic content blocks to Bifrost ResponsesMessages, grouping text and tool_use blocks
func convertAnthropicContentBlocksToResponsesMessagesGrouped(contentBlocks []AnthropicContentBlock, role *schemas.ResponsesMessageRoleType, isOutputMessage bool) []schemas.ResponsesMessage {
	if item, ok := systemToolChangeItem(contentBlocks, role); ok {
		return item
	}
	var bifrostMessages []schemas.ResponsesMessage
	var accumulatedTextContent []schemas.ResponsesMessageContentBlock
	var pendingToolUseBlocks []*AnthropicContentBlock // Accumulate tool_use blocks
	// reasoningIndexByID maps a recovered OpenAI reasoning item id to the index
	// of the message already appended for it in bifrostMessages. A thinking
	// block and its paired redacted_thinking block carry the same embedded id
	// (egress always emits the thinking block first), so a later
	// redacted_thinking with a matching id merges into that message instead of
	// appending a second one with a duplicate id.
	reasoningIndexByID := map[string]int{}

	// Consecutive text blocks coalesce into one message item, and consecutive
	// tool_use blocks stay grouped -- that is what "grouped" means here. But the
	// runs must be flushed the moment a block of another kind arrives, so the
	// emitted items keep the order the client sent.
	//
	// Buffering both runs to the end of the turn (as this used to) reorders an
	// interleaved-thinking turn: [thinking, text, tool_use, thinking, text, tool_use]
	// came out as [reasoning, reasoning, message, function_call, function_call],
	// moving the second thinking block in front of the tool call it was produced
	// after. Anthropic drops the "assistant turn begins with a thinking block" rule
	// for adaptive thinking, so that relocation is a modification of a signed block,
	// not a normalization -- and Bedrock rejects the replay for it (issue #6342).
	flushAccumulatedText := func() {
		if len(accumulatedTextContent) == 0 {
			return
		}
		if isOutputMessage {
			bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
				ID:     schemas.Ptr("msg_" + schemas.GetRandomString(50)),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:   role,
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: accumulatedTextContent,
				},
			})
		}
		accumulatedTextContent = nil
	}
	flushPendingToolUses := func() {
		for _, toolBlock := range pendingToolUseBlocks {
			bifrostMessages = append(bifrostMessages, anthropicToolUseBlockToResponsesMessage(toolBlock, isOutputMessage))
		}
		pendingToolUseBlocks = nil
	}

	// Process content blocks
	for _, block := range contentBlocks {
		// Close off whichever run this block is not part of, so both land in
		// wire order relative to each other and to every other block type.
		if block.Type != AnthropicContentBlockTypeText {
			flushAccumulatedText()
		}
		switch block.Type {
		case AnthropicContentBlockTypeToolUse,
			AnthropicContentBlockTypeServerToolUse,
			AnthropicContentBlockTypeMCPToolUse:
			// still inside the tool_use run
		default:
			flushPendingToolUses()
		}

		switch block.Type {
		case AnthropicContentBlockTypeText:
			if block.Text != nil {
				if isOutputMessage {
					// For output messages, accumulate text blocks (don't emit immediately)
					accumulatedTextContent = append(accumulatedTextContent, schemas.ResponsesMessageContentBlock{
						Type: schemas.ResponsesOutputMessageContentTypeText,
						Text: block.Text,
						ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
						},
					})
				} else {
					// For input messages, emit text immediately as separate message.
					// input_text, not output_text: the Responses API matches `input`
					// against a union of input-item variants, and an output-side block on
					// a user message matches none of them ("Invalid 'input': value did not
					// match any expected variant"). Annotations and logprobs are
					// output-only for the same reason. Mirrors the ungrouped converter.
					bifrostMsg := schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: role,
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type:         schemas.ResponsesInputMessageContentBlockTypeText,
									Text:         block.Text,
									CacheControl: block.CacheControl,
								},
							},
						},
					}
					bifrostMessages = append(bifrostMessages, bifrostMsg)
				}
			}

		case AnthropicContentBlockTypeImage:
			// Don't emit accumulated text or tool_use blocks for images
			if block.Source != nil && block.Source.SourceObj != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesImageBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}

		case AnthropicContentBlockTypeDocument:
			// Handle document blocks similar to images
			if block.Source != nil && block.Source.SourceObj != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesDocumentBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}

		case AnthropicContentBlockTypeContainerUpload:
			if block.FileID != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesContainerUploadBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}

		case AnthropicContentBlockTypeThinking:
			if block.Thinking != nil {
				id := new("rs_" + schemas.GetRandomString(50))
				var recoveredID *string
				signature := block.Signature
				if signature != nil {
					if extractedID, rest, ok := providerUtils.ExtractReasoningItemID(*signature); ok {
						id = extractedID
						recoveredID = extractedID
						signature = &rest
					}
				}
				bifrostMsg := schemas.ResponsesMessage{
					ID:          id,
					RecoveredID: recoveredID != nil,
					Type:        new(schemas.ResponsesMessageTypeReasoning),
					Role:        role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
								Text:      block.Thinking,
								Signature: signature,
							},
						},
					},
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
				if recoveredID != nil {
					reasoningIndexByID[*recoveredID] = len(bifrostMessages) - 1
				}
			}

		case AnthropicContentBlockTypeRedactedThinking:
			// Handle redacted thinking (encrypted content)
			if block.Data != nil {
				encryptedContent := *block.Data
				id := new("rs_" + schemas.GetRandomString(50))
				var recoveredID *string
				if extractedID, rest, ok := providerUtils.ExtractReasoningItemID(*block.Data); ok {
					id = extractedID
					recoveredID = extractedID
					encryptedContent = rest
				} else {
					encryptedContent = providerUtils.LabelClaudeRedactedData(encryptedContent)
				}
				if recoveredID != nil {
					if idx, found := reasoningIndexByID[*recoveredID]; found {
						// Same OpenAI reasoning item as an already-emitted thinking
						// message -- merge the encrypted half into it instead of
						// appending a second message with a duplicate id.
						bifrostMessages[idx].ResponsesReasoning = &schemas.ResponsesReasoning{
							Summary:          []schemas.ResponsesReasoningSummary{},
							EncryptedContent: &encryptedContent,
						}
						continue
					}
				}
				bifrostMsg := schemas.ResponsesMessage{
					ID:          id,
					RecoveredID: recoveredID != nil,
					Type:        new(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          []schemas.ResponsesReasoningSummary{},
						EncryptedContent: &encryptedContent,
					},
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
				if recoveredID != nil {
					reasoningIndexByID[*recoveredID] = len(bifrostMessages) - 1
				}
			}

		case AnthropicContentBlockTypeToolUse:
			// Accumulate tool_use blocks to group them together
			if block.ID != nil && block.Name != nil {
				blockCopy := block
				pendingToolUseBlocks = append(pendingToolUseBlocks, &blockCopy)
			}

		case AnthropicContentBlockTypeToolResult:
			// Convert tool result to function call output message.
			//
			// `content` is OPTIONAL on an Anthropic tool_result block -- only `type`
			// and `tool_use_id` are required (platform.claude.com/docs/en/api/messages,
			// ToolResultBlockParam). A void tool, a tool that returned nothing, and an
			// is_error result with no body all arrive with no `content` key.
			//
			// This used to gate the whole conversion on `block.Content != nil` and drop
			// those blocks silently. Anthropic and Bedrock Converse both carry tool
			// results on a user turn, so a dropped result deletes the user turn that
			// separated two assistant turns -- and Bedrock's merge-consecutive-same-role
			// pass then fuses every assistant turn into one, relocating each replayed
			// thinking block to a content index it never occupied. That is issue #6342:
			// a 15-message replay reaching Bedrock as [user, assistant(19 blocks)] and
			// coming back as a non-retryable "`thinking` ... blocks in the latest
			// assistant message cannot be modified".
			//
			// A missing body now behaves exactly like the already-supported empty-content
			// array: an output struct with no content, which Bedrock emits as
			// `"content": []` (required by ToolResultBlock, and already the shape the
			// empty-array path ships today).
			if block.ToolUseID != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					Status:       schemas.Ptr("completed"),
					CacheControl: block.CacheControl,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:      block.ToolUseID,
						ToolsetName: block.ToolsetName,
					},
				}
				// Initialize the nested struct before any writes
				bifrostMsg.ResponsesToolMessage.Output = &schemas.ResponsesToolMessageOutputStruct{}

				if block.Content == nil {
					// No body to convert; the is_error handling below still applies.
				} else if block.Content.ContentStr != nil {
					bifrostMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr = block.Content.ContentStr
				} else if block.Content.ContentBlocks != nil {
					var toolMsgContentBlocks []schemas.ResponsesMessageContentBlock
					for _, contentBlock := range block.Content.ContentBlocks {
						switch contentBlock.Type {
						case AnthropicContentBlockTypeText:
							if contentBlock.Text != nil {
								var blockType schemas.ResponsesMessageContentBlockType
								if isOutputMessage {
									blockType = schemas.ResponsesOutputMessageContentTypeText
								} else {
									blockType = schemas.ResponsesInputMessageContentBlockTypeText
								}
								toolMsgContentBlocks = append(toolMsgContentBlocks, schemas.ResponsesMessageContentBlock{
									Type:         blockType,
									Text:         contentBlock.Text,
									CacheControl: contentBlock.CacheControl,
								})
							}
						case AnthropicContentBlockTypeImage:
							if contentBlock.Source != nil && contentBlock.Source.SourceObj != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, contentBlock.toBifrostResponsesImageBlock())
							}
						case AnthropicContentBlockTypeDocument:
							// A tool returning a PDF (Claude Code's Read tool, for one)
							// nests a document block here. Dropping it leaves the
							// function_call_output with an empty content array, which
							// OpenAI rejects outright:
							// "Missing required parameter: 'input[N].content[0]'".
							if contentBlock.Source != nil && contentBlock.Source.SourceObj != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, contentBlock.toBifrostResponsesDocumentBlock())
							}
						case AnthropicContentBlockTypeToolReference:
							if contentBlock.ToolName != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, schemas.ResponsesMessageContentBlock{
									Type:     schemas.ResponsesInputMessageContentBlockTypeToolReference,
									ToolName: contentBlock.ToolName,
								})
							}
						}
					}
					bifrostMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks = toolMsgContentBlocks
				}
				// Handle is_error from Anthropic
				if block.IsError != nil && *block.IsError {
					bifrostMsg.Status = schemas.Ptr("incomplete")
				}

				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}

		case AnthropicContentBlockTypeServerToolUse:
			// A tool-search server_tool_use is not a client tool call. Accumulating it
			// turns it into a function_call on replay, which makes the caller return a
			// tool_result for a srvtoolu_ id — Anthropic rejects that outright.
			if block.ID != nil && block.Name != nil && isAnthropicToolSearchToolName(*block.Name) {
				// The run-flush switch above keeps every server_tool_use inside the
				// tool_use run, so flush it here to keep wire order against this item.
				flushPendingToolUses()
				bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
					ID:     block.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    block.ID,
						Name:      block.Name,
						Arguments: anthropicToolSearchArguments(block.Input),
					},
				})
				break
			}
			// Accumulate server tool use blocks
			if block.ID != nil && block.Name != nil {
				blockCopy := block
				pendingToolUseBlocks = append(pendingToolUseBlocks, &blockCopy)
			}

		case AnthropicContentBlockTypeToolSearchToolResult:
			// Fold the discovered tool references onto the matching tool_search_call.
			if block.ToolUseID != nil {
				attachToolSearchReferencesToCall(bifrostMessages, *block.ToolUseID, block)
			}

		case AnthropicContentBlockTypeMCPToolUse:
			// Accumulate MCP tool use blocks
			if block.ID != nil && block.Name != nil {
				blockCopy := block
				pendingToolUseBlocks = append(pendingToolUseBlocks, &blockCopy)
			}

		case AnthropicContentBlockTypeMCPToolResult:
			// Handle MCP tool results directly without flushing other blocks
			// MCP results will be emitted as separate messages

		case AnthropicContentBlockTypeWebSearchResult:
			// Find the corresponding web_search_call by tool_use_id and attach sources
			if block.ToolUseID != nil {
				attachWebSearchSourcesToCall(bifrostMessages, *block.ToolUseID, block, true)
			}
		}
	}

	// Flush whatever the last run left buffered.
	flushAccumulatedText()
	flushPendingToolUses()
	return bifrostMessages
}

// Helper function to convert Anthropic content blocks to Bifrost ResponsesMessages
func convertAnthropicContentBlocksToResponsesMessages(ctx *schemas.BifrostContext, contentBlocks []AnthropicContentBlock, role *schemas.ResponsesMessageRoleType, isOutputMessage bool, structuredOutputToolName string) []schemas.ResponsesMessage {
	return convertAnthropicContentBlocksToResponsesMessagesOrdered(ctx, contentBlocks, role, isOutputMessage, structuredOutputToolName, false)
}

// convertAnthropicContentBlocksToResponsesMessagesOrdered converts content blocks, and with
// preserveThinkingOrder emits each run of consecutive thinking blocks as its own reasoning item
// at the position it had in the turn. The default merges all thinking blocks into one item
// prepended to the turn, which relocates signed blocks of an interleaved-thinking turn and is
// rejected by Bedrock and Anthropic ("thinking blocks ... cannot be modified", issue #7768).

// isToolChangeBlock reports whether an Anthropic block is a mid-conversation tool change
// (tool_addition / tool_removal). These are only legal on role:"system" messages.
func isToolChangeBlock(t AnthropicContentBlockType) bool {
	return t == AnthropicContentBlockTypeToolAddition || t == AnthropicContentBlockTypeToolRemoval
}

// endsInServerToolResult reports whether an emitted assistant message ends in a server tool
// result block, the one assistant shape Anthropic accepts a mid-conversation system message
// after.
func endsInServerToolResult(content AnthropicContent) bool {
	blocks := content.ContentBlocks
	if len(blocks) == 0 {
		return false
	}
	switch blocks[len(blocks)-1].Type {
	case AnthropicContentBlockTypeWebSearchToolResult,
		AnthropicContentBlockTypeWebFetchToolResult,
		AnthropicContentBlockTypeCodeExecutionToolResult,
		AnthropicContentBlockTypeBashCodeExecutionToolResult,
		AnthropicContentBlockTypeTextEditorCodeExecutionToolResult,
		AnthropicContentBlockTypeToolSearchToolResult,
		AnthropicContentBlockTypeAdvisorToolResult,
		AnthropicContentBlockTypeMCPToolResult:
		return true
	}
	return false
}

// enforceMidConversationSystemPlacement inlines every native role:"system" run in msgs that
// breaks Anthropic's placement rule, which it rejects with "messages.N: role 'system' must
// follow a 'user' message ...". A run of consecutive system messages is one system section
// (Anthropic docs): it must follow a user message, or an assistant message ending in a server
// tool result, and must either end msgs or be followed by an assistant message.
//
// It judges the emitted messages rather than the input items, because an item's role does not
// say what lands next to it on the wire: a tool_use-led assistant reply arrives as a role-less
// function_call item, reasoning and tool calls merge into one assistant turn, and empty items
// emit nothing. Deciding on the input made the same reminder native while it was last and
// inlined once a reply followed it, which broke the cached prefix at that reminder every turn.
//
// An inlined member takes exactly the form the converter's inline branch gives it: the user
// text it joins is trimmed when trimJoin is set, an output_config override goes out first as an
// effort-only system message, and the text is wrapped by inlineMidConversationSystem
// (tool_addition / tool_removal blocks cannot ride a user turn and are dropped, as there).
// Effort-only members are exempt from placement and stay as they are. Returns msgs itself,
// without allocating, when every run is placed legally.
func enforceMidConversationSystemPlacement(msgs []AnthropicMessage, trimJoin bool) []AnthropicMessage {
	var out []AnthropicMessage // nil until the first run that must be inlined
	for i := 0; i < len(msgs); {
		if msgs[i].Role != AnthropicMessageRoleSystem {
			if out != nil {
				out = append(out, msgs[i])
			}
			i++
			continue
		}
		end := i
		for end < len(msgs) && msgs[end].Role == AnthropicMessageRoleSystem {
			end++
		}
		if midConvSystemRunPlaced(msgs, i, end) || !systemRunHasContent(msgs[i:end]) {
			if out != nil {
				out = append(out, msgs[i:end]...)
			}
			i = end
			continue
		}
		if out == nil {
			out = make([]AnthropicMessage, i, len(msgs)+end-i)
			copy(out, msgs[:i])
		}
		for _, m := range msgs[i:end] {
			if isEffortOnlySystemMessage(&m) {
				out = append(out, m)
				continue
			}
			if trimJoin {
				trimUserTurnTail(out)
			}
			if m.OutputConfig != nil {
				out = append(out, AnthropicMessage{
					Role:         AnthropicMessageRoleSystem,
					Content:      AnthropicContent{ContentBlocks: []AnthropicContentBlock{}},
					OutputConfig: m.OutputConfig,
				})
			}
			if inlined := inlineMidConversationSystem(&m.Content); inlined != nil {
				out = append(out, *inlined)
			}
		}
		i = end
	}
	if out == nil {
		return msgs
	}
	return out
}

// midConvSystemRunPlaced reports whether the system run msgs[start:end] meets both placement
// clauses. The run is maximal, so msgs[start-1] and msgs[end] are not system messages.
func midConvSystemRunPlaced(msgs []AnthropicMessage, start, end int) bool {
	if start == 0 {
		return false
	}
	switch prev := msgs[start-1]; prev.Role {
	case AnthropicMessageRoleUser:
	case AnthropicMessageRoleAssistant:
		if !endsInServerToolResult(prev.Content) {
			return false
		}
	default:
		return false
	}
	return end == len(msgs) || msgs[end].Role == AnthropicMessageRoleAssistant
}

// isEffortOnlySystemMessage reports whether a role:"system" message carries only a per-message
// output_config, the form exempt from the placement rule.
func isEffortOnlySystemMessage(m *AnthropicMessage) bool {
	return m.OutputConfig != nil && len(m.Content.ContentBlocks) == 0 &&
		(m.Content.ContentStr == nil || *m.Content.ContentStr == "")
}

// systemRunHasContent reports whether any member of a system run carries more than an
// output_config, i.e. whether the placement rule applies to the run at all.
func systemRunHasContent(run []AnthropicMessage) bool {
	for i := range run {
		if !isEffortOnlySystemMessage(&run[i]) {
			return true
		}
	}
	return false
}

// systemToolChangeItem converts a role:"system" message that carries at least one
// tool_addition / tool_removal block into a single neutral system item holding every block
// in content order (text blocks included, per the documented "tool set updated" shape).
// Anthropic processes the blocks in order and the message is the cache-anchoring unit, so
// the whole message is kept together rather than itemized per block the way text-only
// system messages are. Returns ok=false for every other message, leaving the regular
// converters untouched. Blocks with no neutral representation are dropped.
func systemToolChangeItem(contentBlocks []AnthropicContentBlock, role *schemas.ResponsesMessageRoleType) ([]schemas.ResponsesMessage, bool) {
	if role == nil || *role != schemas.ResponsesInputMessageRoleSystem {
		return nil, false
	}
	hasToolChange := false
	for _, block := range contentBlocks {
		if isToolChangeBlock(block.Type) {
			hasToolChange = true
			break
		}
	}
	if !hasToolChange {
		return nil, false
	}
	blocks := make([]schemas.ResponsesMessageContentBlock, 0, len(contentBlocks))
	for _, block := range contentBlocks {
		switch block.Type {
		case AnthropicContentBlockTypeToolAddition, AnthropicContentBlockTypeToolRemoval:
			if converted := convertAnthropicToolChangeBlockToBifrost(block); converted != nil {
				blocks = append(blocks, *converted)
			}
		case AnthropicContentBlockTypeText:
			if block.Text != nil {
				blocks = append(blocks, schemas.ResponsesMessageContentBlock{
					Type:         schemas.ResponsesInputMessageContentBlockTypeText,
					Text:         block.Text,
					CacheControl: block.CacheControl,
				})
			}
		}
	}
	if len(blocks) == 0 {
		return nil, true
	}
	return []schemas.ResponsesMessage{{
		Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role:    role,
		Content: &schemas.ResponsesMessageContent{ContentBlocks: blocks},
	}}, true
}

// convertAnthropicToolChangeBlockToBifrost maps one tool_addition / tool_removal block (or a
// compaction tool_changes entry, which has the same shape) to its neutral block. A block
// without a tool object has nothing to add or remove and yields nil.
func convertAnthropicToolChangeBlockToBifrost(block AnthropicContentBlock) *schemas.ResponsesMessageContentBlock {
	if block.Tool == nil {
		return nil
	}
	var blockType schemas.ResponsesMessageContentBlockType
	switch block.Type {
	case AnthropicContentBlockTypeToolAddition:
		blockType = schemas.ResponsesInputMessageContentBlockTypeToolAddition
	case AnthropicContentBlockTypeToolRemoval:
		blockType = schemas.ResponsesInputMessageContentBlockTypeToolRemoval
	default:
		return nil
	}
	target := &schemas.ResponsesToolChangeTarget{
		Type:       block.Tool.Type,
		Name:       block.Tool.Name,
		ServerName: block.Tool.ServerName,
	}
	if block.Tool.Definition != nil {
		target.Definition = convertInlineToolDefinitionToBifrost(block.Tool.Definition)
	}
	return &schemas.ResponsesMessageContentBlock{
		Type:         blockType,
		CacheControl: block.CacheControl,
		ToolChange:   target,
	}
}

// convertInlineToolDefinitionToBifrost maps a tool defined by value inside a tool_addition
// block. It is the per-tool half of what ToBifrostResponsesRequest does for tools[]: the
// regular converter plus the Anthropic-native flags (defer_loading, allowed_callers,
// input_examples, eager_input_streaming), and an mcp_toolset becomes the neutral MCP tool
// that names its server, since the tools[] path only merges toolsets into mcp_servers.
func convertInlineToolDefinitionToBifrost(tool *AnthropicTool) *schemas.ResponsesTool {
	if tool == nil {
		return nil
	}
	if tool.MCPToolset != nil {
		bifrostTool := &schemas.ResponsesTool{
			Type:             schemas.ResponsesToolTypeMCP,
			ResponsesToolMCP: &schemas.ResponsesToolMCP{ServerLabel: tool.MCPToolset.MCPServerName},
		}
		applyMCPToolsetConfigToBifrostTool(bifrostTool, tool.MCPToolset)
		return bifrostTool
	}
	bifrostTool := convertAnthropicToolToBifrost(tool)
	if bifrostTool != nil {
		applyAnthropicToolFlagsToResponsesTool(tool, bifrostTool)
	}
	return bifrostTool
}

// convertAnthropicToolChangesToBifrost maps a compaction block's tool_changes array.
func convertAnthropicToolChangesToBifrost(changes []AnthropicContentBlock) []schemas.ResponsesMessageContentBlock {
	if len(changes) == 0 {
		return nil
	}
	out := make([]schemas.ResponsesMessageContentBlock, 0, len(changes))
	for _, change := range changes {
		if converted := convertAnthropicToolChangeBlockToBifrost(change); converted != nil {
			out = append(out, *converted)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// convertToolChangeTargetToAnthropic rebuilds the `tool` object of a tool_addition /
// tool_removal block. A by-value definition goes through the regular tool converter so it
// leaves exactly as a tools[] entry would.
func convertToolChangeTargetToAnthropic(caps schemas.ModelCaps, target *schemas.ResponsesToolChangeTarget) *AnthropicToolChangeTarget {
	if target == nil {
		return nil
	}
	out := &AnthropicToolChangeTarget{
		Type:       target.Type,
		Name:       target.Name,
		ServerName: target.ServerName,
	}
	if target.Definition != nil {
		out.Definition = convertInlineToolDefinitionToAnthropic(caps, target.Definition)
	}
	return out
}

// convertInlineToolDefinitionToAnthropic is the egress twin of
// convertInlineToolDefinitionToBifrost: the regular tool converter, the Anthropic-native
// flags restored, and a neutral MCP tool rebuilt as the mcp_toolset entry Anthropic accepts
// by value. The programmatic caller is left unresolved: it is derived from the
// code_execution version declared in tools[], which an inline definition does not see.
func convertInlineToolDefinitionToAnthropic(caps schemas.ModelCaps, tool *schemas.ResponsesTool) *AnthropicTool {
	if tool == nil {
		return nil
	}
	var out *AnthropicTool
	if tool.Type == schemas.ResponsesToolTypeMCP && tool.ResponsesToolMCP != nil {
		if _, toolset := convertBifrostMCPToolToAnthropicNew(tool); toolset != nil {
			out = &AnthropicTool{MCPToolset: toolset}
		}
	} else {
		// Root-level oneOf/anyOf/allOf are rewritten the way tools[] entries are. The
		// converter has no error return; prepareInlineToolDefinitions reports the
		// normalizer's errors from ToAnthropicResponsesRequest before this runs, and the
		// stream path (server-written compaction tool_changes) keeps the schema as is.
		if normalized, err := normalizeInlineFunctionTool(tool); err == nil {
			tool = normalized
		}
		out = convertBifrostToolToAnthropic(caps, tool, caps.Provider(), false)
	}
	if out != nil {
		applyResponsesToolAnthropicFlags(out, tool, "")
	}
	return out
}

// normalizeInlineFunctionTool returns the tool with its input schema normalized for
// Anthropic, or the tool itself when there is nothing to rewrite. The caller's tool is
// never mutated.
func normalizeInlineFunctionTool(tool *schemas.ResponsesTool) (*schemas.ResponsesTool, error) {
	if tool == nil || tool.ResponsesToolFunction == nil || tool.ResponsesToolFunction.Parameters == nil {
		return tool, nil
	}
	normalized, err := NormalizeAnthropicToolInputSchema(tool.ResponsesToolFunction.Parameters)
	if err != nil {
		return nil, err
	}
	if normalized == tool.ResponsesToolFunction.Parameters {
		return tool, nil
	}
	toolCopy := *tool
	functionCopy := *tool.ResponsesToolFunction
	functionCopy.Parameters = normalized
	toolCopy.ResponsesToolFunction = &functionCopy
	return &toolCopy, nil
}

// prepareInlineToolDefinitions is the request-level pass over every tool defined by value
// (tool_addition blocks and compaction tool_changes). It does for inline definitions what
// convertBifrostToolsToAnthropic does for tools[] but cannot do from inside the message
// converters, which never see the request:
//
//   - the input-schema normalizer runs so a schema Anthropic would reject surfaces as a
//     request error;
//   - the neutral "programmatic" caller is resolved against the code execution version the
//     request declares, on a copy of the input, so the restriction reaches Anthropic instead
//     of being dropped (which would widen the tool to any caller). When that version has no
//     caller value the request fails, exactly as it does for a tools[] entry.
//
// The returned input is the caller's slice unless a rewrite was needed.
func prepareInlineToolDefinitions(input []schemas.ResponsesMessage, tools []schemas.ResponsesTool, caps schemas.ModelCaps, provider schemas.ModelProvider) ([]schemas.ResponsesMessage, error) {
	needsCaller := false
	var validate func(blocks []schemas.ResponsesMessageContentBlock) error
	validate = func(blocks []schemas.ResponsesMessageContentBlock) error {
		for i := range blocks {
			block := &blocks[i]
			if block.ToolChange != nil && block.ToolChange.Definition != nil {
				if _, err := normalizeInlineFunctionTool(block.ToolChange.Definition); err != nil {
					return err
				}
				if hasProgrammaticCaller(block.ToolChange.Definition.AllowedCallers) {
					needsCaller = true
				}
			}
			if cmp := block.ResponsesOutputMessageContentCompaction; cmp != nil && len(cmp.ToolChanges) > 0 {
				if err := validate(cmp.ToolChanges); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i := range input {
		if input[i].Content == nil {
			continue
		}
		if err := validate(input[i].Content.ContentBlocks); err != nil {
			return nil, err
		}
	}
	if !needsCaller {
		return input, nil
	}

	// Same resolution as convertBifrostToolsToAnthropic: beside an auto-injecting web
	// tool a code_interpreter is not sent, so it must not count as the declared version.
	sentTools := tools
	if webToolsSupplyCodeExecution(caps, tools, provider) {
		sentTools = slices.DeleteFunc(slices.Clone(tools), func(t schemas.ResponsesTool) bool {
			return t.Type == schemas.ResponsesToolTypeCodeInterpreter
		})
	}
	declaredVersion, hasCodeExecution := declaredCodeExecutionVersion(sentTools)
	caller, emitVersion := resolveAnthropicProgrammaticCaller(declaredVersion, hasCodeExecution)
	if caller == "" {
		return nil, fmt.Errorf("code execution version %q has no allowed_callers value, so a tool added mid-conversation and restricted to programmatic callers cannot be expressed; declare code_execution_20250825 or newer", declaredVersion)
	}
	if emitVersion != "" {
		// tools[] would have to be raised to emitVersion for the caller to exist, and only a
		// tools[] entry with the same restriction triggers that raise. Asking the caller to
		// declare the version is explicit where silently rewriting tools[] would not be.
		return nil, fmt.Errorf("a tool added mid-conversation is restricted to programmatic callers, which needs code execution version %s; declare it on the code_interpreter tool", emitVersion)
	}

	rewritten := slices.Clone(input)
	for i := range rewritten {
		if rewritten[i].Content == nil {
			continue
		}
		changed := false
		for _, block := range rewritten[i].Content.ContentBlocks {
			if block.ToolChange != nil && block.ToolChange.Definition != nil && hasProgrammaticCaller(block.ToolChange.Definition.AllowedCallers) {
				changed = true
				break
			}
		}
		if !changed {
			continue
		}
		msg := schemas.DeepCopyResponsesMessage(rewritten[i])
		for j := range msg.Content.ContentBlocks {
			block := &msg.Content.ContentBlocks[j]
			if block.ToolChange == nil || block.ToolChange.Definition == nil || !hasProgrammaticCaller(block.ToolChange.Definition.AllowedCallers) {
				continue
			}
			block.ToolChange.Definition.AllowedCallers = anthropicAllowedCallers(block.ToolChange.Definition.AllowedCallers, caller)
		}
		rewritten[i] = msg
	}
	return rewritten, nil
}

func convertAnthropicContentBlocksToResponsesMessagesOrdered(ctx *schemas.BifrostContext, contentBlocks []AnthropicContentBlock, role *schemas.ResponsesMessageRoleType, isOutputMessage bool, structuredOutputToolName string, preserveThinkingOrder bool) []schemas.ResponsesMessage {
	if item, ok := systemToolChangeItem(contentBlocks, role); ok {
		return item
	}
	var bifrostMessages []schemas.ResponsesMessage
	var reasoningContentBlocks []schemas.ResponsesMessageContentBlock
	// reasoningItemID is the OpenAI-issued item id recovered from the first
	// marked thinking-block signature seen in this turn, if any. It's used
	// instead of a fresh random id when the buffered blocks are flushed below.
	var reasoningItemID *string
	// reasoningEncryptedContent is set when a redacted_thinking block's
	// recovered id matches reasoningItemID -- the encrypted half of the same
	// OpenAI reasoning item the buffered thinking blocks belong to -- so it
	// gets folded into the single flushed reasoning message below instead of
	// becoming an independent message with a duplicate id.
	var reasoningEncryptedContent *string

	// flushReasoning emits the buffered thinking run at the current position.
	flushReasoning := func() {
		if len(reasoningContentBlocks) == 0 {
			return
		}
		id := reasoningItemID
		if id == nil {
			id = new("rs_" + schemas.GetRandomString(50))
		}
		bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
			ID:          id,
			RecoveredID: reasoningItemID != nil,
			Type:        new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{},
				EncryptedContent: reasoningEncryptedContent,
			},
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: reasoningContentBlocks,
			},
		})
		reasoningContentBlocks = nil
		reasoningItemID = nil
		reasoningEncryptedContent = nil
	}

	// Process content blocks
	for _, block := range contentBlocks {
		if preserveThinkingOrder && block.Type != AnthropicContentBlockTypeThinking && block.Type != AnthropicContentBlockTypeRedactedThinking {
			flushReasoning()
		}
		switch block.Type {
		case AnthropicContentBlockTypeCompaction:
			if block.Content != nil {
				var summaryText string
				if block.Content.ContentStr != nil {
					summaryText = *block.Content.ContentStr
				}

				bifrostMsg := schemas.ResponsesMessage{
					ID:     schemas.Ptr("cmp_" + schemas.GetRandomString(50)),
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:   role,
					Status: schemas.Ptr("completed"),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{
							{
								Type:         schemas.ResponsesOutputMessageContentTypeCompaction,
								CacheControl: block.CacheControl,
								ResponsesOutputMessageContentCompaction: &schemas.ResponsesOutputMessageContentCompaction{
									Summary:     summaryText,
									ToolChanges: convertAnthropicToolChangesToBifrost(block.ToolChanges),
								},
							},
						},
					},
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeFallback:
			fallback := &schemas.ResponsesOutputMessageContentFallback{}
			if block.From != nil {
				fallback.FromModel = block.From.Model
			}
			if block.To != nil {
				fallback.ToModel = block.To.Model
			}
			if block.Trigger != nil {
				fallback.TriggerType = block.Trigger.Type
				fallback.TriggerCategory = block.Trigger.Category
			}
			bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
				ID:     schemas.Ptr("fb_" + schemas.GetRandomString(50)),
				Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:   role,
				Status: schemas.Ptr("completed"),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type:                                  schemas.ResponsesOutputMessageContentTypeFallback,
							ResponsesOutputMessageContentFallback: fallback,
						},
					},
				},
			})
		case AnthropicContentBlockTypeText:
			if block.Text != nil {
				var bifrostMsg schemas.ResponsesMessage
				if isOutputMessage {
					// For output messages, use ContentBlocks with ResponsesOutputMessageContentTypeText
					contentBlock := schemas.ResponsesMessageContentBlock{
						Type:         schemas.ResponsesOutputMessageContentTypeText,
						Text:         block.Text,
						CacheControl: block.CacheControl,
						ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
							LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
							Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
						},
					}

					// Convert Anthropic citations to OpenAI annotations
					if block.Citations != nil && len(block.Citations.TextCitations) > 0 {
						annotations := make([]schemas.ResponsesOutputMessageContentTextAnnotation, len(block.Citations.TextCitations))
						fullText := ""
						if block.Text != nil {
							fullText = *block.Text
						}
						for i, citation := range block.Citations.TextCitations {
							annotations[i] = convertAnthropicCitationToAnnotation(citation, fullText)
						}

						contentBlock.ResponsesOutputMessageContentText = &schemas.ResponsesOutputMessageContentText{
							Annotations: annotations,
						}
					}

					bifrostMsg = schemas.ResponsesMessage{
						ID:     schemas.Ptr("msg_" + schemas.GetRandomString(50)),
						Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role:   role,
						Status: schemas.Ptr("completed"),
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{contentBlock},
						},
					}
				} else {
					// For input messages, use ContentStr
					bifrostMsg = schemas.ResponsesMessage{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Role: role,
						Content: &schemas.ResponsesMessageContent{
							ContentBlocks: []schemas.ResponsesMessageContentBlock{
								{
									Type:         schemas.ResponsesInputMessageContentBlockTypeText,
									Text:         block.Text,
									CacheControl: block.CacheControl,
								},
							},
						},
					}
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeImage:
			if block.Source != nil && block.Source.SourceObj != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesImageBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeDocument:
			if block.Source != nil && block.Source.SourceObj != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesDocumentBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeContainerUpload:
			if block.FileID != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role: role,
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{block.toBifrostResponsesContainerUploadBlock()},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
					bifrostMsg.Status = schemas.Ptr("completed")
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeThinking:
			if block.Thinking != nil {
				// Collect reasoning blocks to create a single reasoning message
				signature := block.Signature
				if signature != nil {
					if id, rest, ok := providerUtils.ExtractReasoningItemID(*signature); ok {
						if reasoningItemID == nil {
							reasoningItemID = id
						}
						signature = &rest
					}
				}
				reasoningContentBlocks = append(reasoningContentBlocks, schemas.ResponsesMessageContentBlock{
					Type:      schemas.ResponsesOutputMessageContentTypeReasoning,
					Text:      block.Thinking,
					Signature: signature,
				})
			}
		case AnthropicContentBlockTypeRedactedThinking:
			if block.Data != nil {
				encryptedContent := *block.Data
				var extractedID *string
				if id, rest, ok := providerUtils.ExtractReasoningItemID(*block.Data); ok {
					extractedID = id
					encryptedContent = rest
				} else {
					encryptedContent = providerUtils.LabelClaudeRedactedData(encryptedContent)
				}
				if extractedID != nil && reasoningItemID != nil && *extractedID == *reasoningItemID {
					// Same OpenAI reasoning item as the buffered thinking blocks --
					// fold into the pending reasoning message at flush time instead
					// of emitting an independent message with a duplicate id.
					reasoningEncryptedContent = &encryptedContent
					continue
				}
				if preserveThinkingOrder {
					flushReasoning()
				}
				id := extractedID
				if id == nil {
					id = new("rs_" + schemas.GetRandomString(50))
				}
				bifrostMsg := schemas.ResponsesMessage{
					ID:          id,
					RecoveredID: extractedID != nil,
					Type:        new(schemas.ResponsesMessageTypeReasoning),
					ResponsesReasoning: &schemas.ResponsesReasoning{
						Summary:          []schemas.ResponsesReasoningSummary{},
						EncryptedContent: &encryptedContent,
					},
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeToolUse:
			// Check if this is the structured output tool - if so, convert to text content
			if structuredOutputToolName != "" && block.Name != nil && *block.Name == structuredOutputToolName {
				// This is a structured output tool - convert to text message
				var jsonStr string
				if block.Input != nil {
					jsonStr = string(block.Input)
				} else {
					jsonStr = "{}"
				}

				contentBlock := schemas.ResponsesMessageContentBlock{
					Type: schemas.ResponsesOutputMessageContentTypeText,
					Text: &jsonStr,
					ResponsesOutputMessageContentText: &schemas.ResponsesOutputMessageContentText{
						LogProbs:    []schemas.ResponsesOutputMessageContentTextLogProb{},
						Annotations: []schemas.ResponsesOutputMessageContentTextAnnotation{},
					},
				}

				bifrostMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMessage),
					Role:   role,
					Status: schemas.Ptr("completed"),
					Content: &schemas.ResponsesMessageContent{
						ContentBlocks: []schemas.ResponsesMessageContentBlock{contentBlock},
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			} else {
				// Convert tool use to function call message
				if block.ID != nil && block.Name != nil {
					bifrostMsg := schemas.ResponsesMessage{
						Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						Status:       schemas.Ptr("completed"),
						CacheControl: block.CacheControl,
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:      block.ID,
							Name:        block.Name,
							ToolsetName: block.ToolsetName,
						},
					}
					if isOutputMessage {
						bifrostMsg.ID = schemas.Ptr("fc_" + schemas.GetRandomString(50))
					}

					// here need to check for computer tool use
					if block.Name != nil && *block.Name == string(AnthropicToolNameComputer) {
						bifrostMsg.Type = schemas.Ptr(schemas.ResponsesMessageTypeComputerCall)
						bifrostMsg.ResponsesToolMessage.Name = nil
						if isOutputMessage {
							// OpenAI rejects a computer_call whose id does not begin with "cu".
							bifrostMsg.ID = schemas.Ptr("cu_" + schemas.GetRandomString(50))
						}
						var inputMap map[string]interface{}
						if err := sonic.Unmarshal(block.Input, &inputMap); err == nil {
							setResponsesComputerCallAction(bifrostMsg.ResponsesToolMessage, convertAnthropicToResponsesComputerAction(inputMap))
						}
					} else if len(block.Input) > 0 {
						bifrostMsg.ResponsesToolMessage.Arguments = schemas.Ptr(string(block.Input))
					}
					bifrostMessages = append(bifrostMessages, bifrostMsg)
				}
			}
		case AnthropicContentBlockTypeToolResult:
			// Convert tool result to function call output message.
			//
			// `content` is OPTIONAL on an Anthropic tool_result block -- only `type`
			// and `tool_use_id` are required (platform.claude.com/docs/en/api/messages,
			// ToolResultBlockParam). A void tool, a tool that returned nothing, and an
			// is_error result with no body all arrive with no `content` key.
			//
			// This used to gate the whole conversion on `block.Content != nil` and drop
			// those blocks silently. Anthropic and Bedrock Converse both carry tool
			// results on a user turn, so a dropped result deletes the user turn that
			// separated two assistant turns -- and Bedrock's merge-consecutive-same-role
			// pass then fuses every assistant turn into one, relocating each replayed
			// thinking block to a content index it never occupied. That is issue #6342:
			// a 15-message replay reaching Bedrock as [user, assistant(19 blocks)] and
			// coming back as a non-retryable "`thinking` ... blocks in the latest
			// assistant message cannot be modified".
			//
			// A missing body now behaves exactly like the already-supported empty-content
			// array: an output struct with no content, which Bedrock emits as
			// `"content": []` (required by ToolResultBlock, and already the shape the
			// empty-array path ships today).
			if block.ToolUseID != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type:         schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
					Status:       schemas.Ptr("completed"),
					CacheControl: block.CacheControl,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:      block.ToolUseID,
						ToolsetName: block.ToolsetName,
					},
				}
				// Initialize the nested struct before any writes
				bifrostMsg.ResponsesToolMessage.Output = &schemas.ResponsesToolMessageOutputStruct{}

				if block.Content == nil {
					// No body to convert; the is_error handling below still applies.
				} else if block.Content.ContentStr != nil {
					bifrostMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr = block.Content.ContentStr
				} else if block.Content.ContentBlocks != nil {
					var toolMsgContentBlocks []schemas.ResponsesMessageContentBlock
					for _, contentBlock := range block.Content.ContentBlocks {
						switch contentBlock.Type {
						case AnthropicContentBlockTypeText:
							if contentBlock.Text != nil {
								var blockType schemas.ResponsesMessageContentBlockType
								if isOutputMessage {
									blockType = schemas.ResponsesOutputMessageContentTypeText
								} else {
									blockType = schemas.ResponsesInputMessageContentBlockTypeText
								}
								toolMsgContentBlocks = append(toolMsgContentBlocks, schemas.ResponsesMessageContentBlock{
									Type:         blockType,
									Text:         contentBlock.Text,
									CacheControl: contentBlock.CacheControl,
								})
							}
						case AnthropicContentBlockTypeImage:
							if contentBlock.Source != nil && contentBlock.Source.SourceObj != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, contentBlock.toBifrostResponsesImageBlock())
							}
						case AnthropicContentBlockTypeDocument:
							// A tool returning a PDF (Claude Code's Read tool, for one)
							// nests a document block here. Dropping it leaves the
							// function_call_output with an empty content array, which
							// OpenAI rejects outright:
							// "Missing required parameter: 'input[N].content[0]'".
							if contentBlock.Source != nil && contentBlock.Source.SourceObj != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, contentBlock.toBifrostResponsesDocumentBlock())
							}
						case AnthropicContentBlockTypeToolReference:
							if contentBlock.ToolName != nil {
								toolMsgContentBlocks = append(toolMsgContentBlocks, schemas.ResponsesMessageContentBlock{
									Type:     schemas.ResponsesInputMessageContentBlockTypeToolReference,
									ToolName: contentBlock.ToolName,
								})
							}
						}
					}
					bifrostMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks = toolMsgContentBlocks
				}
				// Handle is_error from Anthropic
				if block.IsError != nil && *block.IsError {
					bifrostMsg.Status = schemas.Ptr("incomplete")
				}

				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}

		case AnthropicContentBlockTypeServerToolUse:
			// Check if it's a web_search tool
			if block.Name != nil && *block.Name == string(AnthropicToolNameWebSearch) {
				// in_progress until its web_search_tool_result arrives (attachWebSearchSourcesToCall):
				// a call with no result is a search Anthropic deferred, not a finished one.
				bifrostMsg := schemas.ResponsesMessage{
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					Status:               schemas.Ptr("in_progress"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{},
				}

				// Preserve the caller (set when this search was spawned from inside
				// the code execution sandbox — programmatic tool calling).
				if block.Caller != nil {
					bifrostMsg.ResponsesToolMessage.Caller = &schemas.ResponsesToolCaller{
						Type:   string(block.Caller.Type),
						ToolID: block.Caller.ToolID,
					}
				}

				// Extract query from input
				if block.Input != nil {
					if q := providerUtils.GetJSONField(block.Input, "query"); q.Exists() && q.Type == gjson.String {
						query := q.Str
						bifrostMsg.ResponsesToolMessage.Action = &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type:    "search",
								Query:   schemas.Ptr(query),
								Queries: []string{query}, // Anthropic uses single query
							},
						}
					}
				}

				if isOutputMessage {
					bifrostMsg.ID = block.ID
					bifrostMessages = append(bifrostMessages, bifrostMsg)
				}
			} else if block.Name != nil && *block.Name == string(AnthropicToolNameWebFetch) {
				bifrostMsg := schemas.ResponsesMessage{
					Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebFetchCall),
					Status:               schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: block.ID},
				}

				if block.Caller != nil {
					bifrostMsg.ResponsesToolMessage.Caller = &schemas.ResponsesToolCaller{
						Type:   string(block.Caller.Type),
						ToolID: block.Caller.ToolID,
					}
				}

				if block.Input != nil {
					if u := providerUtils.GetJSONField(block.Input, "url"); u.Exists() && u.Type == gjson.String {
						bifrostMsg.ResponsesToolMessage.Action = &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebFetchToolCallAction: &schemas.ResponsesWebFetchToolCallAction{
								URL: u.Str,
							},
						}
					}
				}

				if isOutputMessage {
					bifrostMsg.ID = block.ID
					bifrostMessages = append(bifrostMessages, bifrostMsg)
				}
			} else if block.Name != nil && *block.Name == string(AnthropicToolNameAdvisor) {
				// advisor server_tool_use — the paired advisor_tool_result is
				// attached onto this message when it is encountered below.
				bifrostMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeAdvisorCall),
					ID:     block.ID,
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Name:   schemas.Ptr(string(AnthropicToolNameAdvisor)),
						CallID: block.ID,
					},
				}
				if isOutputMessage {
					bifrostMessages = append(bifrostMessages, bifrostMsg)
				}
			} else if block.Name != nil && isAnthropicCodeExecutionToolName(*block.Name) {
				// code_execution / bash_code_execution / text_editor_code_execution
				// server_tool_use — the paired *_tool_result is attached below.
				if isOutputMessage {
					bifrostMessages = append(bifrostMessages, buildBifrostCodeExecutionCall(block))
				}
			} else if block.Name != nil && isAnthropicToolSearchToolName(*block.Name) {
				// Server-side tool search. The discovered tool_references arrive in the
				// paired tool_search_tool_result block below; emit the call item here so
				// that block has something to attach to, matching the shape the streaming
				// path emits as its output_item.added / .done pair.
				//
				// Unlike the web_search sibling above this is emitted for request messages
				// too, not just output: Anthropic requires the server_tool_use and
				// tool_search_tool_result blocks to be echoed back unchanged on the next
				// turn, so replay depends on the pair round-tripping through the neutral
				// layer rather than being output-only.
				bifrostMessages = append(bifrostMessages, schemas.ResponsesMessage{
					ID:     block.ID,
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeToolSearchCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID:    block.ID,
						Name:      block.Name,
						Arguments: anthropicToolSearchArguments(block.Input),
					},
				})
			}

		case AnthropicContentBlockTypeCodeExecutionToolResult,
			AnthropicContentBlockTypeBashCodeExecutionToolResult,
			AnthropicContentBlockTypeTextEditorCodeExecutionToolResult:
			// Fold the code-execution result onto the matching code_interpreter_call. The
			// result of a deferred call has none in this message and is kept result-only.
			if block.ToolUseID != nil &&
				!attachAnthropicCodeExecutionResult(bifrostMessages, *block.ToolUseID, block) && isOutputMessage {
				bifrostMessages = append(bifrostMessages, newCodeExecResultOnlyCall(*block.ToolUseID, block))
			}

		case AnthropicContentBlockTypeAdvisorToolResult:
			// Attach the advisor result onto the matching advisor_call.
			if block.ToolUseID != nil {
				for i := len(bifrostMessages) - 1; i >= 0; i-- {
					msg := &bifrostMessages[i]
					if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeAdvisorCall {
						continue
					}
					if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.CallID == nil ||
						*msg.ResponsesToolMessage.CallID != *block.ToolUseID {
						continue
					}
					advisor := &schemas.ResponsesAdvisorCall{}
					// content is a single object on the wire (ContentObj); UnmarshalJSON
					// wraps incoming objects into ContentBlocks, so accept either.
					if c := block.Content; c != nil {
						inner := c.ContentObj
						if inner == nil && len(c.ContentBlocks) > 0 {
							inner = &c.ContentBlocks[0]
						}
						if inner != nil {
							advisor.ResultType = string(inner.Type)
							advisor.Text = inner.Text
							advisor.EncryptedContent = inner.EncryptedContent
							advisor.ErrorCode = inner.ErrorCode
							advisor.StopReason = inner.StopReason
						}
					}
					msg.ResponsesToolMessage.ResponsesAdvisorCall = advisor
					break
				}
			}

		case AnthropicContentBlockTypeWebSearchToolResult:
			// Find the corresponding web_search_call by tool_use_id. A deferred search's
			// result opens the next assistant message, apart from its server_tool_use, and
			// is kept as a result-only call so the turn replays exactly as Anthropic sent it.
			if block.ToolUseID != nil &&
				!attachWebSearchSourcesToCall(bifrostMessages, *block.ToolUseID, block, true) && isOutputMessage {
				bifrostMessages = append(bifrostMessages, newWebSearchResultOnlyCall(*block.ToolUseID, block, true))
			}

		case AnthropicContentBlockTypeToolSearchToolResult:
			// Fold the discovered tool references onto the matching tool_search_call.
			if block.ToolUseID != nil {
				attachToolSearchReferencesToCall(bifrostMessages, *block.ToolUseID, block)
			}

		case AnthropicContentBlockTypeWebFetchToolResult:
			if block.ToolUseID != nil {
				attachAnthropicWebFetchResult(bifrostMessages, *block.ToolUseID, block)
			}

		case AnthropicContentBlockTypeWebSearchToolResultError:
			// Handle web search errors — find matching web_search_call and mark as failed
			if block.ToolUseID != nil {
				for i := len(bifrostMessages) - 1; i >= 0; i-- {
					msg := &bifrostMessages[i]
					if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeWebSearchCall &&
						msg.ID != nil && *msg.ID == *block.ToolUseID {
						msg.Status = schemas.Ptr("failed")
						break
					}
				}
			}

		case AnthropicContentBlockTypeMCPToolUse:
			// Convert MCP tool use to MCP call (assistant's tool call)
			if block.ID != nil && block.Name != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeMCPCall),
					ID:   block.ID,
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Name: block.Name,
					},
				}
				if len(block.Input) > 0 {
					bifrostMsg.ResponsesToolMessage.Arguments = schemas.Ptr(string(block.Input))
				}
				if block.ServerName != nil {
					bifrostMsg.ResponsesToolMessage.ServerLabel = schemas.Ptr(*block.ServerName)
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		case AnthropicContentBlockTypeMCPToolResult:
			// Convert MCP tool result to MCP call (user's tool result)
			if block.ToolUseID != nil {
				bifrostMsg := schemas.ResponsesMessage{
					Type:   schemas.Ptr(schemas.ResponsesMessageTypeMCPCall),
					Status: schemas.Ptr("completed"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: block.ToolUseID,
					},
				}
				if isOutputMessage {
					bifrostMsg.ID = schemas.Ptr("msg_" + schemas.GetRandomString(50))
				}
				// Initialize the nested struct before any writes
				bifrostMsg.ResponsesToolMessage.Output = &schemas.ResponsesToolMessageOutputStruct{}

				if block.Content != nil {
					if block.Content.ContentStr != nil {
						bifrostMsg.ResponsesToolMessage.Output.ResponsesToolCallOutputStr = block.Content.ContentStr
					} else if block.Content.ContentBlocks != nil {
						var toolMsgContentBlocks []schemas.ResponsesMessageContentBlock
						for _, contentBlock := range block.Content.ContentBlocks {
							if contentBlock.Type == AnthropicContentBlockTypeText {
								if contentBlock.Text != nil {
									var blockType schemas.ResponsesMessageContentBlockType
									if isOutputMessage {
										blockType = schemas.ResponsesOutputMessageContentTypeText
									} else {
										blockType = schemas.ResponsesInputMessageContentBlockTypeText
									}
									toolMsgContentBlocks = append(toolMsgContentBlocks, schemas.ResponsesMessageContentBlock{
										Type:         blockType,
										Text:         contentBlock.Text,
										CacheControl: contentBlock.CacheControl,
									})
								}
							}
						}
						bifrostMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks = toolMsgContentBlocks
					}
				}
				bifrostMessages = append(bifrostMessages, bifrostMsg)
			}
		default:
			// Handle other block types if needed
		}
	}

	// Handle reasoning blocks - prepend reasoning message if we collected any
	// This ensures reasoning comes before any text/tool blocks (Bedrock compatibility)
	if preserveThinkingOrder {
		flushReasoning()
	} else if len(reasoningContentBlocks) > 0 {
		id := reasoningItemID
		if id == nil {
			id = new("rs_" + schemas.GetRandomString(50))
		}
		reasoningMessage := schemas.ResponsesMessage{
			ID:          id,
			RecoveredID: reasoningItemID != nil,
			Type:        new(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{},
				EncryptedContent: reasoningEncryptedContent,
			},
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: reasoningContentBlocks,
			},
		}
		// Prepend the reasoning message to the start of the messages list
		// This ensures reasoning comes before text/tool responses
		bifrostMessages = append([]schemas.ResponsesMessage{reasoningMessage}, bifrostMessages...)
	}

	return bifrostMessages
}

// Helper functions for converting individual Bifrost message types to Anthropic messages
// convertBifrostMessageToAnthropicSystemContent converts a Bifrost system message to Anthropic system content
func convertBifrostMessageToAnthropicSystemContent(caps schemas.ModelCaps, msg *schemas.ResponsesMessage) *AnthropicContent {
	if msg.Content != nil {
		if msg.Content.ContentStr != nil {
			if *msg.Content.ContentStr == "" {
				return nil
			}
			return &AnthropicContent{
				ContentStr: msg.Content.ContentStr,
			}
		} else if msg.Content.ContentBlocks != nil {
			contentBlocks := convertBifrostContentBlocksToAnthropic(caps, msg.Content.ContentBlocks)
			if len(contentBlocks) > 0 {
				return &AnthropicContent{
					ContentBlocks: contentBlocks,
				}
			}
		}
	}
	return nil
}

// perMessageOutputConfigFor returns the Anthropic per-message output_config for a neutral
// system item, or nil when the item carries none, the model lacks per-turn effort support,
// or the effort has no Anthropic level ("none" has no per-turn equivalent). The effort goes
// through MapBifrostEffortToAnthropic so a neutral "minimal" lands on "low".
func perMessageOutputConfigFor(msg *schemas.ResponsesMessage, supported bool) *AnthropicMessageOutputConfig {
	if !supported || msg.OutputConfig == nil || msg.OutputConfig.Effort == nil {
		return nil
	}
	effort := MapBifrostEffortToAnthropic(*msg.OutputConfig.Effort)
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return &AnthropicMessageOutputConfig{Effort: schemas.Ptr(effort)}
	}
	return nil
}

// hoistPerMessageEffort sets the top-level effort to the per-message effort in effect when the
// target cannot carry it and the conversion dropped it (perMessageOutputConfigFor). It runs after
// restoreNativeAnthropicRequestSurface, which clears an effort the caller did not send top-level.
// It walks input only when an item carries OutputConfig and the target cannot forward it.
func hoistPerMessageEffort(req *AnthropicMessageRequest, input []schemas.ResponsesMessage, provider schemas.ModelProvider, capModel string) {
	if !schemas.HasPerMessageOutputConfig(input) {
		return
	}
	caps := schemas.ResolveModelCaps(provider, capModel)
	if supportsPerMessageOutputConfig(caps) {
		return
	}
	effort := schemas.PerMessageEffortInEffect(input)
	if effort == "" {
		return
	}
	var thinkingType string
	if req.Thinking != nil {
		thinkingType = req.Thinking.Type
	}
	if effort = hoistedPerMessageEffort(effort, thinkingType, caps); effort != "" {
		setEffortOnOutputConfig(req, effort)
	}
}

// convertBifrostMessageToAnthropicMessage converts a regular Bifrost message to Anthropic message
func convertBifrostMessageToAnthropicMessage(caps schemas.ModelCaps, msg *schemas.ResponsesMessage, pendingReasoningContentBlocks *[]AnthropicContentBlock) *AnthropicMessage {
	anthropicMsg := AnthropicMessage{}

	// Set role
	if msg.Role != nil {
		switch *msg.Role {
		case schemas.ResponsesInputMessageRoleUser:
			anthropicMsg.Role = AnthropicMessageRoleUser
		case schemas.ResponsesInputMessageRoleAssistant:
			anthropicMsg.Role = AnthropicMessageRoleAssistant
		default:
			anthropicMsg.Role = AnthropicMessageRoleUser // Default fallback
		}
	} else {
		anthropicMsg.Role = AnthropicMessageRoleUser // Default fallback
	}

	// Add any pending reasoning content blocks to the message
	// Only add reasoning blocks to assistant messages (thinking blocks can only appear in assistant messages in Anthropic)
	if len(*pendingReasoningContentBlocks) > 0 && anthropicMsg.Role == AnthropicMessageRoleAssistant {
		// copy the pending reasoning content blocks
		copied := make([]AnthropicContentBlock, len(*pendingReasoningContentBlocks))
		copy(copied, *pendingReasoningContentBlocks)
		contentBlocks := copied
		*pendingReasoningContentBlocks = nil
		// Add content blocks after pending reasoning content blocks are added
		if msg.Content != nil {
			if msg.Content.ContentStr != nil {
				if *msg.Content.ContentStr != "" {
					contentBlocks = append(contentBlocks, AnthropicContentBlock{
						Type: AnthropicContentBlockTypeText,
						Text: msg.Content.ContentStr,
					})
				}
			} else if msg.Content.ContentBlocks != nil {
				contentBlocks = append(contentBlocks, convertBifrostContentBlocksToAnthropic(caps, msg.Content.ContentBlocks)...)
			}
		}
		anthropicMsg.Content = AnthropicContent{
			ContentBlocks: contentBlocks,
		}
	} else {
		// Convert content
		if msg.Content != nil {
			if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
				anthropicMsg.Content = AnthropicContent{
					ContentBlocks: []AnthropicContentBlock{{
						Type: AnthropicContentBlockTypeText,
						Text: msg.Content.ContentStr,
					}},
				}
			} else if msg.Content.ContentBlocks != nil {
				contentBlocks := convertBifrostContentBlocksToAnthropic(caps, msg.Content.ContentBlocks)
				if len(contentBlocks) > 0 {
					anthropicMsg.Content = AnthropicContent{
						ContentBlocks: contentBlocks,
					}
				}
			}
		}
	}

	// Every block was empty: an Anthropic message with no content is rejected, so the
	// caller skips it.
	if len(anthropicMsg.Content.ContentBlocks) == 0 && anthropicMsg.Content.ContentStr == nil {
		return nil
	}

	return &anthropicMsg
}

// convertBifrostReasoningToAnthropicThinking converts a Bifrost reasoning message to Anthropic thinking blocks
// convertBifrostReasoningToAnthropicThinking converts a Bifrost reasoning message
// into Anthropic thinking/redacted_thinking blocks.
//
// sourceProvider/model gate whether the OpenAI-issued reasoning item id (msg.ID)
// gets embedded into the signature/data field via providerUtils.EmbedReasoningItemID
// (see providerUtils.ShouldEmbedReasoningItemID for exactly which provider/model
// combinations need this). Anthropic's thinking/redacted_thinking blocks have no
// id field, so without this the id is silently dropped here and, if the client
// echoes the block back on a later turn, a fresh random id gets minted and paired
// with the original (still real) encrypted_content -- a mismatch OpenAI rejects
// with "Encrypted content item_id did not match the target item id."
//
// bridgedFromChat marks reasoning converted from a Chat Completions response. Chat
// Completions has no reasoning item, so its id is one the chat-to-responses converter
// minted and is embedded only when the item also carries an encrypted token, whose id
// came from the upstream's reasoning_details. Otherwise the client would get a
// signature no upstream issued.
func convertBifrostReasoningToAnthropicThinking(ctx *schemas.BifrostContext, msg *schemas.ResponsesMessage, sourceProvider schemas.ModelProvider, model string, bridgedFromChat bool) []AnthropicContentBlock {
	var thinkingBlocks []AnthropicContentBlock
	embedID := providerUtils.ShouldEmbedReasoningItemID(ctx, sourceProvider, model) &&
		(!bridgedFromChat || (msg.ResponsesReasoning != nil && msg.ResponsesReasoning.EncryptedContent != nil && *msg.ResponsesReasoning.EncryptedContent != ""))

	// Track whether the content blocks actually yielded reasoning rather than
	// branching on Content being non-nil. `ContentBlocks != nil` is true for an
	// EMPTY but non-nil slice -- and for one holding only non-reasoning blocks --
	// so an else-if here shadowed the carefully hardened fallback below and
	// dropped the replayed reasoning without a word.
	emittedFromContentBlocks, signedContentBlocks := false, false
	if msg.Content != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeReasoning && block.Text != nil {
				// signature is required by the Agent SDK; converted (non-Anthropic) reasoning
				// has none, so default to empty rather than omitting the field.
				signature := block.Signature
				if signature == nil {
					signature = schemas.Ptr("")
				}
				signedContentBlocks = signedContentBlocks || *signature != ""
				if embedID {
					embedded := providerUtils.EmbedReasoningItemID(msg.ID, *signature)
					signature = &embedded
				}
				thinkingBlock := AnthropicContentBlock{
					Type:      AnthropicContentBlockTypeThinking,
					Thinking:  block.Text,
					Signature: signature,
				}
				thinkingBlocks = append(thinkingBlocks, thinkingBlock)
				emittedFromContentBlocks = true
			}
		}
	}
	// A labelled Claude token says which block it belongs to (see
	// schemas.ReasoningTokenLabelPrefix): a signature signs the item's thinking, and
	// redacted data is a redacted_thinking block of its own. Both go out as Claude's own
	// value, to an upstream and to an /anthropic client alike.
	if msg.ResponsesReasoning != nil && msg.ResponsesReasoning.EncryptedContent != nil {
		if kind, payload, ok := schemas.ClaudeReasoningToken(*msg.ResponsesReasoning.EncryptedContent); ok {
			if kind == schemas.ReasoningTokenKindRedacted {
				return append(thinkingBlocks, AnthropicContentBlock{Type: AnthropicContentBlockTypeRedactedThinking, Data: new(payload)})
			}
			if signedContentBlocks {
				return thinkingBlocks
			}
			if emittedFromContentBlocks {
				// Clients that keep the text but not its signature (Codex, pydantic-ai) send
				// unsigned content beside the label, as Bifrost returns it: the label signs that
				// text. The one block a Claude item holds takes the signature as it is.
				if len(thinkingBlocks) == 1 && !embedID {
					thinkingBlocks[0].Signature = new(payload)
					return thinkingBlocks
				}
				return []AnthropicContentBlock{{
					Type:      AnthropicContentBlockTypeThinking,
					Thinking:  new(joinReasoningContentText(msg.Content.ContentBlocks)),
					Signature: new(payload),
				}}
			}
			return append(thinkingBlocks, AnthropicContentBlock{
				Type:      AnthropicContentBlockTypeThinking,
				Thinking:  new(joinReasoningSummary(msg.ResponsesReasoning.Summary)),
				Signature: new(payload),
			})
		}
	}
	if !emittedFromContentBlocks && msg.ResponsesReasoning != nil {
		// Redacted-only reasoning items carry an EMPTY (non-nil) summary list next
		// to encrypted_content, in both the streaming and non-streaming converters,
		// so gate on the list having entries rather than on nil: a nil-check sends
		// such items through the summary loop, emits nothing, and drops the
		// encrypted payload from the replayed request.
		//
		// These are independent ifs, not if/else-if: OpenAI can return a reasoning
		// item with both a visible summary AND encrypted_content together, and both
		// must survive as separate Anthropic blocks rather than the encrypted half
		// being silently dropped whenever a summary is present.
		if len(msg.ResponsesReasoning.Summary) > 0 {
			for _, reasoningContent := range msg.ResponsesReasoning.Summary {
				signature := ""
				if embedID {
					signature = providerUtils.EmbedReasoningItemID(msg.ID, "")
				}
				thinkingBlock := AnthropicContentBlock{
					Type:      AnthropicContentBlockTypeThinking,
					Thinking:  &reasoningContent.Text,
					Signature: &signature, // required by the Agent SDK; empty when there's nothing to embed
				}
				thinkingBlocks = append(thinkingBlocks, thinkingBlock)
			}
		}
		if msg.ResponsesReasoning.EncryptedContent != nil && *msg.ResponsesReasoning.EncryptedContent != "" {
			data := *msg.ResponsesReasoning.EncryptedContent
			if embedID {
				data = providerUtils.EmbedReasoningItemID(msg.ID, data)
			}
			thinkingBlock := AnthropicContentBlock{
				Type: AnthropicContentBlockTypeRedactedThinking,
				Data: &data,
			}
			thinkingBlocks = append(thinkingBlocks, thinkingBlock)
		}
	}

	return thinkingBlocks
}

// joinReasoningSummary is the text of a reasoning item's summary entries, the thinking a
// signature on that item signs. Claude restores the reasoning from the signature, so this
// text is what the client was shown, kept for its record.
func joinReasoningSummary(summary []schemas.ResponsesReasoningSummary) string {
	switch len(summary) {
	case 0:
		return ""
	case 1:
		return summary[0].Text
	}
	var b strings.Builder
	for i, entry := range summary {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(entry.Text)
	}
	return b.String()
}

// joinReasoningContentText is the text of a reasoning item's reasoning_text blocks, joined
// the way joinReasoningSummary joins summary entries.
func joinReasoningContentText(blocks []schemas.ResponsesMessageContentBlock) string {
	text, count := "", 0
	for _, block := range blocks {
		if block.Type != schemas.ResponsesOutputMessageContentTypeReasoning || block.Text == nil {
			continue
		}
		if count > 0 {
			text += "\n\n"
		}
		text += *block.Text // the one block a Claude item holds is returned without a copy
		count++
	}
	return text
}

// convertBifrostFunctionCallToAnthropicToolUse converts a Bifrost function call to Anthropic tool use
func convertBifrostFunctionCallToAnthropicToolUse(ctx *schemas.BifrostContext, msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil {
		toolUseBlock := AnthropicContentBlock{
			Type:         AnthropicContentBlockTypeToolUse,
			CacheControl: msg.CacheControl,
		}

		if msg.ResponsesToolMessage.CallID != nil {
			toolUseBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID)
		}
		if msg.ResponsesToolMessage.Name != nil {
			toolUseBlock.Name = msg.ResponsesToolMessage.Name
		}
		toolUseBlock.ToolsetName = msg.ResponsesToolMessage.ToolsetName

		// Parse arguments as JSON input
		if msg.ResponsesToolMessage.Arguments != nil && *msg.ResponsesToolMessage.Arguments != "" {
			argumentsJSON := *msg.ResponsesToolMessage.Arguments

			// Sanitize WebSearch tool arguments to remove both allowed_domains and blocked_domains
			// Anthropic only allows one or the other, not both
			// Only do this for Claude CLI
			if ctx != nil {
				if IsClaudeCodeRequest(ctx) {
					if msg.ResponsesToolMessage.Name != nil && *msg.ResponsesToolMessage.Name == "WebSearch" {
						argumentsJSON = sanitizeWebSearchArguments(argumentsJSON)
					}
				}
			}
			toolUseBlock.Input = parseJSONInput(argumentsJSON)
		} else {
			// Anthropic requires input to always be present on tool_use blocks;
			// default to an empty object for tools that take no arguments.
			toolUseBlock.Input = json.RawMessage("{}")
		}

		return &toolUseBlock
	}
	return nil
}

// convertBifrostFunctionCallOutputToAnthropicToolResultBlock converts a Bifrost function call output to a single tool result block
// This is used to accumulate multiple tool results into a single user message
func convertBifrostFunctionCallOutputToAnthropicToolResultBlock(msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil {
		toolResultBlock := AnthropicContentBlock{
			Type:         AnthropicContentBlockTypeToolResult,
			ToolUseID:    providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID),
			CacheControl: msg.CacheControl,
			ToolsetName:  msg.ResponsesToolMessage.ToolsetName,
		}

		if msg.ResponsesToolMessage.Output != nil {
			toolResultBlock.Content = convertToolOutputToAnthropicContent(msg.ResponsesToolMessage.Output)
		}

		// Set is_error if there's an error message or the status indicates an error
		if toolError := msg.ResponsesToolMessage.Error; toolError.IsError() {
			toolResultBlock.IsError = schemas.Ptr(true)
			if toolResultBlock.Content == nil {
				errText := toolError.Text()
				if errText == "" {
					errText = "tool call returned an error"
				}
				toolResultBlock.Content = &AnthropicContent{
					ContentStr: &errText,
				}
			}
		} else if msg.Status != nil && *msg.Status == "incomplete" {
			toolResultBlock.IsError = schemas.Ptr(true)
		}

		return &toolResultBlock
	}
	return nil
}

// toolResultBlockToText renders a tool_result content block as plain text. It is
// used to salvage an orphaned tool_result (one whose tool_use_id has no matching
// tool_use block in the converted output) by converting it into a user text
// message instead of an invalid tool_result block, which Anthropic rejects:
// https://platform.claude.com/docs/en/agents-and-tools/tool-use/how-tool-use-works
// Returns "" when the block carries no renderable text.
func toolResultBlockToText(block *AnthropicContentBlock) string {
	if block == nil || block.Content == nil {
		return ""
	}
	if block.Content.ContentStr != nil && *block.Content.ContentStr != "" {
		return "Tool result: " + *block.Content.ContentStr
	}
	var sb strings.Builder
	for _, cb := range block.Content.ContentBlocks {
		if cb.Text != nil {
			sb.WriteString(*cb.Text)
		}
	}
	if sb.Len() == 0 {
		return ""
	}
	return "Tool result: " + sb.String()
}

// convertBifrostComputerCallOutputToAnthropicToolResultBlock converts a Bifrost computer call output to a single tool result block
// This is used to accumulate multiple tool results into a single user message
func convertBifrostComputerCallOutputToAnthropicToolResultBlock(msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolResultBlock := AnthropicContentBlock{
			Type:      AnthropicContentBlockTypeToolResult,
			ToolUseID: providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID),
		}

		// Handle output
		if msg.ResponsesToolMessage.Output != nil {
			toolResultBlock.Content = convertToolOutputToAnthropicContent(msg.ResponsesToolMessage.Output)
		}

		// Set is_error if there's an error message or the status indicates an error
		if toolError := msg.ResponsesToolMessage.Error; toolError.IsError() {
			toolResultBlock.IsError = schemas.Ptr(true)
			if toolResultBlock.Content == nil {
				errText := toolError.Text()
				if errText == "" {
					errText = "tool call returned an error"
				}
				toolResultBlock.Content = &AnthropicContent{
					ContentStr: &errText,
				}
			}
		} else if msg.Status != nil && *msg.Status == "incomplete" {
			toolResultBlock.IsError = schemas.Ptr(true)
		}

		return &toolResultBlock
	}
	return nil
}

// convertBifrostMCPCallOutputToAnthropicToolResultBlock converts a Bifrost MCP call output to a single tool result block
// This is used to accumulate multiple tool results into a single user message
func convertBifrostMCPCallOutputToAnthropicToolResultBlock(msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolResultBlock := AnthropicContentBlock{
			Type:      AnthropicContentBlockTypeMCPToolResult,
			ToolUseID: providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID),
		}

		// Handle output
		if msg.ResponsesToolMessage.Output != nil {
			toolResultBlock.Content = convertToolOutputToAnthropicContent(msg.ResponsesToolMessage.Output)
		}

		// Set is_error if there's an error message or the status indicates an error
		if toolError := msg.ResponsesToolMessage.Error; toolError.IsError() {
			toolResultBlock.IsError = schemas.Ptr(true)
			if toolResultBlock.Content == nil {
				errText := toolError.Text()
				if errText == "" {
					errText = "tool call returned an error"
				}
				toolResultBlock.Content = &AnthropicContent{
					ContentStr: &errText,
				}
			}
		} else if msg.Status != nil && *msg.Status == "incomplete" {
			toolResultBlock.IsError = schemas.Ptr(true)
		}

		return &toolResultBlock
	}
	return nil
}

// convertBifrostItemReferenceToAnthropicMessage converts a Bifrost item reference to Anthropic message
func convertBifrostItemReferenceToAnthropicMessage(msg *schemas.ResponsesMessage) *AnthropicMessage {
	if msg.Content != nil && msg.Content.ContentStr != nil {
		referenceMsg := AnthropicMessage{
			Role: AnthropicMessageRoleUser, // Default to user for references
		}
		if msg.Role != nil && *msg.Role == schemas.ResponsesInputMessageRoleAssistant {
			referenceMsg.Role = AnthropicMessageRoleAssistant
		}

		referenceMsg.Content = AnthropicContent{
			ContentBlocks: []AnthropicContentBlock{{
				Type: AnthropicContentBlockTypeText,
				Text: msg.Content.ContentStr,
			}},
		}

		return &referenceMsg
	}
	return nil
}

// convertBifrostComputerCallToAnthropicToolUse converts a Bifrost computer call to Anthropic tool use blocks, one per action.
// Earlier actions of a batched call get suffixed ids; the last keeps the call id so the screenshot output pairs with it.
func convertBifrostComputerCallToAnthropicToolUse(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	if msg.ResponsesToolMessage == nil {
		return nil
	}
	toolMsg := msg.ResponsesToolMessage

	name := string(AnthropicToolNameComputer)
	if toolMsg.Name != nil {
		name = *toolMsg.Name
	}

	// Prefer the batched list over the legacy single-action field.
	var actions []schemas.ResponsesComputerToolCallAction
	if call := toolMsg.ResponsesComputerToolCall; call != nil && len(call.Actions) > 0 {
		actions = call.Actions
	} else if toolMsg.Action != nil && toolMsg.Action.ResponsesComputerToolCallAction != nil {
		actions = []schemas.ResponsesComputerToolCallAction{*toolMsg.Action.ResponsesComputerToolCallAction}
	}
	if len(actions) == 0 {
		// Still emit one block so the screenshot output has a tool_use to pair with.
		return []AnthropicContentBlock{newComputerToolUseBlock(name, providerUtils.SanitizeAnthropicToolUseIDPtr(toolMsg.CallID), nil)}
	}

	last := len(actions) - 1
	blocks := make([]AnthropicContentBlock, len(actions))
	for i := range actions {
		var id *string
		if toolMsg.CallID != nil {
			rawID := *toolMsg.CallID
			if i < last {
				rawID = fmt.Sprintf("%s_%d", rawID, i)
			}
			id = providerUtils.SanitizeAnthropicToolUseIDPtr(&rawID)
		}
		blocks[i] = newComputerToolUseBlock(name, id, &actions[i])
	}
	return blocks
}

// newComputerToolUseBlock builds a computer tool_use block, with the action as its input when present.
func newComputerToolUseBlock(name string, id *string, action *schemas.ResponsesComputerToolCallAction) AnthropicContentBlock {
	block := AnthropicContentBlock{
		Type: AnthropicContentBlockTypeToolUse,
		Name: schemas.Ptr(name),
		ID:   id,
	}
	if action != nil {
		if input, err := providerUtils.MarshalSorted(convertResponsesToAnthropicComputerAction(action)); err == nil {
			block.Input = json.RawMessage(input)
		}
	}
	return block
}

// setResponsesComputerCallAction sets a computer_call's action as both the single action and the one-element actions list.
func setResponsesComputerCallAction(toolMsg *schemas.ResponsesToolMessage, action *schemas.ResponsesComputerToolCallAction) {
	if toolMsg == nil || action == nil {
		return
	}
	toolMsg.Action = &schemas.ResponsesToolMessageActionStruct{ResponsesComputerToolCallAction: action}
	if toolMsg.ResponsesComputerToolCall == nil {
		toolMsg.ResponsesComputerToolCall = &schemas.ResponsesComputerToolCall{}
	}
	toolMsg.ResponsesComputerToolCall.Actions = []schemas.ResponsesComputerToolCallAction{*action}
}

// convertBifrostMCPCallToAnthropicToolUse converts a Bifrost MCP call to Anthropic tool use
func convertBifrostMCPCallToAnthropicToolUse(msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Name != nil {
		toolUseBlock := AnthropicContentBlock{
			Type: AnthropicContentBlockTypeMCPToolUse,
		}

		if msg.ID != nil {
			toolUseBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ID)
		}
		toolUseBlock.Name = msg.ResponsesToolMessage.Name

		// Set server name if present
		if msg.ResponsesToolMessage.ServerLabel != nil && *msg.ResponsesToolMessage.ServerLabel != "" {
			toolUseBlock.ServerName = msg.ResponsesToolMessage.ServerLabel
		}

		// Parse arguments as JSON input
		if msg.ResponsesToolMessage.Arguments != nil && *msg.ResponsesToolMessage.Arguments != "" {
			toolUseBlock.Input = parseJSONInput(*msg.ResponsesToolMessage.Arguments)
		} else {
			// Anthropic requires input to always be present on tool_use blocks;
			// default to an empty object for tools that take no arguments.
			toolUseBlock.Input = json.RawMessage("{}")
		}

		return &toolUseBlock
	}
	return nil
}

// convertBifrostMCPCallOutputToAnthropicMessage converts a Bifrost MCP call output to Anthropic message
func convertBifrostMCPCallOutputToAnthropicMessage(msg *schemas.ResponsesMessage) *AnthropicMessage {
	toolResultBlock := AnthropicContentBlock{
		Type: AnthropicContentBlockTypeMCPToolResult,
		ID:   providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID),
	}

	if msg.ResponsesToolMessage.Output != nil {
		toolResultBlock.Content = convertToolOutputToAnthropicContent(msg.ResponsesToolMessage.Output)
	}

	return &AnthropicMessage{
		Role: AnthropicMessageRoleUser,
		Content: AnthropicContent{
			ContentBlocks: []AnthropicContentBlock{toolResultBlock},
		},
	}
}

// convertBifrostMCPApprovalToAnthropicToolUse converts a Bifrost MCP approval request to Anthropic tool use
func convertBifrostMCPApprovalToAnthropicToolUse(msg *schemas.ResponsesMessage) *AnthropicContentBlock {
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.Name != nil {
		toolUseBlock := AnthropicContentBlock{
			Type: AnthropicContentBlockTypeMCPToolUse,
		}

		if msg.ID != nil {
			toolUseBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ID)
		}
		toolUseBlock.Name = msg.ResponsesToolMessage.Name

		// Set server name if present
		if msg.ResponsesToolMessage.ServerLabel != nil && *msg.ResponsesToolMessage.ServerLabel != "" {
			toolUseBlock.ServerName = msg.ResponsesToolMessage.ServerLabel
		}

		// Parse arguments as JSON input
		if msg.ResponsesToolMessage.Arguments != nil && *msg.ResponsesToolMessage.Arguments != "" {
			toolUseBlock.Input = parseJSONInput(*msg.ResponsesToolMessage.Arguments)
		} else {
			// Anthropic requires input to always be present on tool_use blocks;
			// default to an empty object for tools that take no arguments.
			toolUseBlock.Input = json.RawMessage("{}")
		}

		return &toolUseBlock
	}
	return nil
}

// webSearchToolResultStreamBlock builds the web_search_tool_result content block the reverse
// stream emits for a finished web_search_call.
func webSearchToolResultStreamBlock(item *schemas.ResponsesMessage, wsAction *schemas.ResponsesWebSearchToolCallAction) *AnthropicContentBlock {
	resultContentBlocks := []AnthropicContentBlock{}
	if wsAction != nil {
		for _, source := range wsAction.Sources {
			block := AnthropicContentBlock{
				Type:             AnthropicContentBlockTypeWebSearchResult,
				URL:              schemas.Ptr(source.URL),
				EncryptedContent: source.EncryptedContent,
				PageAge:          source.PageAge,
			}
			if source.Title != nil {
				block.Title = source.Title
			} else if source.URL != "" {
				block.Title = schemas.Ptr(source.URL)
			}
			resultContentBlocks = append(resultContentBlocks, block)
		}
	}
	resultBlock := &AnthropicContentBlock{
		Type:      AnthropicContentBlockTypeWebSearchToolResult,
		ToolUseID: providerUtils.SanitizeAnthropicToolUseIDPtr(item.ID), // Link to the server_tool_use block
		Content:   &AnthropicContent{ContentBlocks: resultContentBlocks},
	}
	// Carry the programmatic-tool-calling caller onto the result too.
	if tm := item.ResponsesToolMessage; tm != nil && tm.Caller != nil {
		resultBlock.Caller = &AnthropicToolCaller{
			Type:   AnthropicToolCallerType(tm.Caller.Type),
			ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(tm.Caller.ToolID),
		}
	}
	return resultBlock
}

// convertBifrostWebSearchCallToAnthropicBlocks converts a Bifrost web_search_call to Anthropic server_tool_use and web_search_tool_result blocks.
// An in_progress call (a search Anthropic deferred) yields the bare server_tool_use, and a
// result-only call (isWebSearchResultOnlyCall: the result of a search called in an earlier
// assistant message) yields only the web_search_tool_result, so each turn is rebuilt as sent.
func convertBifrostWebSearchCallToAnthropicBlocks(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.Action == nil || msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction == nil {
		return nil
	}

	var blocks []AnthropicContentBlock
	action := msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction

	// The caller (set when this search was spawned from inside the code execution
	// sandbox) must be re-emitted on both the server_tool_use and the result block.
	var caller *AnthropicToolCaller
	if c := msg.ResponsesToolMessage.Caller; c != nil {
		caller = &AnthropicToolCaller{Type: AnthropicToolCallerType(c.Type), ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(c.ToolID)}
	}

	// 1. Create server_tool_use block for the web search, unless it was sent in an earlier message
	if !isWebSearchResultOnlyCall(msg) {
		serverToolUseBlock := AnthropicContentBlock{
			Type:   AnthropicContentBlockTypeServerToolUse,
			Name:   schemas.Ptr("web_search"),
			Caller: caller,
		}

		if msg.ID != nil {
			serverToolUseBlock.ID = providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ID)
		}

		// Extract the query from the action
		if action.Query != nil {
			inputBytes, err := providerUtils.MarshalSorted(map[string]interface{}{
				"query": *action.Query,
			})
			if err == nil {
				serverToolUseBlock.Input = json.RawMessage(inputBytes)
			}
		}

		blocks = append(blocks, serverToolUseBlock)

		// An in_progress call has no result yet: Anthropic deferred the search (it was called
		// in the same turn as a client tool, or the turn paused) and runs it when the bare
		// server_tool_use is sent back. A result block here would make it a finished search.
		if isWebSearchPendingCall(msg) {
			return blocks
		}
	}

	// 2. Create web_search_tool_result block — Anthropic requires it alongside every finished server_tool_use.
	// Without this block, the API returns: "web_search tool use was found without a corresponding web_search_tool_result block"
	var resultBlocks []AnthropicContentBlock
	for _, source := range action.Sources {
		if source.URL != "" {
			resultBlock := AnthropicContentBlock{
				Type:             AnthropicContentBlockTypeWebSearchResult,
				URL:              schemas.Ptr(source.URL),
				EncryptedContent: source.EncryptedContent,
				PageAge:          source.PageAge,
			}
			if source.Title != nil {
				resultBlock.Title = source.Title
			} else if source.URL != "" {
				resultBlock.Title = schemas.Ptr(source.URL)
			}
			resultBlocks = append(resultBlocks, resultBlock)
		}
	}
	// Determine the tool use ID - prefer CallID (authoritative), fall back to msg.ID
	var toolUseID *string
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolUseID = msg.ResponsesToolMessage.CallID
	} else {
		toolUseID = msg.ID
	}
	toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)
	webSearchResultBlock := AnthropicContentBlock{
		Type:      AnthropicContentBlockTypeWebSearchToolResult,
		ToolUseID: toolUseID,
		Caller:    caller,
		Content: &AnthropicContent{
			ContentBlocks: resultBlocks,
		},
	}
	blocks = append(blocks, webSearchResultBlock)

	return blocks
}

func getAnthropicContentObject(content *AnthropicContent) *AnthropicContentBlock {
	if content == nil {
		return nil
	}
	if content.ContentObj != nil {
		return content.ContentObj
	}
	if len(content.ContentBlocks) > 0 {
		return &content.ContentBlocks[0]
	}
	return nil
}

func convertAnthropicWebFetchResultToBifrost(block *AnthropicContentBlock) *schemas.ResponsesWebFetchCall {
	if block == nil {
		return nil
	}
	result := &schemas.ResponsesWebFetchCall{}
	inner := getAnthropicContentObject(block.Content)
	if inner == nil {
		return result
	}

	result.ResultType = string(inner.Type)
	result.URL = inner.URL
	result.RetrievedAt = inner.RetrievedAt
	result.ErrorCode = inner.ErrorCode

	doc := getAnthropicContentObject(inner.Content)
	if doc != nil {
		result.Document = &schemas.ResponsesWebFetchDocument{
			Type:    string(doc.Type),
			Text:    doc.Text,
			Title:   doc.Title,
			Context: doc.Context,
		}
		if doc.Citations != nil && doc.Citations.Config != nil {
			result.Document.Citations = doc.Citations.Config
		}
		if doc.Source != nil && doc.Source.SourceObj != nil {
			src := doc.Source.SourceObj
			result.Document.Source = &schemas.ResponsesWebFetchSource{
				Type:      src.Type,
				MediaType: src.MediaType,
				Data:      src.Data,
				URL:       src.URL,
				FileID:    src.FileID,
			}
		}
	}

	return result
}

func attachAnthropicWebFetchResult(messages []schemas.ResponsesMessage, toolUseID string, block AnthropicContentBlock) {
	for i := len(messages) - 1; i >= 0; i-- {
		msg := &messages[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeWebFetchCall {
			continue
		}
		if msg.ID == nil || *msg.ID != toolUseID {
			continue
		}
		if msg.ResponsesToolMessage == nil {
			msg.ResponsesToolMessage = &schemas.ResponsesToolMessage{}
		}
		msg.ResponsesToolMessage.CallID = &toolUseID
		msg.ResponsesToolMessage.ResponsesWebFetchCall = convertAnthropicWebFetchResultToBifrost(&block)
		break
	}
}

func convertBifrostWebFetchCallToAnthropicBlocks(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	if msg == nil || msg.ResponsesToolMessage == nil {
		return nil
	}
	tm := msg.ResponsesToolMessage

	var toolUseID *string
	if tm.CallID != nil {
		toolUseID = tm.CallID
	} else {
		toolUseID = msg.ID
	}
	toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)

	var caller *AnthropicToolCaller
	if tm.Caller != nil {
		caller = &AnthropicToolCaller{Type: AnthropicToolCallerType(tm.Caller.Type), ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(tm.Caller.ToolID)}
	}

	serverToolUseBlock := AnthropicContentBlock{
		Type:   AnthropicContentBlockTypeServerToolUse,
		ID:     toolUseID,
		Name:   schemas.Ptr(string(AnthropicToolNameWebFetch)),
		Caller: caller,
		Input:  json.RawMessage("{}"),
	}
	if tm.Action != nil && tm.Action.ResponsesWebFetchToolCallAction != nil &&
		tm.Action.ResponsesWebFetchToolCallAction.URL != "" {
		if inputBytes, err := providerUtils.MarshalSorted(map[string]interface{}{"url": tm.Action.ResponsesWebFetchToolCallAction.URL}); err == nil {
			serverToolUseBlock.Input = json.RawMessage(inputBytes)
		}
	}

	blocks := []AnthropicContentBlock{serverToolUseBlock}
	if tm.ResponsesWebFetchCall == nil {
		return blocks
	}

	wf := tm.ResponsesWebFetchCall
	resultType := wf.ResultType
	if resultType == "" {
		resultType = "web_fetch_result"
	}
	inner := AnthropicContentBlock{
		Type:        AnthropicContentBlockType(resultType),
		URL:         wf.URL,
		RetrievedAt: wf.RetrievedAt,
		ErrorCode:   wf.ErrorCode,
	}
	if wf.Document != nil {
		doc := &AnthropicContentBlock{
			Type:    AnthropicContentBlockType(wf.Document.Type),
			Text:    wf.Document.Text,
			Title:   wf.Document.Title,
			Context: wf.Document.Context,
		}
		if doc.Type == "" {
			doc.Type = AnthropicContentBlockTypeDocument
		}
		if wf.Document.Citations != nil {
			doc.Citations = &AnthropicCitations{Config: wf.Document.Citations}
		}
		if wf.Document.Source != nil {
			src := wf.Document.Source
			doc.Source = &AnthropicBlockSource{SourceObj: &AnthropicSource{
				Type:      src.Type,
				MediaType: src.MediaType,
				Data:      src.Data,
				URL:       src.URL,
				FileID:    src.FileID,
			}}
		}
		inner.Content = &AnthropicContent{ContentObj: doc}
	}

	blocks = append(blocks, AnthropicContentBlock{
		Type:      AnthropicContentBlockTypeWebFetchToolResult,
		ToolUseID: toolUseID,
		Caller:    caller,
		Content:   &AnthropicContent{ContentObj: &inner},
	})

	return blocks
}

// convertBifrostAdvisorCallToAnthropicBlocks rebuilds the advisor server_tool_use
// block and its paired advisor_tool_result block from a neutral advisor_call.
// Anthropic requires both blocks to appear together in the assistant message.
func convertBifrostAdvisorCallToAnthropicBlocks(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	// Resolve the tool-use id (server_tool_use.id == advisor_tool_result.tool_use_id).
	var toolUseID *string
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.CallID != nil {
		toolUseID = msg.ResponsesToolMessage.CallID
	} else {
		toolUseID = msg.ID
	}
	toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)

	// 1. server_tool_use block — advisor input is always empty.
	serverToolUseBlock := AnthropicContentBlock{
		Type:  AnthropicContentBlockTypeServerToolUse,
		ID:    toolUseID,
		Name:  schemas.Ptr(string(AnthropicToolNameAdvisor)),
		Input: json.RawMessage("{}"),
	}

	// 2. advisor_tool_result block carrying the advisor's result content.
	resultBlock := AnthropicContentBlock{
		Type:      AnthropicContentBlockTypeAdvisorToolResult,
		ToolUseID: toolUseID,
	}
	if msg.ResponsesToolMessage != nil && msg.ResponsesToolMessage.ResponsesAdvisorCall != nil {
		adv := msg.ResponsesToolMessage.ResponsesAdvisorCall
		resultType := adv.ResultType
		if resultType == "" {
			resultType = "advisor_result"
		}
		resultBlock.Content = &AnthropicContent{
			ContentObj: &AnthropicContentBlock{
				Type:             AnthropicContentBlockType(resultType),
				Text:             adv.Text,
				EncryptedContent: adv.EncryptedContent,
				ErrorCode:        adv.ErrorCode,
				StopReason:       adv.StopReason,
			},
		}
	}

	return []AnthropicContentBlock{serverToolUseBlock, resultBlock}
}

// convertBifrostToolSearchCallToAnthropicBlocks rebuilds the tool_search
// server_tool_use block and its paired tool_search_tool_result block (carrying
// the discovered tool_references) from a neutral tool_search_call. Anthropic
// requires the server_tool_use to be followed by its result block in the
// assistant message, so a follow-up turn that references a discovered tool keeps
// the search context. Mirrors convertBifrostWebSearchCall/AdvisorCall.
func convertBifrostToolSearchCallToAnthropicBlocks(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	if msg.ResponsesToolMessage == nil {
		return nil
	}

	// Resolve the tool-use id (server_tool_use.id == tool_search_tool_result.tool_use_id).
	var toolUseID *string
	if msg.ResponsesToolMessage.CallID != nil {
		toolUseID = msg.ResponsesToolMessage.CallID
	} else {
		toolUseID = msg.ID
	}
	// A JSON-decoded tool_search_call input item carries no CallID/ID (only the
	// preserved raw bytes + arguments), so toolUseID can be nil. Anthropic rejects
	// server_tool_use / tool_search_tool_result blocks with a nil id — skip rather
	// than emit an invalid pair, consistent with the nil-ResponsesToolMessage guard.
	if toolUseID == nil {
		return nil
	}

	// 1. server_tool_use block. Preserve the search variant name (regex/bm25) and the
	// query the model searched with, which rides across on Arguments. Anthropic requires
	// this block to be echoed back unchanged, so an input rebuilt as {} would silently
	// rewrite it; {} is the fallback only when no query was captured.
	name := string(AnthropicToolNameToolSearchRegex)
	if msg.ResponsesToolMessage.Name != nil && *msg.ResponsesToolMessage.Name != "" {
		name = *msg.ResponsesToolMessage.Name
	}
	input := json.RawMessage("{}")
	if args := msg.ResponsesToolMessage.Arguments; args != nil && *args != "" && json.Valid([]byte(*args)) {
		input = json.RawMessage(*args)
	}
	serverToolUseBlock := AnthropicContentBlock{
		Type:  AnthropicContentBlockTypeServerToolUse,
		ID:    toolUseID,
		Name:  schemas.Ptr(name),
		Input: input,
	}

	// 2. tool_search_tool_result block reconstructed from the discovered tool names.
	var toolReferences []AnthropicContentBlock
	if msg.ResponsesToolMessage.ResponsesToolSearchCall != nil {
		for _, toolName := range msg.ResponsesToolMessage.ResponsesToolSearchCall.ToolReferences {
			toolReferences = append(toolReferences, AnthropicContentBlock{
				Type:     AnthropicContentBlockTypeToolReference,
				ToolName: schemas.Ptr(toolName),
			})
		}
	}
	return []AnthropicContentBlock{serverToolUseBlock, anthropicToolSearchResultBlock(toolUseID, toolReferences)}
}

// normalizeOpenAIToolSearchItems rewrites the tool_search_call / tool_search_output
// items an OpenAI model emits into the shapes the message conversion below renders
// for an Anthropic client:
//   - a client-executed tool_search_call becomes a function_call to the caller's own
//     search function, so it surfaces as a tool_use the client runs;
//   - a hosted (server) tool_search_call absorbs the tool names its paired
//     tool_search_output loaded, so it surfaces as server_tool_use plus
//     tool_search_tool_result; the output item itself is folded away.
//
// On the request path these verbatim OpenAI items have no Anthropic equivalent, so
// they are dropped. Returns msgs unchanged when it holds no verbatim tool_search item.
func normalizeOpenAIToolSearchItems(ctx *schemas.BifrostContext, msgs []schemas.ResponsesMessage, isRequestMessage bool) []schemas.ResponsesMessage {
	isVerbatimToolSearch := func(m *schemas.ResponsesMessage) bool {
		return m.Type != nil && (*m.Type == schemas.ResponsesMessageTypeToolSearchCall ||
			*m.Type == schemas.ResponsesMessageTypeToolSearchOutput) && m.IsVerbatimItem() &&
			!isAnthropicToolSearchReplay(m)
	}
	if !slices.ContainsFunc(msgs, func(m schemas.ResponsesMessage) bool { return isVerbatimToolSearch(&m) }) {
		return msgs
	}
	searchName := anthropicClientToolSearchFrom(ctx)
	if searchName == "" {
		searchName = "tool_search"
	}
	out := make([]schemas.ResponsesMessage, 0, len(msgs))
	var pendingHosted []int // indices in out of hosted calls awaiting their outputs, oldest first
	for i := range msgs {
		msg := msgs[i]
		if !isVerbatimToolSearch(&msg) {
			out = append(out, msg)
			continue
		}
		if isRequestMessage {
			continue
		}
		if *msg.Type == schemas.ResponsesMessageTypeToolSearchOutput {
			if msg.IsClientToolSearchItem() || len(pendingHosted) == 0 {
				continue
			}
			// Hosted items carry call_id null, so an output pairs with the oldest call still
			// waiting; a call_id, when one is present, picks its own call.
			pick := 0
			if msg.ResponsesToolMessage != nil && msg.CallID != nil {
				for i, idx := range pendingHosted {
					if c := out[idx].ResponsesToolMessage.CallID; c != nil && *c == *msg.CallID {
						pick = i
						break
					}
				}
			}
			idx := pendingHosted[pick]
			pendingHosted = slices.Delete(pendingHosted, pick, pick+1)
			toolMsg := *out[idx].ResponsesToolMessage
			toolMsg.ResponsesToolSearchCall = &schemas.ResponsesToolSearchCall{ToolReferences: msg.ToolSearchOutputToolNames()}
			out[idx].ResponsesToolMessage = &toolMsg
			continue
		}
		var toolMsg schemas.ResponsesToolMessage
		if msg.ResponsesToolMessage != nil {
			toolMsg.CallID = msg.CallID
			toolMsg.Arguments = msg.Arguments
		}
		if msg.IsClientToolSearchItem() {
			if toolMsg.CallID == nil {
				continue
			}
			toolMsg.Name = schemas.Ptr(searchName)
			out = append(out, schemas.ResponsesMessage{
				ID:                   msg.ID,
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				Status:               msg.Status,
				ResponsesToolMessage: &toolMsg,
			})
			continue
		}
		// OpenAI's hosted search reads natural-language queries, as bm25 does.
		toolMsg.Name = schemas.Ptr(string(AnthropicToolNameToolSearchBM25))
		out = append(out, schemas.ResponsesMessage{
			ID:                   msg.ID,
			Type:                 msg.Type,
			Status:               msg.Status,
			ResponsesToolMessage: &toolMsg,
		})
		pendingHosted = append(pendingHosted, len(out)-1)
	}
	return out
}

// hostedToolSearchCall is a hosted tool_search_call the stream rendered and whose
// tool_search_output has not arrived yet.
type hostedToolSearchCall struct {
	toolUseID *string // the server_tool_use id the paired result must reference
	callID    *string // upstream call_id, nil for OpenAI hosted search
}

// isVerbatimToolSearchItem reports whether item is a tool_search_call or
// tool_search_output decoded verbatim from an OpenAI-shaped upstream.
func isVerbatimToolSearchItem(item *schemas.ResponsesMessage) bool {
	return item != nil && item.Type != nil &&
		(*item.Type == schemas.ResponsesMessageTypeToolSearchCall || *item.Type == schemas.ResponsesMessageTypeToolSearchOutput) &&
		item.IsVerbatimItem()
}

// openAIToolSearchItemStreamEvents renders a completed OpenAI tool search item as
// whole Anthropic blocks, allocating the block index only once a block is emitted, matching the
// non-streaming normalizeOpenAIToolSearchItems: a client-executed call becomes a
// tool_use for the caller's search function, a hosted call becomes server_tool_use,
// and the hosted output becomes the paired tool_search_tool_result.
func openAIToolSearchItemStreamEvents(ctx *schemas.BifrostContext, bifrostResp *schemas.BifrostResponsesStreamResponse) []*AnthropicStreamEvent {
	state := getOrCreateAnthropicToResponsesStreamState(ctx)
	item := bifrostResp.Item
	var callID, args *string
	if item.ResponsesToolMessage != nil {
		callID, args = item.CallID, item.Arguments
	}
	input := json.RawMessage("{}")
	if args != nil && *args != "" && json.Valid([]byte(*args)) {
		input = json.RawMessage(*args)
	}

	var block AnthropicContentBlock
	var partial *string
	switch {
	case *item.Type == schemas.ResponsesMessageTypeToolSearchCall && item.IsClientToolSearchItem():
		if callID == nil {
			return nil
		}
		name := anthropicClientToolSearchFrom(ctx)
		if name == "" {
			name = "tool_search"
		}
		block = AnthropicContentBlock{
			Type:  AnthropicContentBlockTypeToolUse,
			ID:    providerUtils.SanitizeAnthropicToolUseIDPtr(callID),
			Name:  schemas.Ptr(name),
			Input: json.RawMessage("{}"),
		}
		partial = schemas.Ptr(string(input))
	case *item.Type == schemas.ResponsesMessageTypeToolSearchCall:
		id := item.ID
		if callID != nil {
			id = callID
		}
		if id == nil {
			return nil
		}
		toolUseID := providerUtils.SanitizeAnthropicToolUseIDPtr(id)
		state.pendingHostedToolSearches = append(state.pendingHostedToolSearches, hostedToolSearchCall{toolUseID: toolUseID, callID: callID})
		block = AnthropicContentBlock{
			Type:  AnthropicContentBlockTypeServerToolUse,
			ID:    toolUseID,
			Name:  schemas.Ptr(string(AnthropicToolNameToolSearchBM25)),
			Input: input,
		}
	default:
		if item.IsClientToolSearchItem() || len(state.pendingHostedToolSearches) == 0 {
			return nil
		}
		// Same pairing as the non-streaming path: the oldest waiting call, unless the
		// output names its own call_id.
		pick := 0
		if callID != nil {
			for i, pending := range state.pendingHostedToolSearches {
				if pending.callID != nil && *pending.callID == *callID {
					pick = i
					break
				}
			}
		}
		toolUseID := state.pendingHostedToolSearches[pick].toolUseID
		state.pendingHostedToolSearches = slices.Delete(state.pendingHostedToolSearches, pick, pick+1)
		var refs []AnthropicContentBlock
		for _, name := range item.ToolSearchOutputToolNames() {
			refs = append(refs, AnthropicContentBlock{Type: AnthropicContentBlockTypeToolReference, ToolName: schemas.Ptr(name)})
		}
		block = anthropicToolSearchResultBlock(toolUseID, refs)
	}

	idx := state.allocBlockIndex(reverseStreamItemKey(bifrostResp))
	events := []*AnthropicStreamEvent{{Type: AnthropicStreamEventTypeContentBlockStart, Index: idx, ContentBlock: &block}}
	if partial != nil {
		events = append(events, &AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: idx,
			Delta: &AnthropicStreamDelta{Type: AnthropicStreamDeltaTypeInputJSON, PartialJSON: partial},
		})
	}
	return append(events, &AnthropicStreamEvent{Type: AnthropicStreamEventTypeContentBlockStop, Index: idx})
}

// anthropicToolSearchResultBlock builds a tool_search_tool_result in Anthropic's
// documented shape: the references sit in a tool_search_tool_search_result content
// object, not on the block itself.
func anthropicToolSearchResultBlock(toolUseID *string, refs []AnthropicContentBlock) AnthropicContentBlock {
	return AnthropicContentBlock{
		Type:      AnthropicContentBlockTypeToolSearchToolResult,
		ToolUseID: toolUseID,
		Content: &AnthropicContent{ContentObj: &AnthropicContentBlock{
			Type:           AnthropicContentBlockTypeToolSearchToolSearchResult,
			ToolReferences: refs,
		}},
	}
}

// isAnthropicCodeExecutionToolName reports whether name is one of the code
// execution sub-tools (code_execution_20250825+ surfaces bash + text_editor;
// code_execution is the legacy Python sub-tool).
// anthropicToolSearchArguments carries a tool-search server_tool_use.input onto the
// neutral item's Arguments. Anthropic requires the client to echo this block back
// unchanged on the next turn, so the query the model searched with has to survive the
// neutral layer; an absent or empty input stays nil so the rebuild falls back to {}.
func anthropicToolSearchArguments(input json.RawMessage) *string {
	if len(input) == 0 {
		return nil
	}
	return schemas.Ptr(string(input))
}

// isAnthropicToolSearchToolName reports whether a server_tool_use block names one
// of the two tool-search variants. Regex and bm25 are not interchangeable (Python
// re.search patterns vs. natural language), but both are server-side searches and
// both produce a tool_search_tool_result.
func isAnthropicToolSearchToolName(name string) bool {
	switch AnthropicToolName(name) {
	case AnthropicToolNameToolSearchRegex, AnthropicToolNameToolSearchBM25:
		return true
	default:
		return false
	}
}

// isAnthropicToolSearchReplay reports whether a verbatim tool_search_call is a Claude
// server search echoed back through /v1/responses; OpenAI search items carry no name.
func isAnthropicToolSearchReplay(m *schemas.ResponsesMessage) bool {
	return m.ResponsesToolMessage != nil && m.Name != nil && isAnthropicToolSearchToolName(*m.Name)
}

func isAnthropicCodeExecutionToolName(name string) bool {
	switch AnthropicToolName(name) {
	case AnthropicToolNameCodeExecution, AnthropicToolNameBashCodeExecution, AnthropicToolNameTextEditorCodeExecution:
		return true
	default:
		return false
	}
}

// anthropicCodeExecResultBlockType maps a code-execution sub-tool name to its
// outer *_tool_result block type.
func anthropicCodeExecResultBlockType(toolName string) AnthropicContentBlockType {
	switch AnthropicToolName(toolName) {
	case AnthropicToolNameBashCodeExecution:
		return AnthropicContentBlockTypeBashCodeExecutionToolResult
	case AnthropicToolNameTextEditorCodeExecution:
		return AnthropicContentBlockTypeTextEditorCodeExecutionToolResult
	default:
		return AnthropicContentBlockTypeCodeExecutionToolResult
	}
}

// anthropicCodeExecInnerResultType maps a code-execution sub-tool name to its
// inner result-content discriminator (used when the stored result type is absent).
func anthropicCodeExecInnerResultType(toolName string) AnthropicContentBlockType {
	switch AnthropicToolName(toolName) {
	case AnthropicToolNameBashCodeExecution:
		return AnthropicContentBlockTypeBashCodeExecutionResult
	case AnthropicToolNameTextEditorCodeExecution:
		return AnthropicContentBlockTypeTextEditorCodeExecutionResult
	default:
		return AnthropicContentBlockTypeCodeExecutionResult
	}
}

// anthropicCodeExecOutputBlockType maps a code-execution sub-tool name to the
// file-output block type emitted inside a result's content array.
func anthropicCodeExecOutputBlockType(toolName string) AnthropicContentBlockType {
	if AnthropicToolName(toolName) == AnthropicToolNameBashCodeExecution {
		return AnthropicContentBlockTypeBashCodeExecutionOutput
	}
	return AnthropicContentBlockTypeCodeExecutionOutput
}

// buildBifrostCodeExecutionCall converts a code-execution server_tool_use block
// into a neutral code_interpreter_call message that also carries the Anthropic
// fidelity (sub-tool name, verbatim input, caller). The paired *_tool_result is
// attached later by attachAnthropicCodeExecutionResult.
func buildBifrostCodeExecutionCall(block AnthropicContentBlock) schemas.ResponsesMessage {
	carry := &schemas.ResponsesCodeExecutionCall{}
	if block.Name != nil {
		carry.ToolName = *block.Name
	}
	ci := &schemas.ResponsesCodeInterpreterToolCall{}

	if len(block.Input) > 0 {
		raw := string(block.Input)
		carry.Input = &raw
		// Populate the neutral "code" for OpenAI-compatible consumers: Python uses
		// "code", bash uses "command". text_editor verbs are not runnable code, so
		// the neutral code stays empty and only the carry input round-trips them.
		switch AnthropicToolName(carry.ToolName) {
		case AnthropicToolNameCodeExecution:
			if c := providerUtils.GetJSONField(block.Input, "code"); c.Exists() && c.Type == gjson.String {
				ci.Code = schemas.Ptr(c.Str)
			}
		case AnthropicToolNameBashCodeExecution:
			if c := providerUtils.GetJSONField(block.Input, "command"); c.Exists() && c.Type == gjson.String {
				ci.Code = schemas.Ptr(c.Str)
			}
		}
	}

	if block.Caller != nil {
		carry.Caller = &schemas.ResponsesToolCaller{
			Type:   string(block.Caller.Type),
			ToolID: block.Caller.ToolID,
		}
	}

	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
		ID:   block.ID,
		// in_progress until attachAnthropicCodeExecutionResult finds its result.
		Status: schemas.Ptr("in_progress"),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:                           block.ID,
			ResponsesCodeInterpreterToolCall: ci,
			ResponsesCodeExecutionCall:       carry,
		},
	}
}

// newCodeExecResultOnlyCall builds the code_interpreter_call for a *_tool_result whose
// server_tool_use was sent in an earlier assistant message (a call Anthropic deferred).
func newCodeExecResultOnlyCall(toolUseID string, block AnthropicContentBlock) schemas.ResponsesMessage {
	toolName := AnthropicToolNameCodeExecution
	switch block.Type {
	case AnthropicContentBlockTypeBashCodeExecutionToolResult:
		toolName = AnthropicToolNameBashCodeExecution
	case AnthropicContentBlockTypeTextEditorCodeExecutionToolResult:
		toolName = AnthropicToolNameTextEditorCodeExecution
	}
	msgs := []schemas.ResponsesMessage{{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
		ID:   schemas.Ptr(toolUseID),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID:                     schemas.Ptr(toolUseID),
			ResponsesCodeExecutionCall: &schemas.ResponsesCodeExecutionCall{ToolName: string(toolName), ResultOnly: true},
		},
	}}
	attachAnthropicCodeExecutionResult(msgs, toolUseID, block)
	return msgs[0]
}

// isCodeExecResultOnlyCall reports whether msg is the late result of a deferred call.
func isCodeExecResultOnlyCall(msg *schemas.ResponsesMessage) bool {
	if msg == nil || msg.ResponsesToolMessage == nil {
		return false
	}
	tm := msg.ResponsesToolMessage
	return tm.ResponsesCodeExecutionCall != nil && tm.ResultOnly
}

// isCodeExecPendingCall reports whether msg is an Anthropic code-execution call with no
// result yet (Anthropic deferred it), which replays as a bare server_tool_use. Calls of
// other providers keep the synthesized result. The carry is absent on items replayed
// through an OpenAI-format surface, so only the status, outputs and id are required.
func isCodeExecPendingCall(msg *schemas.ResponsesMessage) bool {
	if msg == nil || msg.Status == nil || *msg.Status != "in_progress" || msg.ResponsesToolMessage == nil {
		return false
	}
	tm := msg.ResponsesToolMessage
	if ci := tm.ResponsesCodeInterpreterToolCall; ci != nil && len(ci.Outputs) > 0 {
		return false
	}
	if cec := tm.ResponsesCodeExecutionCall; cec != nil &&
		(cec.ResultType != "" || cec.Stdout != nil || cec.Stderr != nil || cec.ReturnCode != nil || cec.ErrorCode != nil) {
		return false
	}
	id := msg.ID
	if tm.CallID != nil {
		id = tm.CallID
	}
	return id != nil && strings.HasPrefix(*id, anthropicServerToolUseIDPrefix)
}

// attachAnthropicCodeExecutionResult finds the most recent code_interpreter_call
// matching toolUseID and folds the *_tool_result block onto it — both the
// Anthropic fidelity carry and the neutral code_interpreter outputs. It reports
// whether a matching call was found.
func attachAnthropicCodeExecutionResult(msgs []schemas.ResponsesMessage, toolUseID string, block AnthropicContentBlock) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := &msgs[i]
		if msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeCodeInterpreterCall {
			continue
		}
		if msg.ResponsesToolMessage == nil || msg.ResponsesToolMessage.CallID == nil ||
			*msg.ResponsesToolMessage.CallID != toolUseID {
			continue
		}

		tm := msg.ResponsesToolMessage
		if tm.ResponsesCodeExecutionCall == nil {
			tm.ResponsesCodeExecutionCall = &schemas.ResponsesCodeExecutionCall{}
		}
		if tm.ResponsesCodeInterpreterToolCall == nil {
			tm.ResponsesCodeInterpreterToolCall = &schemas.ResponsesCodeInterpreterToolCall{}
		}
		carry := tm.ResponsesCodeExecutionCall
		ci := tm.ResponsesCodeInterpreterToolCall

		// content is a single object on the wire (ContentObj); UnmarshalJSON may
		// wrap it into ContentBlocks instead, so accept either.
		var inner *AnthropicContentBlock
		if c := block.Content; c != nil {
			inner = c.ContentObj
			if inner == nil && len(c.ContentBlocks) > 0 {
				inner = &c.ContentBlocks[0]
			}
		}
		if inner != nil {
			carry.ResultType = string(inner.Type)
			carry.Stdout = inner.Stdout
			carry.Stderr = inner.Stderr
			carry.ReturnCode = inner.ReturnCode
			carry.EncryptedStdout = inner.EncryptedStdout
			carry.FileType = inner.FileType
			carry.StartLine = inner.StartLine
			carry.NumLines = inner.NumLines
			carry.TotalLines = inner.TotalLines
			carry.IsFileUpdate = inner.IsFileUpdate
			carry.OldStart = inner.OldStart
			carry.OldLines = inner.OldLines
			carry.NewStart = inner.NewStart
			carry.NewLines = inner.NewLines
			carry.Lines = inner.Lines
			carry.ErrorCode = inner.ErrorCode

			// The inner result's own "content" is either a string (text_editor view
			// file contents) or an array of file-output blocks (bash/python files).
			if ic := inner.Content; ic != nil {
				if ic.ContentStr != nil {
					carry.FileContent = ic.ContentStr
				}
				for _, fb := range ic.ContentBlocks {
					if fb.FileID != nil {
						carry.Files = append(carry.Files, schemas.ResponsesCodeExecutionFileOutput{FileID: *fb.FileID})
					}
				}
			}

			// Neutral OpenAI-compatible view: stdout becomes a logs output.
			if inner.Stdout != nil && *inner.Stdout != "" {
				ci.Outputs = append(ci.Outputs, schemas.ResponsesCodeInterpreterOutput{
					ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{
						Type: "logs",
						Logs: *inner.Stdout,
					},
				})
			}
		}

		// The caller union may also appear on the result block.
		if block.Caller != nil && carry.Caller == nil {
			carry.Caller = &schemas.ResponsesToolCaller{
				Type:   string(block.Caller.Type),
				ToolID: block.Caller.ToolID,
			}
		}

		msg.Status = schemas.Ptr("completed")
		if carry.ErrorCode != nil {
			msg.Status = schemas.Ptr("failed")
		}
		return true
	}
	return false
}

// convertBifrostCodeExecCallToAnthropicBlocks rebuilds the Anthropic
// server_tool_use + *_code_execution_tool_result block pair from a neutral
// code_interpreter_call carrying ResponsesCodeExecutionCall. A deferred call
// (isCodeExecPendingCall) yields the bare server_tool_use and its late result
// (isCodeExecResultOnlyCall) only the *_tool_result, so each turn is rebuilt as sent.
func convertBifrostCodeExecCallToAnthropicBlocks(msg *schemas.ResponsesMessage) []AnthropicContentBlock {
	tm := msg.ResponsesToolMessage
	if tm == nil {
		return nil
	}
	cec := tm.ResponsesCodeExecutionCall
	ci := tm.ResponsesCodeInterpreterToolCall
	if cec == nil && ci == nil {
		return nil
	}
	if cec == nil {
		// OpenAI-origin code_interpreter_call without the Anthropic carry: synthesize
		// the fidelity from the neutral fields so it still round-trips to Anthropic.
		cec = &schemas.ResponsesCodeExecutionCall{}
	}

	var toolUseID *string
	if tm.CallID != nil {
		toolUseID = tm.CallID
	} else {
		toolUseID = msg.ID
	}
	toolUseID = providerUtils.SanitizeAnthropicToolUseIDPtr(toolUseID)

	toolName := cec.ToolName
	if toolName == "" {
		toolName = string(AnthropicToolNameCodeExecution)
	}

	// 1. server_tool_use block.
	serverToolUse := AnthropicContentBlock{
		Type: AnthropicContentBlockTypeServerToolUse,
		ID:   toolUseID,
		Name: schemas.Ptr(toolName),
	}
	if cec.Input != nil {
		serverToolUse.Input = json.RawMessage(*cec.Input)
	} else if ci != nil && ci.Code != nil {
		// Reconstruct a minimal input from the neutral code field.
		key := "code"
		if AnthropicToolName(toolName) == AnthropicToolNameBashCodeExecution {
			key = "command"
		}
		if inputBytes, err := providerUtils.MarshalSorted(map[string]interface{}{key: *ci.Code}); err == nil {
			serverToolUse.Input = json.RawMessage(inputBytes)
		}
	}
	if cec.Caller != nil {
		serverToolUse.Caller = &AnthropicToolCaller{
			Type:   AnthropicToolCallerType(cec.Caller.Type),
			ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(cec.Caller.ToolID),
		}
	}

	if isCodeExecPendingCall(msg) {
		return []AnthropicContentBlock{serverToolUse}
	}

	// 2. inner result-content object.
	stdout, stderr, returnCode := cec.Stdout, cec.Stderr, cec.ReturnCode
	if stdout == nil && stderr == nil && ci != nil {
		// OpenAI- or Gemini-origin: fold the first logs output back in. A failed call
		// carries its outcome on the status, so its logs are the error output.
		failed := msg.Status != nil && *msg.Status == "failed"
		for _, o := range ci.Outputs {
			if o.ResponsesCodeInterpreterOutputLogs != nil {
				logs := o.ResponsesCodeInterpreterOutputLogs.Logs
				if failed {
					stderr = &logs
					if returnCode == nil {
						returnCode = schemas.Ptr(1)
					}
				} else {
					stdout = &logs
				}
				break
			}
		}
	}
	inner := AnthropicContentBlock{
		Type:            AnthropicContentBlockType(cec.ResultType),
		Stdout:          stdout,
		Stderr:          stderr,
		ReturnCode:      returnCode,
		EncryptedStdout: cec.EncryptedStdout,
		FileType:        cec.FileType,
		StartLine:       cec.StartLine,
		NumLines:        cec.NumLines,
		TotalLines:      cec.TotalLines,
		IsFileUpdate:    cec.IsFileUpdate,
		OldStart:        cec.OldStart,
		OldLines:        cec.OldLines,
		NewStart:        cec.NewStart,
		NewLines:        cec.NewLines,
		Lines:           cec.Lines,
		ErrorCode:       cec.ErrorCode,
	}
	if inner.Type == "" {
		inner.Type = anthropicCodeExecInnerResultType(toolName)
	}

	// Rebuild the inner result's own "content": text_editor view file contents
	// (string) and/or generated file outputs (array of *_code_execution_output).
	var innerContent *AnthropicContent
	if cec.FileContent != nil {
		innerContent = &AnthropicContent{ContentStr: cec.FileContent}
	}
	if len(cec.Files) > 0 {
		outputType := anthropicCodeExecOutputBlockType(toolName)
		fileBlocks := make([]AnthropicContentBlock, 0, len(cec.Files))
		for _, f := range cec.Files {
			fileID := f.FileID
			fileBlocks = append(fileBlocks, AnthropicContentBlock{Type: outputType, FileID: &fileID})
		}
		if innerContent == nil {
			innerContent = &AnthropicContent{}
		}
		innerContent.ContentBlocks = fileBlocks
	}

	if innerContent == nil {
		switch inner.Type {
		case AnthropicContentBlockTypeCodeExecutionResult,
			AnthropicContentBlockTypeBashCodeExecutionResult,
			AnthropicContentBlockTypeEncryptedCodeExecutionResult:
			innerContent = &AnthropicContent{ContentBlocks: []AnthropicContentBlock{}}
		}
	}
	inner.Content = innerContent

	// 3. outer *_tool_result block wrapping the inner content object.
	resultBlock := AnthropicContentBlock{
		Type:      anthropicCodeExecResultBlockType(toolName),
		ToolUseID: toolUseID,
		Content:   &AnthropicContent{ContentObj: &inner},
	}
	if cec.Caller != nil {
		resultBlock.Caller = &AnthropicToolCaller{
			Type:   AnthropicToolCallerType(cec.Caller.Type),
			ToolID: providerUtils.SanitizeAnthropicToolUseIDPtr(cec.Caller.ToolID),
		}
	}

	if cec.ResultOnly {
		return []AnthropicContentBlock{resultBlock}
	}
	return []AnthropicContentBlock{serverToolUse, resultBlock}
}

// convertBifrostUnsupportedToolCallToAnthropicMessage converts unsupported tool calls to text messages
func convertBifrostUnsupportedToolCallToAnthropicMessage(msg *schemas.ResponsesMessage, msgType schemas.ResponsesMessageType) *AnthropicMessage {
	if msg.ResponsesToolMessage != nil {
		var description string
		if msg.ResponsesToolMessage.Name != nil {
			description = fmt.Sprintf("Tool call: %s", *msg.ResponsesToolMessage.Name)
			if msg.ResponsesToolMessage.Arguments != nil {
				description += fmt.Sprintf(" with arguments: %s", *msg.ResponsesToolMessage.Arguments)
			}
		} else {
			description = fmt.Sprintf("Tool call of type: %s", msgType)
			// shell_call and local_shell_call put their commands in "action" and
			// apply_patch_call its edit in "operation", not in name or arguments, so
			// replay loses them unless both are rendered too.
			if msg.ResponsesToolMessage.Action != nil {
				if action, err := schemas.Marshal(msg.ResponsesToolMessage.Action); err == nil {
					description += fmt.Sprintf(" with action: %s", action)
				}
			}
			if msg.ResponsesToolMessage.ResponsesApplyPatchCall != nil && msg.ResponsesToolMessage.Operation != nil {
				if operation, err := schemas.Marshal(msg.ResponsesToolMessage.Operation); err == nil {
					description += fmt.Sprintf(" with operation: %s", operation)
				}
			}
		}

		return &AnthropicMessage{
			Role: AnthropicMessageRoleAssistant,
			Content: AnthropicContent{
				ContentBlocks: []AnthropicContentBlock{{
					Type: AnthropicContentBlockTypeText,
					Text: &description,
				}},
			},
		}
	}
	return nil
}

// convertBifrostComputerCallOutputToAnthropicMessage converts a Bifrost computer call output to Anthropic message
func convertBifrostComputerCallOutputToAnthropicMessage(msg *schemas.ResponsesMessage) *AnthropicMessage {
	if msg.ResponsesToolMessage != nil {
		toolResultBlock := AnthropicContentBlock{
			Type:      AnthropicContentBlockTypeToolResult,
			ToolUseID: providerUtils.SanitizeAnthropicToolUseIDPtr(msg.ResponsesToolMessage.CallID),
		}

		if msg.ResponsesToolMessage.Output != nil {
			toolResultBlock.Content = convertToolOutputToAnthropicContent(msg.ResponsesToolMessage.Output)
		}

		return &AnthropicMessage{
			Role: AnthropicMessageRoleUser,
			Content: AnthropicContent{
				ContentBlocks: []AnthropicContentBlock{toolResultBlock},
			},
		}
	}
	return nil
}

// shellCallOutputReplayText renders shell output for replay: the streams plus each command's
// outcome, which ShellCallOutputText leaves out.
func shellCallOutputReplayText(output []schemas.ResponsesShellCallOutputContent) string {
	var sb strings.Builder
	write := func(text string) {
		if text == "" {
			return
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(text)
	}
	for _, content := range output {
		write(content.Stdout)
		write(content.Stderr)
		switch content.Outcome.Type {
		case "timeout":
			write("[command timed out]")
		case "exit":
			if content.Outcome.ExitCode != nil {
				write(fmt.Sprintf("[exit code %d]", *content.Outcome.ExitCode))
			}
		}
	}
	return sb.String()
}

// toolOutputFailureReplayText renders a tool output that carries no text of its own
// but did report a failure, so the replayed turn still shows the call ran and failed
// instead of losing it entirely. Returns "" when there is no failure to report.
func toolOutputFailureReplayText(msg *schemas.ResponsesMessage) string {
	detail := msg.ResponsesToolMessage.Error.Text()
	failed := msg.Status != nil && (*msg.Status == "failed" || *msg.Status == "incomplete")

	switch {
	case detail != "" && failed:
		return "[tool call failed: " + detail + "]"
	case detail != "":
		return "[tool call error: " + detail + "]"
	case failed:
		return "[tool call failed]"
	}
	return ""
}

// convertBifrostToolOutputToAnthropicMessage converts tool outputs to user messages
func convertBifrostToolOutputToAnthropicMessage(msg *schemas.ResponsesMessage) *AnthropicMessage {
	if msg.ResponsesToolMessage != nil {
		var outputText string
		// Try to extract output text based on tool type
		if output := msg.ResponsesToolMessage.Output; output != nil {
			if output.ResponsesToolCallOutputStr != nil {
				outputText = *output.ResponsesToolCallOutputStr
			} else if len(output.ResponsesShellCallOutput) > 0 {
				// a silent command still has to show up, or the turn loses that it ran.
				outputText = shellCallOutputReplayText(output.ResponsesShellCallOutput)
				if outputText == "" {
					outputText = "[no output]"
				}
			}
		}

		if outputText == "" {
			outputText = toolOutputFailureReplayText(msg)
		}

		if outputText != "" {
			return &AnthropicMessage{
				Role: AnthropicMessageRoleUser,
				Content: AnthropicContent{
					ContentBlocks: []AnthropicContentBlock{{
						Type: AnthropicContentBlockTypeText,
						Text: &outputText,
					}},
				},
			}
		}
	}
	return nil
}

// convertAnthropicToolToBifrost converts AnthropicTool to schemas.Tool
func convertAnthropicToolToBifrost(tool *AnthropicTool) *schemas.ResponsesTool {
	if tool == nil {
		return nil
	}

	// Skip mcp_toolset entries — these are merged with mcp_servers in ToBifrostResponsesRequest
	if tool.MCPToolset != nil {
		return nil
	}

	// Handle special tool types first
	if tool.Type != nil {
		// Version-dated server search tools ship new versions regularly; match them by
		// prefix so a newer version (e.g. web_fetch_20260318) is recognized as a server
		// tool instead of falling through to the client-function default at the end of
		// this function. Preserve the requested version through the neutral schema,
		// as the code_execution and text_editor branches below already do.
		switch typeStr := string(*tool.Type); {
		case strings.HasPrefix(typeStr, "web_search_"):
			bifrostTool := &schemas.ResponsesTool{
				Type:                   schemas.ResponsesToolTypeWebSearch,
				ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{Version: (*string)(tool.Type)},
			}
			if tool.AnthropicToolWebSearch != nil {
				bifrostTool.ResponsesToolWebSearch.Filters = &schemas.ResponsesToolWebSearchFilters{
					AllowedDomains: tool.AnthropicToolWebSearch.AllowedDomains,
					BlockedDomains: tool.AnthropicToolWebSearch.BlockedDomains,
				}
				if tool.AnthropicToolWebSearch.MaxUses != nil {
					bifrostTool.ResponsesToolWebSearch.MaxUses = tool.AnthropicToolWebSearch.MaxUses
				}
				if tool.AnthropicToolWebSearch.UserLocation != nil {
					bifrostTool.ResponsesToolWebSearch.UserLocation = &schemas.ResponsesToolWebSearchUserLocation{
						Type:     tool.AnthropicToolWebSearch.UserLocation.Type,
						City:     tool.AnthropicToolWebSearch.UserLocation.City,
						Country:  tool.AnthropicToolWebSearch.UserLocation.Country,
						Timezone: tool.AnthropicToolWebSearch.UserLocation.Timezone,
					}
				}
			}

			return bifrostTool

		case strings.HasPrefix(typeStr, "web_fetch_"):
			bifrostTool := &schemas.ResponsesTool{
				Type:                  schemas.ResponsesToolTypeWebFetch,
				ResponsesToolWebFetch: &schemas.ResponsesToolWebFetch{Version: (*string)(tool.Type)},
			}
			if tool.AnthropicToolWebFetch != nil {
				webFetch := bifrostTool.ResponsesToolWebFetch
				source := tool.AnthropicToolWebFetch
				webFetch.MaxUses = source.MaxUses
				webFetch.MaxContentTokens = source.MaxContentTokens
				webFetch.UseCache = source.UseCache
				webFetch.ResponseInclusion = source.ResponseInclusion
				if len(source.AllowedDomains) > 0 || len(source.BlockedDomains) > 0 {
					webFetch.Filters = &schemas.ResponsesToolWebSearchFilters{
						AllowedDomains: source.AllowedDomains,
						BlockedDomains: source.BlockedDomains,
					}
				}
			}
			return bifrostTool
		}

		switch *tool.Type {
		case AnthropicToolTypeComputerToolset20260801, AnthropicToolTypeComputer20250124, AnthropicToolTypeComputer20251124:
			return convertAnthropicToResponsesComputerTool(tool)

		case AnthropicToolTypeCodeExecution20250522, AnthropicToolTypeCodeExecution,
			AnthropicToolTypeCodeExecution20260120, AnthropicToolTypeCodeExecution20260521:
			// Preserve the exact requested version so its capability tier
			// (bash/file vs. PTC+REPL vs. disclosed time limit) round-trips.
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeCodeInterpreter,
				ResponsesToolCodeInterpreter: &schemas.ResponsesToolCodeInterpreter{
					Version: schemas.Ptr(string(*tool.Type)),
				},
			}

		case AnthropicToolTypeMemory20250818:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeMemory,
				Name: &tool.Name,
			}

		case AnthropicToolTypeToolSearchBM25, AnthropicToolTypeToolSearchBM2520251119,
			AnthropicToolTypeToolSearchRegex, AnthropicToolTypeToolSearchRegex20251119:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeToolSearch,
				Name: &tool.Name,
			}

		case AnthropicToolTypeBash20250124:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeLocalShell,
			}

		case AnthropicToolTypeTextEditor20250124:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250124),
				Name: &tool.Name,
			}
		case AnthropicToolTypeTextEditor20250429:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250429),
				Name: &tool.Name,
			}
		case AnthropicToolTypeTextEditor20250728:
			return &schemas.ResponsesTool{
				Type: schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250728),
				Name: &tool.Name,
			}

		case AnthropicToolTypeAdvisor20260301:
			bifrostTool := &schemas.ResponsesTool{
				Type: schemas.ResponsesToolTypeAdvisor,
			}
			if tool.AnthropicToolAdvisor != nil {
				bifrostTool.ResponsesToolAdvisor = &schemas.ResponsesToolAdvisor{
					Model:     tool.AnthropicToolAdvisor.Model,
					MaxUses:   tool.AnthropicToolAdvisor.MaxUses,
					MaxTokens: tool.AnthropicToolAdvisor.MaxTokens,
				}
				if tool.AnthropicToolAdvisor.Caching != nil {
					bifrostTool.ResponsesToolAdvisor.Caching = &schemas.ResponsesToolAdvisorCaching{
						Type: tool.AnthropicToolAdvisor.Caching.Type,
						TTL:  tool.AnthropicToolAdvisor.Caching.TTL,
					}
				}
			}
			return bifrostTool
		}
	}

	// Handle custom/default tool type (function)
	bifrostTool := &schemas.ResponsesTool{
		Type:        schemas.ResponsesToolTypeFunction,
		Name:        &tool.Name,
		Description: tool.Description,
	}

	if tool.InputSchema != nil || tool.Strict != nil {
		bifrostTool.ResponsesToolFunction = &schemas.ResponsesToolFunction{
			Parameters: tool.InputSchema,
			Strict:     tool.Strict,
		}
	}

	if tool.CacheControl != nil {
		bifrostTool.CacheControl = tool.CacheControl
	}

	return bifrostTool
}

// convertAnthropicToolChoiceToBifrost converts AnthropicToolChoice to schemas.ToolChoice
func convertAnthropicToolChoiceToBifrost(toolChoice *AnthropicToolChoice) *schemas.ResponsesToolChoice {
	if toolChoice == nil {
		return nil
	}

	bifrostToolChoice := &schemas.ResponsesToolChoice{}

	// Handle string format
	if toolChoice.Type != "" {
		switch toolChoice.Type {
		case "auto":
			bifrostToolChoice.ResponsesToolChoiceStr = schemas.Ptr(string(schemas.ResponsesToolChoiceTypeAuto))
		case "any":
			bifrostToolChoice.ResponsesToolChoiceStr = schemas.Ptr(string(schemas.ResponsesToolChoiceTypeAny))
		case "none":
			bifrostToolChoice.ResponsesToolChoiceStr = schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))
		case "tool":
			// Handle forced tool choice with specific function name
			bifrostToolChoice.ResponsesToolChoiceStruct = &schemas.ResponsesToolChoiceStruct{
				Type: schemas.ResponsesToolChoiceTypeFunction,
				Name: &toolChoice.Name,
			}
			return bifrostToolChoice
		default:
			bifrostToolChoice.ResponsesToolChoiceStr = schemas.Ptr(string(schemas.ResponsesToolChoiceTypeAuto))
		}
	}

	return bifrostToolChoice
}

// flushPendingContentBlocks is a helper that flushes accumulated content blocks into an assistant message
func flushPendingContentBlocks(
	pendingContentBlocks []AnthropicContentBlock,
	currentAssistantMessage *AnthropicMessage,
	anthropicMessages []AnthropicMessage,
) ([]AnthropicContentBlock, *AnthropicMessage, []AnthropicMessage) {
	if len(pendingContentBlocks) > 0 && currentAssistantMessage != nil {
		// Copy the slice to avoid aliasing issues
		copied := make([]AnthropicContentBlock, len(pendingContentBlocks))
		copy(copied, pendingContentBlocks)
		currentAssistantMessage.Content = AnthropicContent{
			ContentBlocks: copied,
		}
		anthropicMessages = append(anthropicMessages, *currentAssistantMessage)
		// Return nil values to indicate flushed state
		return nil, nil, anthropicMessages
	}
	// Return unchanged values if no flush was needed
	return pendingContentBlocks, currentAssistantMessage, anthropicMessages
}

// convertToolOutputToAnthropicContent converts tool output to Anthropic content format
func convertToolOutputToAnthropicContent(output *schemas.ResponsesToolMessageOutputStruct) *AnthropicContent {
	if output == nil {
		return nil
	}

	if output.ResponsesToolCallOutputStr != nil {
		return &AnthropicContent{
			ContentStr: output.ResponsesToolCallOutputStr,
		}
	}

	if len(output.ResponsesShellCallOutput) > 0 {
		text := schemas.ShellCallOutputText(output.ResponsesShellCallOutput)
		if text == "" {
			text = "[no output]"
		}
		return &AnthropicContent{ContentStr: &text}
	}

	if output.ResponsesFunctionToolCallOutputBlocks != nil {
		var resultBlocks []AnthropicContentBlock
		for _, block := range output.ResponsesFunctionToolCallOutputBlocks {
			if converted := convertContentBlockToAnthropic(block); converted != nil {
				resultBlocks = append(resultBlocks, *converted)
			}
		}
		if len(resultBlocks) > 0 {
			return &AnthropicContent{
				ContentBlocks: resultBlocks,
			}
		}
	}

	if output.ResponsesComputerToolCallOutput != nil && output.ResponsesComputerToolCallOutput.ImageURL != nil {
		imgBlock := ConvertToAnthropicImageBlock(schemas.ChatContentBlock{
			Type: schemas.ChatContentBlockTypeImage,
			ImageURLStruct: &schemas.ChatInputImage{
				URL: *output.ResponsesComputerToolCallOutput.ImageURL,
			},
		})
		return &AnthropicContent{
			ContentBlocks: []AnthropicContentBlock{imgBlock},
		}
	}

	return nil
}

// convertBifrostToolsToAnthropic converts all Bifrost tools to Anthropic tools and MCP servers.
// It handles context-dependent conversions like code_interpreter, which must be skipped when
// a web_search or web_fetch version that auto-injects code_execution is sent.
func convertBifrostToolsToAnthropic(caps schemas.ModelCaps, tools []schemas.ResponsesTool, provider schemas.ModelProvider) ([]AnthropicTool, []AnthropicMCPServerV2, error) {
	// Anthropic auto-injects code_execution beside the 2026 web tool versions, so an
	// explicit one conflicts there. Older versions inject nothing and keep the declared tool.
	hasWebSearchOrFetch := webToolsSupplyCodeExecution(caps, tools, provider)

	// An OpenAI-origin "programmatic" caller has to be renamed to the code execution
	// version this request runs on, and that version may have to be raised to reach it.
	// Resolve against the tools actually sent: beside an auto-injecting web tool a
	// code_interpreter is dropped.
	sentTools := tools
	if hasWebSearchOrFetch {
		sentTools = slices.DeleteFunc(slices.Clone(tools), func(t schemas.ResponsesTool) bool {
			return t.Type == schemas.ResponsesToolTypeCodeInterpreter
		})
	}
	programmaticCaller, codeExecEmitVersion := "", ""
	for _, tool := range sentTools {
		if tool.Type == schemas.ResponsesToolTypeMCP && tool.ResponsesToolMCP != nil {
			continue
		}
		if hasProgrammaticCaller(tool.AllowedCallers) {
			declaredVersion, hasCodeExecution := declaredCodeExecutionVersion(sentTools)
			programmaticCaller, codeExecEmitVersion = resolveAnthropicProgrammaticCaller(declaredVersion, hasCodeExecution)
			if programmaticCaller == "" {
				// Dropping it would silently widen the tool to any caller.
				return nil, nil, fmt.Errorf("code execution version %q has no allowed_callers value, so a tool restricted to programmatic callers cannot be expressed; declare code_execution_20250825 or newer", declaredVersion)
			}
			break
		}
	}

	anthropicTools := []AnthropicTool{}
	mcpServers := []AnthropicMCPServerV2{}
	for _, tool := range tools {
		if tool.Type == schemas.ResponsesToolTypeMCP && tool.ResponsesToolMCP != nil {
			server, toolset := convertBifrostMCPToolToAnthropicNew(&tool)
			if server != nil {
				mcpServers = append(mcpServers, *server)
			}
			if toolset != nil {
				mcpTool := AnthropicTool{MCPToolset: toolset}
				applyResponsesToolAnthropicFlags(&mcpTool, &tool, programmaticCaller)
				anthropicTools = append(anthropicTools, mcpTool)
			}
			continue
		}
		toolForConversion := &tool
		if codeExecEmitVersion != "" && tool.Type == schemas.ResponsesToolTypeCodeInterpreter {
			toolCopy := tool
			codeInterpreterCopy := schemas.ResponsesToolCodeInterpreter{}
			if tool.ResponsesToolCodeInterpreter != nil {
				codeInterpreterCopy = *tool.ResponsesToolCodeInterpreter
			}
			codeInterpreterCopy.Version = schemas.Ptr(codeExecEmitVersion)
			toolCopy.ResponsesToolCodeInterpreter = &codeInterpreterCopy
			toolForConversion = &toolCopy
		}
		if tool.ResponsesToolFunction != nil && tool.ResponsesToolFunction.Parameters != nil {
			normalized, err := NormalizeAnthropicToolInputSchema(tool.ResponsesToolFunction.Parameters)
			if err != nil {
				return nil, nil, err
			}
			toolCopy := *toolForConversion
			functionCopy := *tool.ResponsesToolFunction
			functionCopy.Parameters = normalized
			toolCopy.ResponsesToolFunction = &functionCopy
			toolForConversion = &toolCopy
		}
		anthropicTool := convertBifrostToolToAnthropic(caps, toolForConversion, provider, hasWebSearchOrFetch)
		if anthropicTool != nil {
			applyResponsesToolAnthropicFlags(anthropicTool, &tool, programmaticCaller)
			anthropicTools = append(anthropicTools, *anthropicTool)
		}
	}
	return anthropicTools, mcpServers, nil
}

// applyAnthropicToolFlagsToResponsesTool propagates the Anthropic-native tool
// flags (DeferLoading, AllowedCallers, InputExamples, EagerInputStreaming,
// CacheControl) in the inbound direction: from the incoming AnthropicTool onto the neutral
// ResponsesTool when the native Anthropic /v1/messages endpoint is the entry
// point. Called once per converted tool so every return path inside
// convertAnthropicToolToBifrost benefits.
func applyAnthropicToolFlagsToResponsesTool(at *AnthropicTool, rt *schemas.ResponsesTool) {
	if at == nil || rt == nil {
		return
	}
	if at.DeferLoading != nil {
		rt.DeferLoading = at.DeferLoading
	}
	if len(at.AllowedCallers) > 0 {
		rt.AllowedCallers = at.AllowedCallers
	}
	if len(at.InputExamples) > 0 {
		rt.InputExamples = make([]schemas.ChatToolInputExample, len(at.InputExamples))
		for i, ex := range at.InputExamples {
			rt.InputExamples[i] = schemas.ChatToolInputExample{
				Input:       ex.Input,
				Description: ex.Description,
			}
		}
	}
	if at.EagerInputStreaming != nil {
		rt.EagerInputStreaming = at.EagerInputStreaming
	}
	if at.AnthropicToolTextEditor != nil && at.MaxCharacters != nil {
		rt.MaxCharacters = at.MaxCharacters
	}
	if at.CacheControl != nil {
		rt.CacheControl = schemas.Ptr(*at.CacheControl)
	}
}

// applyResponsesToolAnthropicFlags propagates the Anthropic-native tool flags
// (DeferLoading, AllowedCallers, InputExamples, EagerInputStreaming, CacheControl) from the
// neutral ResponsesTool onto the provider-native AnthropicTool. Called once
// per converted tool so every branch in convertBifrostToolToAnthropic
// benefits without duplicating the logic on each return path.
func applyResponsesToolAnthropicFlags(at *AnthropicTool, rt *schemas.ResponsesTool, programmaticCaller string) {
	if at == nil || rt == nil {
		return
	}
	if rt.DeferLoading != nil {
		at.DeferLoading = rt.DeferLoading
	}
	if len(rt.AllowedCallers) > 0 {
		at.AllowedCallers = anthropicAllowedCallers(rt.AllowedCallers, programmaticCaller)
	}
	if len(rt.InputExamples) > 0 && (at.Type == nil || *at.Type != AnthropicToolTypeComputerToolset20260801) {
		at.InputExamples = make([]AnthropicToolInputExample, len(rt.InputExamples))
		for i, ex := range rt.InputExamples {
			at.InputExamples[i] = AnthropicToolInputExample{
				Input:       ex.Input,
				Description: ex.Description,
			}
		}
	}
	if rt.EagerInputStreaming != nil {
		at.EagerInputStreaming = rt.EagerInputStreaming
	}
	if rt.MaxCharacters != nil && at.Type != nil && strings.HasPrefix(string(*at.Type), "text_editor_") {
		if at.AnthropicToolTextEditor == nil {
			at.AnthropicToolTextEditor = &AnthropicToolTextEditor{}
		}
		at.MaxCharacters = rt.MaxCharacters
	}
	if rt.CacheControl != nil {
		at.CacheControl = schemas.Ptr(*rt.CacheControl)
	}
}

// declaredCodeExecutionVersion returns the code execution version the request declares
// and whether it declares the tool at all. An OpenAI-origin code_interpreter carries no
// version, which is the case resolveAnthropicProgrammaticCaller has to raise.
func declaredCodeExecutionVersion(tools []schemas.ResponsesTool) (string, bool) {
	for _, tool := range tools {
		if tool.Type != schemas.ResponsesToolTypeCodeInterpreter {
			continue
		}
		if tool.ResponsesToolCodeInterpreter != nil && tool.ResponsesToolCodeInterpreter.Version != nil {
			return *tool.ResponsesToolCodeInterpreter.Version, true
		}
		return "", true
	}
	return "", false
}

// requestedServerToolVersion preserves client intent while retaining host-specific downgrades.
func requestedServerToolVersion(version *string, fallback AnthropicToolType, provider schemas.ModelProvider) AnthropicToolType {
	if version == nil || *version == "" {
		return fallback
	}
	for _, remap := range providerToolVersionRemaps[provider] {
		if *version == remap.From {
			return AnthropicToolType(remap.To)
		}
	}
	return AnthropicToolType(*version)
}

// resolveWebSearchToolType returns the web_search version sent for tool.
func resolveWebSearchToolType(caps schemas.ModelCaps, tool *schemas.ResponsesTool, provider schemas.ModelProvider) AnthropicToolType {
	webSearchType := AnthropicToolTypeWebSearch20250305
	// Prefer the datasheet's pinned version; otherwise dynamic filtering
	// (web_search_20260209) is available on Anthropic + Azure for Opus 4.6+, Sonnet 4.6+.
	features, ok := ProviderFeatures[provider]
	model := caps.Model()
	if version, pinned := caps.ServerTool(ServerToolWebSearch); pinned {
		webSearchType = AnthropicToolType(version)
	} else if ok && features.WebSearchDynamic &&
		(strings.Contains(model, "4.6") || strings.Contains(model, "4-6") || IsOpus47Plus(model) || IsSonnet5Plus(model) || IsFableFamily(model)) {
		webSearchType = AnthropicToolTypeWebSearch20260209
	}
	// A client-selected version takes precedence over model defaults.
	if tool.ResponsesToolWebSearch != nil {
		webSearchType = requestedServerToolVersion(tool.ResponsesToolWebSearch.Version, webSearchType, provider)
	}
	return webSearchType
}

// resolveWebFetchToolType returns the web_fetch version sent for tool.
func resolveWebFetchToolType(caps schemas.ModelCaps, tool *schemas.ResponsesTool, provider schemas.ModelProvider) AnthropicToolType {
	webFetchType := AnthropicToolTypeWebFetch20250910
	// Prefer the datasheet's pinned version; otherwise the dynamic-filtering
	// versions are only available on Anthropic + Azure.
	features, ok := ProviderFeatures[provider]
	model := caps.Model()
	if version, pinned := caps.ServerTool(ServerToolWebFetch); pinned {
		webFetchType = AnthropicToolType(version)
	} else if ok && features.WebSearchDynamic &&
		(strings.Contains(model, "4.6") || strings.Contains(model, "4-6")) {
		webFetchType = AnthropicToolTypeWebFetch20260309
	}
	if tool.ResponsesToolWebFetch != nil && tool.ResponsesToolWebFetch.ResponseInclusion != nil {
		webFetchType = AnthropicToolTypeWebFetch20260318
	} else if tool.ResponsesToolWebFetch != nil && tool.ResponsesToolWebFetch.UseCache != nil &&
		webFetchType == AnthropicToolTypeWebFetch20250910 {
		webFetchType = AnthropicToolTypeWebFetch20260309
	}
	// A client-selected version takes precedence over model defaults and option upgrades.
	if tool.ResponsesToolWebFetch != nil {
		webFetchType = requestedServerToolVersion(tool.ResponsesToolWebFetch.Version, webFetchType, provider)
	}
	return webFetchType
}

// webToolsSupplyCodeExecution reports whether a declared code_interpreter must be omitted
// because a web search or web fetch tool already supplies code execution. Only the
// 2026 web tool versions auto-inject it, so the decision uses the version actually sent.
// Hosts without code execution keep the earlier omission instead of failing the request.
func webToolsSupplyCodeExecution(caps schemas.ModelCaps, tools []schemas.ResponsesTool, provider schemas.ModelProvider) bool {
	for i := range tools {
		var toolType AnthropicToolType
		switch tools[i].Type {
		case schemas.ResponsesToolTypeWebSearch:
			toolType = resolveWebSearchToolType(caps, &tools[i], provider)
		case schemas.ResponsesToolTypeWebFetch:
			toolType = resolveWebFetchToolType(caps, &tools[i], provider)
		default:
			continue
		}
		if !providerSupportsCodeExecution(provider) || doesWebSearchOrFetchAutoInjectCodeExecution(string(toolType)) {
			return true
		}
	}
	return false
}

// providerSupportsCodeExecution reports whether the host accepts a code_execution tool.
func providerSupportsCodeExecution(provider schemas.ModelProvider) bool {
	return !slices.Contains(unsupportedRawToolTypes[provider], "code_execution")
}

// Helper function to convert Tool back to AnthropicTool
func convertBifrostToolToAnthropic(caps schemas.ModelCaps, tool *schemas.ResponsesTool, provider schemas.ModelProvider, hasWebSearchOrFetch bool) *AnthropicTool {
	if tool == nil {
		return nil
	}

	// Text editor family (text_editor_*): normalize to the model's generation
	// via TextEditorGeneration so old-gen requests against new-gen-only models
	// (e.g. sonnet-4-5+) get auto-upgraded to text_editor_20250728. Scoped to
	// text_editor only — computer-use tools are handled by the case below
	// (which preserves the embedded display_width_px / display_height_px from
	// ResponsesToolComputerUsePreview), and bash falls through to the
	// ResponsesToolTypeLocalShell case (no version variants).
	if baseTool := computerUseBaseTool(string(tool.Type)); baseTool == "text_editor" {
		if wantType, wantName := NormalizedToolSpec(TextEditorGeneration(caps), baseTool); wantType != "" {
			anthropicType := AnthropicToolType(wantType)
			return &AnthropicTool{
				Type: &anthropicType,
				Name: wantName,
			}
		}
	}

	switch tool.Type {
	case schemas.ResponsesToolTypeCodeInterpreter:
		if hasWebSearchOrFetch {
			// Skip code execution tools when web search/fetch is present —
			// the Anthropic API auto-injects code_execution in that case.
			// Including it explicitly causes "Auto-injecting tools would conflict" errors.
			return nil
		}
		// When no web search/fetch, explicitly include code_execution. Forward the
		// exact requested version verbatim (its capability tier — bash/file vs.
		// PTC+REPL vs. disclosed time limit — must round-trip). Fall back to
		// 20250825, the only version every model supports, when none was captured
		// (e.g. an OpenAI-origin code_interpreter request).
		codeExecVersion := AnthropicToolTypeCodeExecution
		if tool.ResponsesToolCodeInterpreter != nil &&
			tool.ResponsesToolCodeInterpreter.Version != nil &&
			*tool.ResponsesToolCodeInterpreter.Version != "" {
			codeExecVersion = AnthropicToolType(*tool.ResponsesToolCodeInterpreter.Version)
		}
		return &AnthropicTool{
			Type: schemas.Ptr(codeExecVersion),
			Name: string(AnthropicToolNameCodeExecution),
		}
	case schemas.ResponsesToolTypeComputerUsePreview, schemas.ResponsesToolTypeComputer:
		return convertResponsesToAnthropicComputerTool(caps, tool)
	case schemas.ResponsesToolTypeWebSearch:
		webSearchType := resolveWebSearchToolType(caps, tool, provider)
		anthropicTool := &AnthropicTool{
			Type:                   schemas.Ptr(webSearchType),
			Name:                   string(AnthropicToolNameWebSearch),
			AnthropicToolWebSearch: &AnthropicToolWebSearch{},
		}
		if tool.ResponsesToolWebSearch != nil {
			if tool.ResponsesToolWebSearch.MaxUses != nil {
				anthropicTool.AnthropicToolWebSearch.MaxUses = tool.ResponsesToolWebSearch.MaxUses
			}
			if tool.ResponsesToolWebSearch.Filters != nil {
				anthropicTool.AnthropicToolWebSearch.AllowedDomains = tool.ResponsesToolWebSearch.Filters.AllowedDomains
				anthropicTool.AnthropicToolWebSearch.BlockedDomains = tool.ResponsesToolWebSearch.Filters.BlockedDomains
			}
			if tool.ResponsesToolWebSearch.UserLocation != nil {
				anthropicTool.AnthropicToolWebSearch.UserLocation = &AnthropicToolWebSearchUserLocation{
					Type:     tool.ResponsesToolWebSearch.UserLocation.Type,
					City:     tool.ResponsesToolWebSearch.UserLocation.City,
					Country:  tool.ResponsesToolWebSearch.UserLocation.Country,
					Timezone: tool.ResponsesToolWebSearch.UserLocation.Timezone,
				}
			}
		}

		return anthropicTool
	case schemas.ResponsesToolTypeWebFetch:
		webFetchType := resolveWebFetchToolType(caps, tool, provider)
		anthropicTool := &AnthropicTool{
			Type:                  schemas.Ptr(webFetchType),
			Name:                  string(AnthropicToolNameWebFetch),
			AnthropicToolWebFetch: &AnthropicToolWebFetch{},
		}
		if tool.ResponsesToolWebFetch != nil {
			anthropicTool.AnthropicToolWebFetch.MaxUses = tool.ResponsesToolWebFetch.MaxUses
			anthropicTool.AnthropicToolWebFetch.MaxContentTokens = tool.ResponsesToolWebFetch.MaxContentTokens
			anthropicTool.AnthropicToolWebFetch.UseCache = tool.ResponsesToolWebFetch.UseCache
			anthropicTool.AnthropicToolWebFetch.ResponseInclusion = tool.ResponsesToolWebFetch.ResponseInclusion
			if tool.ResponsesToolWebFetch.Filters != nil {
				anthropicTool.AnthropicToolWebFetch.AllowedDomains = tool.ResponsesToolWebFetch.Filters.AllowedDomains
				anthropicTool.AnthropicToolWebFetch.BlockedDomains = tool.ResponsesToolWebFetch.Filters.BlockedDomains
			}
		}
		return anthropicTool
	case schemas.ResponsesToolTypeMemory:
		anthropicTool := &AnthropicTool{
			Type: schemas.Ptr(AnthropicToolTypeMemory20250818),
			Name: string(AnthropicToolNameMemory),
		}
		return anthropicTool
	case schemas.ResponsesToolTypeToolSearch:
		if isClientToolSearchTool(tool) {
			// The caller runs this search over tools only it holds; see clienttoolsearch.go.
			return clientToolSearchFunction(tool, clientToolSearchFunctionName)
		}
		toolSearchType := AnthropicToolTypeToolSearchBM2520251119
		toolSearchName := AnthropicToolNameToolSearchBM25
		if tool.Name != nil && strings.Contains(*tool.Name, "regex") {
			toolSearchType = AnthropicToolTypeToolSearchRegex20251119
			toolSearchName = AnthropicToolNameToolSearchRegex
		}
		return &AnthropicTool{
			Type: schemas.Ptr(toolSearchType),
			Name: string(toolSearchName),
		}
	case schemas.ResponsesToolTypeLocalShell:
		return &AnthropicTool{
			Type: schemas.Ptr(AnthropicToolTypeBash20250124),
			Name: string(AnthropicToolNameBash),
		}
	case schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250124):
		return &AnthropicTool{
			Type: schemas.Ptr(AnthropicToolTypeTextEditor20250124),
			Name: string(AnthropicToolNameTextEditorLegacy),
		}
	case schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250429):
		return &AnthropicTool{
			Type: schemas.Ptr(AnthropicToolTypeTextEditor20250429),
			Name: string(AnthropicToolNameTextEditorLegacy),
		}
	case schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250728):
		return &AnthropicTool{
			Type: schemas.Ptr(AnthropicToolTypeTextEditor20250728),
			Name: string(AnthropicToolNameTextEditor),
		}
	case schemas.ResponsesToolTypeAdvisor:
		advisor := &AnthropicToolAdvisor{}
		if tool.ResponsesToolAdvisor != nil {
			advisor.Model = tool.ResponsesToolAdvisor.Model
			advisor.MaxUses = tool.ResponsesToolAdvisor.MaxUses
			advisor.MaxTokens = tool.ResponsesToolAdvisor.MaxTokens
			if tool.ResponsesToolAdvisor.Caching != nil {
				advisor.Caching = &AnthropicToolAdvisorCaching{
					Type: tool.ResponsesToolAdvisor.Caching.Type,
					TTL:  tool.ResponsesToolAdvisor.Caching.TTL,
				}
			}
		}
		return &AnthropicTool{
			Type:                 schemas.Ptr(AnthropicToolTypeAdvisor20260301),
			Name:                 string(AnthropicToolNameAdvisor),
			AnthropicToolAdvisor: advisor,
		}
	}

	// Skip tools with no name — Anthropic rejects them
	if tool.Name == nil || *tool.Name == "" {
		return nil
	}

	anthropicTool := &AnthropicTool{}
	anthropicTool.Name = *tool.Name

	if tool.Description != nil {
		anthropicTool.Description = tool.Description
	}

	// Convert parameters and strict from ToolFunction
	if tool.ResponsesToolFunction != nil {
		anthropicTool.Strict = tool.ResponsesToolFunction.Strict
	}
	if tool.ResponsesToolFunction != nil && tool.ResponsesToolFunction.Parameters != nil {
		// Anthropic requires `"type":"object"` at the input_schema root; a
		// typeless root gets it on a copy (a root composition was already
		// rewritten into an object schema by the caller).
		anthropicTool.InputSchema = withAnthropicObjectRootType(tool.ResponsesToolFunction.Parameters)
	} else {
		// Anthropic requires input_schema for custom tools, provide empty object schema if missing
		anthropicTool.InputSchema = &schemas.ToolFunctionParameters{
			Type:       "object",
			Properties: &schemas.OrderedMap{},
		}
	}

	// Normalize tool schema key ordering to ensure deterministic serialization.
	// Clients (e.g. Claude Agent SDK) may send non-deterministic property orderings
	// across turns, which breaks Anthropic's prefix-based prompt caching since tool
	// definitions are part of the serialized request prefix.
	// Normalized() returns a shallow copy with sorted key slices, so the
	// caller-owned tool.ResponsesToolFunction.Parameters is never mutated.
	if anthropicTool.InputSchema != nil {
		anthropicTool.InputSchema = anthropicTool.InputSchema.Normalized()
	}

	if tool.CacheControl != nil {
		anthropicTool.CacheControl = tool.CacheControl
	}

	return anthropicTool
}

// Helper function to convert ResponsesToolChoice back to AnthropicToolChoice
func convertResponsesToolChoiceToAnthropic(toolChoice *schemas.ResponsesToolChoice) *AnthropicToolChoice {
	if toolChoice == nil {
		return nil
	}
	// String-form choices (auto/any/none/required) have no struct payload.
	if toolChoice.ResponsesToolChoiceStruct == nil && toolChoice.ResponsesToolChoiceStr != nil {
		switch schemas.ResponsesToolChoiceType(*toolChoice.ResponsesToolChoiceStr) {
		case schemas.ResponsesToolChoiceTypeAuto:
			return &AnthropicToolChoice{Type: "auto"}
		case schemas.ResponsesToolChoiceTypeAny, schemas.ResponsesToolChoiceTypeRequired:
			return &AnthropicToolChoice{Type: "any"}
		case schemas.ResponsesToolChoiceTypeNone:
			return &AnthropicToolChoice{Type: "none"}
		default:
			return nil
		}
	}

	if toolChoice.ResponsesToolChoiceStruct == nil {
		return nil
	}

	anthropicChoice := &AnthropicToolChoice{}

	var toolChoiceType *string
	if toolChoice.ResponsesToolChoiceStruct != nil {
		toolChoiceType = schemas.Ptr(string(toolChoice.ResponsesToolChoiceStruct.Type))
	} else {
		toolChoiceType = toolChoice.ResponsesToolChoiceStr
	}

	switch *toolChoiceType {
	case "auto":
		anthropicChoice.Type = "auto"
	case "required":
		anthropicChoice.Type = "any"
	case string(schemas.ResponsesToolChoiceTypeAllowedTools):
		// Anthropic has no subset form; the caller narrows the declarations to the allowed names.
		anthropicChoice.Type = "auto"
		if toolChoice.ResponsesToolChoiceStruct.Mode != nil && *toolChoice.ResponsesToolChoiceStruct.Mode == "required" {
			anthropicChoice.Type = "any"
		}
		return anthropicChoice
	case "function":
		// Handle function type - set as "tool" with specific function name
		if toolChoice.ResponsesToolChoiceStruct != nil && toolChoice.ResponsesToolChoiceStruct.Name != nil {
			anthropicChoice.Type = "tool"
			anthropicChoice.Name = *toolChoice.ResponsesToolChoiceStruct.Name
		}
		return anthropicChoice
	}

	// Legacy fallback: also check for Name field (for backward compatibility)
	if toolChoice.ResponsesToolChoiceStruct != nil && toolChoice.ResponsesToolChoiceStruct.Name != nil {
		anthropicChoice.Type = "tool"
		anthropicChoice.Name = *toolChoice.ResponsesToolChoiceStruct.Name
	}

	return anthropicChoice
}

// Helper function to convert ContentBlock to AnthropicContentBlock
func convertContentBlockToAnthropic(block schemas.ResponsesMessageContentBlock) *AnthropicContentBlock {
	return convertContentBlockToAnthropicWithCaps(schemas.ModelCaps{}, block)
}

// convertContentBlockToAnthropicWithCaps is convertContentBlockToAnthropic with the model
// caps, which a tool_definition inside a tool_addition needs to normalize dated tool types
// the way a tools[] entry is.
func convertContentBlockToAnthropicWithCaps(caps schemas.ModelCaps, block schemas.ResponsesMessageContentBlock) *AnthropicContentBlock {
	switch block.Type {
	case schemas.ResponsesInputMessageContentBlockTypeToolAddition, schemas.ResponsesInputMessageContentBlockTypeToolRemoval:
		if block.ToolChange == nil {
			return nil
		}
		blockType := AnthropicContentBlockTypeToolAddition
		if block.Type == schemas.ResponsesInputMessageContentBlockTypeToolRemoval {
			blockType = AnthropicContentBlockTypeToolRemoval
		}
		return &AnthropicContentBlock{
			Type:         blockType,
			Tool:         convertToolChangeTargetToAnthropic(caps, block.ToolChange),
			CacheControl: block.CacheControl,
		}
	case schemas.ResponsesInputMessageContentBlockTypeText, schemas.ResponsesOutputMessageContentTypeText:
		anthropicBlock := AnthropicContentBlock{}
		// Anthropic rejects an empty text block with a 400, so it is skipped like the
		// Chat Completions converter does.
		if block.Text != nil && *block.Text != "" {
			anthropicBlock = AnthropicContentBlock{
				Type:         AnthropicContentBlockTypeText,
				Text:         block.Text,
				CacheControl: block.CacheControl,
			}
			if block.ResponsesOutputMessageContentText != nil && len(block.ResponsesOutputMessageContentText.Annotations) > 0 {
				anthropicBlock.Citations = &AnthropicCitations{
					TextCitations: make([]AnthropicTextCitation, len(block.ResponsesOutputMessageContentText.Annotations)),
				}
				for i, annotation := range block.ResponsesOutputMessageContentText.Annotations {
					anthropicBlock.Citations.TextCitations[i] = convertAnnotationToAnthropicCitation(annotation)
				}
			}
			return &anthropicBlock
		}
	case schemas.ResponsesInputMessageContentBlockTypeImage:
		if block.ResponsesInputMessageContentBlockImage != nil && block.ResponsesInputMessageContentBlockImage.ImageURL != nil {
			// Convert using the same logic as ConvertToAnthropicImageBlock
			chatBlock := schemas.ChatContentBlock{
				Type: schemas.ChatContentBlockTypeImage,
				ImageURLStruct: &schemas.ChatInputImage{
					URL: *block.ResponsesInputMessageContentBlockImage.ImageURL,
				},
				CacheControl: block.CacheControl,
			}
			anthropicBlock := ConvertToAnthropicImageBlock(chatBlock)
			return &anthropicBlock
		}
	case schemas.ResponsesOutputMessageContentTypeCompaction:
		if block.ResponsesOutputMessageContentCompaction != nil {
			return &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeCompaction,
				Content: &AnthropicContent{
					ContentStr: &block.ResponsesOutputMessageContentCompaction.Summary,
				},
				CacheControl: block.CacheControl,
				ToolChanges:  convertBifrostContentBlocksToAnthropic(caps, block.ResponsesOutputMessageContentCompaction.ToolChanges),
			}
		}
	case schemas.ResponsesOutputMessageContentTypeFallback:
		if fb := block.ResponsesOutputMessageContentFallback; fb != nil {
			fallbackBlock := &AnthropicContentBlock{
				Type: AnthropicContentBlockTypeFallback,
				From: &AnthropicFallbackModel{Model: fb.FromModel},
				To:   &AnthropicFallbackModel{Model: fb.ToModel},
			}
			if fb.TriggerType != "" {
				fallbackBlock.Trigger = &AnthropicFallbackTrigger{Type: fb.TriggerType, Category: fb.TriggerCategory}
			}
			return fallbackBlock
		}
	case schemas.ResponsesInputMessageContentBlockTypeFile:
		if block.ResponsesInputMessageContentBlockFile != nil || block.FileID != nil {
			// Direct conversion without intermediate ChatContentBlock
			anthropicBlock := ConvertResponsesFileBlockToAnthropic(
				block.ResponsesInputMessageContentBlockFile,
				block.FileID,
				block.CacheControl,
				block.Citations,
			)
			return &anthropicBlock
		}
	case schemas.ResponsesInputMessageContentBlockTypeContainer:
		if block.FileID != nil {
			return &AnthropicContentBlock{
				Type:         AnthropicContentBlockTypeContainerUpload,
				FileID:       block.FileID,
				CacheControl: block.CacheControl,
			}
		}
	case schemas.ResponsesInputMessageContentBlockTypeToolReference:
		if block.ToolName != nil {
			return &AnthropicContentBlock{
				Type:     AnthropicContentBlockTypeToolReference,
				ToolName: block.ToolName,
			}
		}
	case schemas.ResponsesOutputMessageContentTypeReasoning:
		if block.Text != nil {
			return &AnthropicContentBlock{
				Type:      AnthropicContentBlockTypeThinking,
				Thinking:  block.Text,
				Signature: block.Signature,
			}
		}
	}
	return nil
}

// Helper to convert Bifrost content blocks slice to Anthropic content blocks
func convertBifrostContentBlocksToAnthropic(caps schemas.ModelCaps, blocks []schemas.ResponsesMessageContentBlock) []AnthropicContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	var result []AnthropicContentBlock
	for _, block := range blocks {
		if converted := convertContentBlockToAnthropicWithCaps(caps, block); converted != nil {
			result = append(result, *converted)
		}
	}
	if len(result) > 0 {
		return result
	}
	return nil
}

func (block AnthropicContentBlock) toBifrostResponsesImageBlock() schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type: schemas.ResponsesInputMessageContentBlockTypeImage,
		ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
			ImageURL: schemas.Ptr(getImageURLFromBlock(block)),
		},
		CacheControl: block.CacheControl,
	}
}

func (block AnthropicContentBlock) toBifrostResponsesContainerUploadBlock() schemas.ResponsesMessageContentBlock {
	return schemas.ResponsesMessageContentBlock{
		Type:         schemas.ResponsesInputMessageContentBlockTypeContainer,
		FileID:       block.FileID,
		CacheControl: block.CacheControl,
	}
}

func (block AnthropicContentBlock) toBifrostResponsesDocumentBlock() schemas.ResponsesMessageContentBlock {
	resultBlock := schemas.ResponsesMessageContentBlock{
		Type:                                  schemas.ResponsesInputMessageContentBlockTypeFile,
		CacheControl:                          block.CacheControl,
		ResponsesInputMessageContentBlockFile: &schemas.ResponsesInputMessageContentBlockFile{},
	}

	if block.Citations != nil && block.Citations.Config != nil {
		resultBlock.Citations = block.Citations.Config
	}

	// Set filename from title if available
	if block.Title != nil {
		resultBlock.ResponsesInputMessageContentBlockFile.Filename = block.Title
	}

	if block.Source == nil || block.Source.SourceObj == nil {
		// File-block rendering only applies to object-form sources
		// (image / document). String-form sources (search_result) are
		// handled elsewhere.
		return resultBlock
	}
	src := block.Source.SourceObj

	// Handle different source types
	switch src.Type {
	case "content", "content_block":
		resultBlock.ResponsesInputMessageContentBlockFile.FileContent = src.Content
	case "url":
		// URL source
		if src.URL != nil {
			resultBlock.ResponsesInputMessageContentBlockFile.FileURL = src.URL
		}
	case "base64":
		// Base64 encoded data
		if src.Data != nil {
			// Construct data URL with media type
			mediaType := "application/pdf"
			if src.MediaType != nil {
				mediaType = *src.MediaType
			}
			dataURL := *src.Data
			if !strings.HasPrefix(dataURL, "data:") {
				dataURL = "data:" + mediaType + ";base64," + *src.Data
			}
			resultBlock.ResponsesInputMessageContentBlockFile.FileData = &dataURL
		}
	case "text":
		// Plain text source
		if src.Data != nil {
			resultBlock.ResponsesInputMessageContentBlockFile.FileType = schemas.Ptr("text/plain")
			resultBlock.ResponsesInputMessageContentBlockFile.FileData = src.Data
		}
	case "file":
		// File ID reference (requires files-api-2025-04-14 beta header)
		if src.FileID != nil {
			resultBlock.FileID = src.FileID
		}
	}

	// A title-less document stays title-less here: a synthesized filename would
	// come back to Anthropic as a title the client never sent. Egresses that
	// require a filename beside inline file_data (OpenAI) default it themselves.
	return resultBlock
}

// Helper functions for MCP tool/server conversion
// convertAnthropicMCPServerV2ToBifrostTool converts a new-format MCP server to a Bifrost ResponsesTool.
func convertAnthropicMCPServerV2ToBifrostTool(mcpServer *AnthropicMCPServerV2) *schemas.ResponsesTool {
	if mcpServer == nil {
		return nil
	}

	bifrostTool := &schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeMCP,
		ResponsesToolMCP: &schemas.ResponsesToolMCP{
			ServerLabel: mcpServer.Name,
		},
	}

	if mcpServer.URL != "" {
		bifrostTool.ResponsesToolMCP.ServerURL = schemas.Ptr(mcpServer.URL)
	}
	if mcpServer.AuthorizationToken != nil {
		bifrostTool.ResponsesToolMCP.Authorization = mcpServer.AuthorizationToken
	}

	return bifrostTool
}

// applyMCPToolsetConfigToBifrostTool merges mcp_toolset tool configs (from tools[]) into a Bifrost MCP tool.
// Extracts the allowlist pattern: tools explicitly enabled in configs while default_config has enabled=false.
func applyMCPToolsetConfigToBifrostTool(bifrostTool *schemas.ResponsesTool, toolset *AnthropicMCPToolsetTool) {
	if bifrostTool == nil || bifrostTool.ResponsesToolMCP == nil || toolset == nil {
		return
	}

	// Extract allowed tools from the allowlist pattern:
	// default_config.enabled=false + individual tools enabled in configs
	if toolset.Configs != nil {
		defaultEnabled := true
		if toolset.DefaultConfig != nil && toolset.DefaultConfig.Enabled != nil {
			defaultEnabled = *toolset.DefaultConfig.Enabled
		}

		if !defaultEnabled {
			// Allowlist pattern: collect explicitly enabled tools.
			// Keep an empty allowlist to preserve the "deny all" case.
			allowedTools := make([]string, 0, len(toolset.Configs))
			for toolName, config := range toolset.Configs {
				if config != nil && config.Enabled != nil && *config.Enabled {
					allowedTools = append(allowedTools, toolName)
				}
			}
			bifrostTool.ResponsesToolMCP.AllowedTools = &schemas.ResponsesToolMCPAllowedTools{
				ToolNames: allowedTools,
			}
		}
	}

	// Apply cache control if present
	if toolset.CacheControl != nil {
		bifrostTool.CacheControl = toolset.CacheControl
	}

	// The allowlist above is the only shape OpenAI's allowed_tools can express. Keep the
	// Anthropic configuration verbatim as well, so a denylist, a deny-all without configs,
	// and defer_loading survive the round trip back to Anthropic.
	if toolset.DefaultConfig != nil {
		bifrostTool.ResponsesToolMCP.DefaultConfig = convertAnthropicMCPToolsetConfigToBifrost(toolset.DefaultConfig)
	}
	if len(toolset.Configs) > 0 {
		bifrostTool.ResponsesToolMCP.ToolConfigs = make(map[string]*schemas.ResponsesToolMCPToolConfig, len(toolset.Configs))
		for name, config := range toolset.Configs {
			bifrostTool.ResponsesToolMCP.ToolConfigs[name] = convertAnthropicMCPToolsetConfigToBifrost(config)
		}
	}
}

func convertAnthropicMCPToolsetConfigToBifrost(config *AnthropicMCPToolsetConfig) *schemas.ResponsesToolMCPToolConfig {
	if config == nil {
		return nil
	}
	return &schemas.ResponsesToolMCPToolConfig{Enabled: config.Enabled, DeferLoading: config.DeferLoading}
}

func convertBifrostMCPToolsetConfigToAnthropic(config *schemas.ResponsesToolMCPToolConfig) *AnthropicMCPToolsetConfig {
	if config == nil {
		return nil
	}
	return &AnthropicMCPToolsetConfig{Enabled: config.Enabled, DeferLoading: config.DeferLoading}
}

// convertAnthropicMCPServerToBifrostTool converts a deprecated-format Anthropic MCP server to a Bifrost ResponsesTool.
func convertAnthropicMCPServerToBifrostTool(mcpServer *AnthropicMCPServer) *schemas.ResponsesTool {
	if mcpServer == nil {
		return nil
	}

	bifrostTool := &schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeMCP,
		ResponsesToolMCP: &schemas.ResponsesToolMCP{
			ServerLabel: mcpServer.Name,
		},
	}

	// Set server URL if present
	if mcpServer.URL != "" {
		bifrostTool.ResponsesToolMCP.ServerURL = schemas.Ptr(mcpServer.URL)
	}

	// Set authorization token if present
	if mcpServer.AuthorizationToken != nil {
		bifrostTool.ResponsesToolMCP.Authorization = mcpServer.AuthorizationToken
	}

	// Set allowed tools from tool configuration
	if mcpServer.ToolConfiguration != nil && len(mcpServer.ToolConfiguration.AllowedTools) > 0 {
		bifrostTool.ResponsesToolMCP.AllowedTools = &schemas.ResponsesToolMCPAllowedTools{
			ToolNames: mcpServer.ToolConfiguration.AllowedTools,
		}
	}

	return bifrostTool
}

// convertBifrostMCPToolToAnthropicNew converts a Bifrost MCP tool to the new mcp-client-2025-11-20 format.
// Returns both a simplified server entry (for mcp_servers[]) and a toolset entry (for tools[]).
func convertBifrostMCPToolToAnthropicNew(tool *schemas.ResponsesTool) (*AnthropicMCPServerV2, *AnthropicMCPToolsetTool) {
	if tool == nil || tool.Type != schemas.ResponsesToolTypeMCP || tool.ResponsesToolMCP == nil {
		return nil, nil
	}

	// Build simplified server (no tool_configuration)
	server := &AnthropicMCPServerV2{
		Type: "url",
		Name: tool.ResponsesToolMCP.ServerLabel,
	}
	if tool.ResponsesToolMCP.ServerURL != nil {
		server.URL = *tool.ResponsesToolMCP.ServerURL
	}
	if tool.ResponsesToolMCP.Authorization != nil {
		server.AuthorizationToken = tool.ResponsesToolMCP.Authorization
	}

	// Build toolset tool (references server by name)
	toolset := &AnthropicMCPToolsetTool{
		Type:          "mcp_toolset",
		MCPServerName: tool.ResponsesToolMCP.ServerLabel,
		CacheControl:  tool.CacheControl,
	}

	// A verbatim Anthropic configuration wins over the allowlist derivation: it is the
	// exact shape the client sent (denylists and defer_loading included).
	if mcp := tool.ResponsesToolMCP; mcp.DefaultConfig != nil || len(mcp.ToolConfigs) > 0 {
		toolset.DefaultConfig = convertBifrostMCPToolsetConfigToAnthropic(mcp.DefaultConfig)
		if len(mcp.ToolConfigs) > 0 {
			toolset.Configs = make(map[string]*AnthropicMCPToolsetConfig, len(mcp.ToolConfigs))
			for name, config := range mcp.ToolConfigs {
				toolset.Configs[name] = convertBifrostMCPToolsetConfigToAnthropic(config)
			}
		}
		return server, toolset
	}

	// Convert allowed tools to per-tool configs
	if tool.ResponsesToolMCP.AllowedTools != nil {
		// Allowlist pattern: default disabled, specific tools enabled
		toolset.DefaultConfig = &AnthropicMCPToolsetConfig{Enabled: new(false)}
		if len(tool.ResponsesToolMCP.AllowedTools.ToolNames) > 0 {
			toolset.Configs = make(map[string]*AnthropicMCPToolsetConfig, len(tool.ResponsesToolMCP.AllowedTools.ToolNames))
			for _, toolName := range tool.ResponsesToolMCP.AllowedTools.ToolNames {
				toolset.Configs[toolName] = &AnthropicMCPToolsetConfig{Enabled: schemas.Ptr(true)}
			}
		}
	}

	return server, toolset
}

// convertBifrostMCPToolToAnthropicServer converts a Bifrost MCP tool to the deprecated mcp-client-2025-04-04 format.
// Kept for backward compatibility.
func convertBifrostMCPToolToAnthropicServer(tool *schemas.ResponsesTool) *AnthropicMCPServer {
	if tool == nil || tool.Type != schemas.ResponsesToolTypeMCP || tool.ResponsesToolMCP == nil {
		return nil
	}

	mcpServer := &AnthropicMCPServer{
		Type: "url",
		Name: tool.ResponsesToolMCP.ServerLabel,
		ToolConfiguration: &AnthropicMCPToolConfig{
			Enabled: true,
		},
	}

	// Set server URL if present
	if tool.ResponsesToolMCP.ServerURL != nil {
		mcpServer.URL = *tool.ResponsesToolMCP.ServerURL
	}

	// Set allowed tools if present
	if tool.ResponsesToolMCP.AllowedTools != nil && len(tool.ResponsesToolMCP.AllowedTools.ToolNames) > 0 {
		mcpServer.ToolConfiguration.AllowedTools = tool.ResponsesToolMCP.AllowedTools.ToolNames
	}

	// Set authorization token if present
	if tool.ResponsesToolMCP.Authorization != nil {
		mcpServer.AuthorizationToken = tool.ResponsesToolMCP.Authorization
	}

	return mcpServer
}

// convertAnthropicCitationToAnnotation converts an Anthropic citation to an OpenAI annotation
// fullText is the complete text content of the message block, used to compute citation indices for web search results
func convertAnthropicCitationToAnnotation(citation AnthropicTextCitation, fullText string) schemas.ResponsesOutputMessageContentTextAnnotation {
	annotation := schemas.ResponsesOutputMessageContentTextAnnotation{
		Type:  string(citation.Type),
		Index: citation.DocumentIndex,
		Text:  schemas.Ptr(citation.CitedText),
	}

	// Map type-specific fields based on citation type
	switch citation.Type {
	case AnthropicCitationTypeCharLocation:
		// Character location fields
		annotation.StartCharIndex = citation.StartCharIndex
		annotation.EndCharIndex = citation.EndCharIndex
		annotation.Filename = citation.DocumentTitle
		annotation.FileID = citation.FileID

	case AnthropicCitationTypePageLocation:
		// Page location fields
		annotation.StartPageNumber = citation.StartPageNumber
		annotation.EndPageNumber = citation.EndPageNumber
		annotation.Filename = citation.DocumentTitle
		annotation.FileID = citation.FileID

	case AnthropicCitationTypeContentBlockLocation:
		// Content block location fields
		annotation.StartBlockIndex = citation.StartBlockIndex
		annotation.EndBlockIndex = citation.EndBlockIndex
		annotation.Filename = citation.DocumentTitle
		annotation.FileID = citation.FileID

	case AnthropicCitationTypeWebSearchResultLocation:
		// Web search result fields - map to OpenAI url_citation format
		annotation.Type = "url_citation"
		annotation.Title = citation.Title
		annotation.URL = citation.URL
		annotation.EncryptedIndex = citation.EncryptedIndex

		// Compute start_index and end_index by findin
		if fullText != "" && citation.URL != nil && *citation.URL != "" {
			startIdx := strings.Index(fullText, *citation.URL)
			if startIdx != -1 {
				endIdx := startIdx + len(*citation.URL)
				annotation.StartIndex = schemas.Ptr(startIdx)
				annotation.EndIndex = schemas.Ptr(endIdx)
			} else {
				// assign start_index and end_index to the entire text
				annotation.StartIndex = schemas.Ptr(0)
				annotation.EndIndex = schemas.Ptr(len(fullText))
			}
		}

	case AnthropicCitationTypeSearchResultLocation:
		// Search result location fields
		annotation.StartBlockIndex = citation.StartBlockIndex
		annotation.EndBlockIndex = citation.EndBlockIndex
		annotation.Title = citation.Title
		annotation.Source = citation.Source
	}

	return annotation
}

// convertAnnotationToAnthropicCitation converts an OpenAI annotation to an Anthropic citation
func convertAnnotationToAnthropicCitation(annotation schemas.ResponsesOutputMessageContentTextAnnotation) AnthropicTextCitation {
	citation := AnthropicTextCitation{
		Type:      AnthropicCitationType(annotation.Type),
		CitedText: "",
	}

	// Map common fields
	if annotation.Text != nil {
		citation.CitedText = *annotation.Text
	}

	// Map type-specific fields based on annotation type
	switch annotation.Type {
	case string(AnthropicCitationTypeCharLocation):
		// Character location
		citation.StartCharIndex = annotation.StartCharIndex
		citation.EndCharIndex = annotation.EndCharIndex
		citation.DocumentTitle = annotation.Filename
		citation.DocumentIndex = annotation.Index
		citation.FileID = annotation.FileID

	case string(AnthropicCitationTypePageLocation):
		// Page location
		citation.StartPageNumber = annotation.StartPageNumber
		citation.EndPageNumber = annotation.EndPageNumber
		citation.DocumentTitle = annotation.Filename
		citation.DocumentIndex = annotation.Index
		citation.FileID = annotation.FileID

	case string(AnthropicCitationTypeContentBlockLocation):
		// Content block location
		citation.StartBlockIndex = annotation.StartBlockIndex
		citation.EndBlockIndex = annotation.EndBlockIndex
		citation.DocumentTitle = annotation.Filename
		citation.DocumentIndex = annotation.Index
		citation.FileID = annotation.FileID

	case string(AnthropicCitationTypeWebSearchResultLocation):
		// Web search result
		citation.Title = annotation.Title
		citation.URL = annotation.URL
		citation.EncryptedIndex = annotation.EncryptedIndex

	case string(AnthropicCitationTypeSearchResultLocation):
		// Search result location
		citation.StartBlockIndex = annotation.StartBlockIndex
		citation.EndBlockIndex = annotation.EndBlockIndex
		citation.Title = annotation.Title
		citation.Source = annotation.Source

	case "url_citation":
		citation.Type = AnthropicCitationTypeWebSearchResultLocation
		citation.URL = annotation.URL
		citation.Title = annotation.Title
		citation.EncryptedIndex = annotation.EncryptedIndex

	case "file_citation", "container_file_citation", "file_path", "text_annotation":
		// OpenAI native types - map to char_location
		citation.Type = "char_location"
		citation.StartCharIndex = annotation.StartIndex
		citation.EndCharIndex = annotation.EndIndex
		citation.DocumentTitle = annotation.Filename
		citation.Title = annotation.Title
		citation.FileID = annotation.FileID
	}

	return citation
}

// convertResponsesToAnthropicComputerTool converts a computer_use_preview or computer tool to the computer tool form the model accepts.
func convertResponsesToAnthropicComputerTool(caps schemas.ModelCaps, tool *schemas.ResponsesTool) *AnthropicTool {
	// Bare entry: name and display_* are rejected on a toolset.
	toolset := &AnthropicTool{Type: schemas.Ptr(AnthropicToolTypeComputerToolset20260801)}
	generation := ComputerUseGeneration(caps)
	if generation == ComputerUseGenToolset20260801 {
		return toolset
	}
	// Dated tools validate display_*_px as >= 1, and the computer tool carries no geometry.
	preview := tool.ResponsesToolComputerUsePreview
	if tool.Type == schemas.ResponsesToolTypeComputer || preview == nil || preview.DisplayWidth <= 0 || preview.DisplayHeight <= 0 {
		if AcceptsComputerToolset(caps) {
			return toolset
		}
		return nil
	}
	computerToolType := AnthropicToolTypeComputer20250124
	if generation == ComputerUseGen20251124 {
		computerToolType = AnthropicToolTypeComputer20251124
	}
	return &AnthropicTool{
		Type: schemas.Ptr(computerToolType),
		Name: string(AnthropicToolNameComputer),
		AnthropicToolComputerUse: &AnthropicToolComputerUse{
			DisplayWidthPx:  schemas.Ptr(preview.DisplayWidth),
			DisplayHeightPx: schemas.Ptr(preview.DisplayHeight),
			DisplayNumber:   schemas.Ptr(1),
			EnableZoom:      preview.EnableZoom,
		},
	}
}

// convertAnthropicToResponsesComputerTool converts an Anthropic computer tool to computer (toolset) or computer_use_preview (dated).
func convertAnthropicToResponsesComputerTool(tool *AnthropicTool) *schemas.ResponsesTool {
	if tool.Type != nil && *tool.Type == AnthropicToolTypeComputerToolset20260801 {
		return &schemas.ResponsesTool{Type: schemas.ResponsesToolTypeComputer}
	}
	bifrostTool := &schemas.ResponsesTool{
		Type: schemas.ResponsesToolTypeComputerUsePreview,
	}
	if tool.AnthropicToolComputerUse != nil {
		bifrostTool.ResponsesToolComputerUsePreview = &schemas.ResponsesToolComputerUsePreview{
			Environment: "browser", // Default environment
		}
		if tool.AnthropicToolComputerUse.DisplayWidthPx != nil {
			bifrostTool.ResponsesToolComputerUsePreview.DisplayWidth = *tool.AnthropicToolComputerUse.DisplayWidthPx
		}
		if tool.AnthropicToolComputerUse.DisplayHeightPx != nil {
			bifrostTool.ResponsesToolComputerUsePreview.DisplayHeight = *tool.AnthropicToolComputerUse.DisplayHeightPx
		}
		if tool.AnthropicToolComputerUse.EnableZoom != nil {
			bifrostTool.ResponsesToolComputerUsePreview.EnableZoom = tool.AnthropicToolComputerUse.EnableZoom
		}
	}
	return bifrostTool
}

// convertResponsesToAnthropicComputerAction converts ResponsesComputerToolCallAction to Anthropic input map
func convertResponsesToAnthropicComputerAction(action *schemas.ResponsesComputerToolCallAction) map[string]any {
	input := map[string]any{}
	var actionStr string

	// Map action type from OpenAI to Anthropic format
	switch action.Type {
	case "screenshot":
		actionStr = "screenshot"

	case "click":
		// Map click with button variants
		if action.Button != nil {
			switch *action.Button {
			case "right":
				actionStr = "right_click"
			case "wheel":
				actionStr = "middle_click"
			default: // "left", "back", "forward" or others
				actionStr = "left_click"
			}
		} else {
			actionStr = "left_click"
		}
		// Add coordinates
		if action.X != nil && action.Y != nil {
			input["coordinate"] = []int{*action.X, *action.Y}
		}

	case "double_click":
		actionStr = "double_click"
		if action.X != nil && action.Y != nil {
			input["coordinate"] = []int{*action.X, *action.Y}
		}

	case "move":
		actionStr = "mouse_move"
		if action.X != nil && action.Y != nil {
			input["coordinate"] = []int{*action.X, *action.Y}
		}

	case "type":
		actionStr = "type"
		if action.Text != nil {
			input["text"] = *action.Text
		}

	case "keypress":
		actionStr = "key"
		if len(action.Keys) > 0 {
			// Convert array of keys to "key1+key2+..." format
			text := ""
			for i, key := range action.Keys {
				if i > 0 {
					text += "+"
				}
				text += key
			}
			input["text"] = text
		}

	case "scroll":
		actionStr = "scroll"
		if action.X != nil && action.Y != nil {
			input["coordinate"] = []int{*action.X, *action.Y}
		}

		// Handle scroll direction - Anthropic supports one direction at a time
		// If both ScrollX and ScrollY are present, use the one with larger absolute value
		scrollX := 0
		scrollY := 0
		if action.ScrollX != nil {
			scrollX = *action.ScrollX
		}
		if action.ScrollY != nil {
			scrollY = *action.ScrollY
		}

		if math.Abs(float64(scrollY)) >= math.Abs(float64(scrollX)) && scrollY != 0 {
			// Vertical scroll is dominant or only one present
			if scrollY > 0 {
				input["scroll_direction"] = "down"
				input["scroll_amount"] = scrollY / 100
			} else {
				input["scroll_direction"] = "up"
				input["scroll_amount"] = (-scrollY) / 100
			}
		} else if scrollX != 0 {
			// Horizontal scroll is dominant or only one present
			if scrollX > 0 {
				input["scroll_direction"] = "right"
				input["scroll_amount"] = scrollX / 100
			} else {
				input["scroll_direction"] = "left"
				input["scroll_amount"] = (-scrollX) / 100
			}
		}

	case "drag":
		actionStr = "left_click_drag"
		if len(action.Path) >= 2 {
			// Map first and last points as start and end coordinates
			input["start_coordinate"] = []int{action.Path[0].X, action.Path[0].Y}
			input["end_coordinate"] = []int{action.Path[len(action.Path)-1].X, action.Path[len(action.Path)-1].Y}
		}

	case "wait":
		actionStr = "wait"
		input["duration"] = 2

	case "zoom":
		actionStr = "zoom"
		// Anthropic zoom action expects region as [x1, y1, x2, y2]
		if len(action.Region) == 4 {
			input["region"] = action.Region
		}

	default:
		// Pass through any unknown action types
		actionStr = action.Type
	}

	input["action"] = actionStr

	return input
}

// convertAnthropicToResponsesComputerAction converts Anthropic input map to ResponsesComputerToolCallAction
func convertAnthropicToResponsesComputerAction(inputMap map[string]interface{}) *schemas.ResponsesComputerToolCallAction {
	action := &schemas.ResponsesComputerToolCallAction{}

	// Extract action type
	actionStr, ok := inputMap["action"].(string)
	if !ok {
		return action
	}

	// Map action type from Anthropic to OpenAI format
	switch actionStr {
	case "screenshot":
		action.Type = "screenshot"

	case "left_click":
		action.Type = "click"
		action.Button = schemas.Ptr("left")

	case "right_click":
		action.Type = "click"
		action.Button = schemas.Ptr("right")

	case "middle_click":
		action.Type = "click"
		action.Button = schemas.Ptr("wheel")

	case "double_click":
		action.Type = "double_click"

	case "mouse_move":
		action.Type = "move"

	case "type":
		action.Type = "type"
		if text, ok := inputMap["text"].(string); ok {
			action.Text = schemas.Ptr(text)
		}

	case "key":
		action.Type = "keypress"
		if text, ok := inputMap["text"].(string); ok {
			// Convert "key1+key2+..." format to array of keys
			keys := strings.Split(text, "+")
			action.Keys = keys
		}

	case "scroll":
		action.Type = "scroll"
		// Convert scroll_direction and scroll_amount to pixel values
		if direction, ok := inputMap["scroll_direction"].(string); ok {
			amount := 100 // Default scroll amount in pixels
			if scrollAmount, ok := inputMap["scroll_amount"].(float64); ok {
				amount = int(scrollAmount) * 100 // Convert scroll units to pixels
			}
			switch direction {
			case "down":
				action.ScrollY = schemas.Ptr(amount)
				action.ScrollX = schemas.Ptr(0)
			case "up":
				action.ScrollY = schemas.Ptr(-amount)
				action.ScrollX = schemas.Ptr(0)
			case "right":
				action.ScrollX = schemas.Ptr(amount)
				action.ScrollY = schemas.Ptr(0)
			case "left":
				action.ScrollX = schemas.Ptr(-amount)
				action.ScrollY = schemas.Ptr(0)
			}
		}

	case "left_click_drag":
		action.Type = "drag"
		// Extract start and end coordinates
		if startCoord, ok := inputMap["start_coordinate"].([]interface{}); ok && len(startCoord) == 2 {
			if endCoord, ok := inputMap["end_coordinate"].([]interface{}); ok && len(endCoord) == 2 {
				// JSON unmarshaling produces float64 for numbers, so convert them
				startX, startXOk := startCoord[0].(float64)
				startY, startYOk := startCoord[1].(float64)
				endX, endXOk := endCoord[0].(float64)
				endY, endYOk := endCoord[1].(float64)
				if startXOk && startYOk && endXOk && endYOk {
					action.Path = []schemas.ResponsesComputerToolCallActionPath{
						{X: int(startX), Y: int(startY)},
						{X: int(endX), Y: int(endY)},
					}
				}
			}
		}

	case "wait":
		action.Type = "wait"

	case "zoom":
		action.Type = "zoom"
		// Extract region [x1, y1, x2, y2] for zoom action
		if region, ok := inputMap["region"].([]interface{}); ok && len(region) == 4 {
			// JSON unmarshaling produces float64 for numbers, so convert them
			x1, x1Ok := region[0].(float64)
			y1, y1Ok := region[1].(float64)
			x2, x2Ok := region[2].(float64)
			y2, y2Ok := region[3].(float64)
			if x1Ok && y1Ok && x2Ok && y2Ok {
				action.Region = []int{int(x1), int(y1), int(x2), int(y2)}
			}
		}

	default:
		// Pass through any unknown action types
		action.Type = actionStr
	}

	// Extract coordinates for all actions that use them (click, double_click, move, scroll, etc.)
	if coordinate, ok := inputMap["coordinate"].([]interface{}); ok && len(coordinate) == 2 {
		// JSON unmarshaling produces float64 for numbers, so convert them
		if x, xOk := coordinate[0].(float64); xOk {
			if y, yOk := coordinate[1].(float64); yOk {
				action.X = schemas.Ptr(int(x))
				action.Y = schemas.Ptr(int(y))
			}
		}
	}

	return action
}

// generateSyntheticInputJSONDeltas creates synthetic input_json_delta events from complete JSON arguments
// This simulates the streaming behavior that Anthropic provides natively
func generateSyntheticInputJSONDeltas(argumentsJSON string, contentIndex *int) []*AnthropicStreamEvent {
	var events []*AnthropicStreamEvent

	// Chunk size for synthetic streaming (similar to how Anthropic chunks arguments)
	chunkSize := 8 // Small chunks to simulate realistic streaming

	// Start with empty delta to match Anthropic's behavior
	events = append(events, &AnthropicStreamEvent{
		Type:  AnthropicStreamEventTypeContentBlockDelta,
		Index: contentIndex,
		Delta: &AnthropicStreamDelta{
			Type:        AnthropicStreamDeltaTypeInputJSON,
			PartialJSON: schemas.Ptr(""),
		},
	})

	// Break the JSON into chunks on rune boundaries — slicing by bytes would
	// split a multi-byte UTF-8 rune across two deltas, emitting invalid UTF-8 on
	// the wire (the SDK's SSE decoder rejects it). Concatenating the rune chunks
	// still reconstructs the exact JSON for parsing at content_block_stop.
	runes := []rune(argumentsJSON)
	for i := 0; i < len(runes); i += chunkSize {
		end := min(i+chunkSize, len(runes))

		chunk := string(runes[i:end])
		events = append(events, &AnthropicStreamEvent{
			Type:  AnthropicStreamEventTypeContentBlockDelta,
			Index: contentIndex,
			Delta: &AnthropicStreamDelta{
				Type:        AnthropicStreamDeltaTypeInputJSON,
				PartialJSON: &chunk,
			},
		})
	}

	return events
}

// rawCaptureExtraFields returns the extra fields to echo on Anthropic-shaped responses, or
// nil when the caller did not request a raw capture.
//
// The gate is the presence of RawRequest/RawResponse rather than a context flag, because
// those are exactly what the send_back_raw_request / send_back_raw_response settings (and
// the x-bf-send-back-raw-request header) populate. Reading the values themselves keeps the
// echo correct no matter which of those switches turned it on, and keeps it off when a
// provider silently declined to capture anything.
//
// The returned pointer aliases a copy, so a caller mutating the echo cannot reach back into
// the BifrostResponse the rest of the pipeline (logging, tracing, plugins) still reads.
func rawCaptureExtraFields(extra schemas.BifrostResponseExtraFields) *schemas.BifrostResponseExtraFields {
	if extra.RawRequest == nil && extra.RawResponse == nil {
		return nil
	}
	echo := extra
	return &echo
}

// openCallAnsweredLater reports whether a later input item carries the output of a call in group that has no
// result among pending yet, so the turn's results are still incomplete at this point of the input.
func openCallAnsweredLater(rest []schemas.ResponsesMessage, pending []AnthropicContentBlock, group map[string]bool) bool {
	if len(group) == 0 {
		return false
	}
	answered := make(map[string]bool, len(pending))
	open := len(group)
	for _, block := range pending {
		if block.ToolUseID != nil && group[*block.ToolUseID] && !answered[*block.ToolUseID] {
			answered[*block.ToolUseID] = true
			open--
		}
	}
	// The ordinary turn: every call is answered, so nothing is still to come and the input is not scanned.
	if open == 0 {
		return false
	}
	for _, item := range rest {
		if item.Type == nil || (*item.Type != schemas.ResponsesMessageTypeFunctionCallOutput && *item.Type != schemas.ResponsesMessageTypeComputerCallOutput) ||
			item.ResponsesToolMessage == nil || item.ResponsesToolMessage.CallID == nil {
			continue
		}
		// Group and pending ids are sanitized tool_use ids, so the raw call id is sanitized to match them.
		if id := providerUtils.SanitizeAnthropicToolUseID(*item.ResponsesToolMessage.CallID); group[id] && !answered[id] {
			return true
		}
	}
	return false
}
