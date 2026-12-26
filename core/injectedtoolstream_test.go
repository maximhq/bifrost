package bifrost

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type chatDelta struct {
	role, text, finish string
	call               *schemas.ChatAssistantMessageToolCall
	usage              *schemas.BifrostLLMUsage
	noChoice           bool
}

func chatStreamChunk(id string, d chatDelta) *schemas.BifrostChatResponse {
	resp := &schemas.BifrostChatResponse{ID: id, Created: 100, Model: "m", Object: "chat.completion.chunk", Usage: d.usage}
	if d.noChoice {
		return resp
	}
	delta := &schemas.ChatStreamResponseChoiceDelta{}
	if d.role != "" {
		delta.Role = schemas.Ptr(d.role)
	}
	if d.text != "" {
		delta.Content = schemas.Ptr(d.text)
	}
	if d.call != nil {
		delta.ToolCalls = []schemas.ChatAssistantMessageToolCall{*d.call}
	}
	choice := schemas.BifrostResponseChoice{ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: delta}}
	if d.finish != "" {
		choice.FinishReason = schemas.Ptr(d.finish)
	}
	resp.Choices = []schemas.BifrostResponseChoice{choice}
	return resp
}

func callStart(index uint16, id, name string) *schemas.ChatAssistantMessageToolCall {
	return &schemas.ChatAssistantMessageToolCall{
		Index: index, ID: schemas.Ptr(id), Type: schemas.Ptr("function"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name)},
	}
}

func callArgs(index uint16, fragment string) *schemas.ChatAssistantMessageToolCall {
	return &schemas.ChatAssistantMessageToolCall{Index: index, Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: fragment}}
}

func usage(prompt int) *schemas.BifrostLLMUsage {
	return &schemas.BifrostLLMUsage{PromptTokens: prompt, CompletionTokens: 1, TotalTokens: prompt + 1}
}

// feed runs a turn's chunks through the session; the last chunk is the stream's final one.
func feed(s *injectedChatStream, id string, deltas ...chatDelta) []streamEmit {
	var out []streamEmit
	for i, d := range deltas {
		out = append(out, s.onChunk(chatStreamChunk(id, d), i == len(deltas)-1)...)
	}
	return out
}

func emittedText(emits []streamEmit) string {
	var text string
	for _, e := range emits {
		if d := e.resp.Choices; len(d) > 0 && d[0].Delta != nil && d[0].Delta.Content != nil {
			text += *d[0].Delta.Content
		}
	}
	return text
}

func TestInjectedChatStream_TextThenInjectedCallThenAnswer(t *testing.T) {
	s := newInjectedChatStream(testInjectedSet(t))

	turn1 := feed(s, "turn-1",
		chatDelta{role: "assistant", text: "Let me "},
		chatDelta{text: "search."},
		chatDelta{call: callStart(0, "c1", "web_search")},
		chatDelta{call: callArgs(0, `{"query":`)},
		chatDelta{call: callArgs(0, `"paris"}`)},
		chatDelta{finish: "tool_calls"},
		chatDelta{noChoice: true, usage: usage(10)},
	)
	assert.Equal(t, "Let me search.", emittedText(turn1), "text streams to the client live")
	for _, e := range turn1 {
		assert.False(t, e.terminal)
		assert.Empty(t, e.resp.Choices[0].Delta.ToolCalls, "injected call deltas never reach the client")
		assert.Nil(t, e.resp.Choices[0].FinishReason)
		assert.Nil(t, e.resp.Usage)
	}
	require.True(t, s.continues())

	assistant, injected := s.endTurn()
	require.Len(t, injected, 1)
	assert.Equal(t, `{"query":"paris"}`, injected[0].Function.Arguments)
	assert.Equal(t, "Let me search.", *assistant.Content.ContentStr)
	require.Len(t, assistant.ToolCalls, 1)

	turn2 := feed(s, "turn-2",
		chatDelta{role: "assistant", text: "Sunny."},
		chatDelta{finish: "stop", usage: usage(20)},
	)
	require.Len(t, turn2, 2)
	assert.Nil(t, turn2[0].resp.Choices[0].Delta.Role, "the role is sent once per client stream")
	last := turn2[1]
	assert.True(t, last.terminal)
	assert.Equal(t, "stop", *last.resp.Choices[0].FinishReason)
	assert.Equal(t, 30, last.resp.Usage.PromptTokens, "the terminal chunk carries usage for every turn")
	assert.False(t, s.continues())

	all := append(turn1, turn2...)
	for i, e := range all {
		assert.Equal(t, "turn-1", e.resp.ID, "every chunk carries the first turn's id")
		assert.Equal(t, i, e.resp.ExtraFields.ChunkIndex, "chunk indexes run across turns")
	}
}

func TestInjectedChatStream_ClientCallBeforeInjectedCallIsDropped(t *testing.T) {
	s := newInjectedChatStream(testInjectedSet(t))
	emits := feed(s, "t",
		chatDelta{call: callStart(0, "c1", "get_weather")},
		chatDelta{call: callArgs(0, `{}`)},
		chatDelta{call: callStart(1, "c2", "web_search")},
		chatDelta{call: callArgs(1, `{"query":"x"}`)},
		chatDelta{finish: "tool_calls", usage: usage(5)},
	)
	assert.Empty(t, emits, "nothing client-visible was produced")
	require.True(t, s.continues())
	assistant, injected := s.endTurn()
	require.Len(t, injected, 1)
	assert.Equal(t, "c2", *injected[0].ID)
	require.Len(t, assistant.ToolCalls, 1, "the client call has no result to pair with, so it is not replayed")
}

func TestInjectedChatStream_ClientCallsOnlyAreReturnedWhole(t *testing.T) {
	s := newInjectedChatStream(testInjectedSet(t))
	emits := feed(s, "t",
		chatDelta{role: "assistant"},
		chatDelta{call: callStart(0, "c1", "get_weather")},
		chatDelta{call: callArgs(0, `{"city":`)},
		chatDelta{call: callArgs(0, `"paris"}`)},
		chatDelta{finish: "tool_calls", usage: usage(5)},
	)
	assert.False(t, s.continues())
	terminal := emits[len(emits)-1]
	require.True(t, terminal.terminal)
	calls := terminal.resp.Choices[0].Delta.ToolCalls
	require.Len(t, calls, 1, "buffered client call deltas are released as one complete call")
	assert.Equal(t, "c1", *calls[0].ID)
	assert.Equal(t, "get_weather", *calls[0].Function.Name)
	assert.Equal(t, `{"city":"paris"}`, calls[0].Function.Arguments)
	assert.Equal(t, "tool_calls", *terminal.resp.Choices[0].FinishReason)
}

func TestInjectedChatStream_StopsAtMaxDepth(t *testing.T) {
	set := testInjectedSet(t)
	set.maxDepth = 1
	s := newInjectedChatStream(set)
	emits := feed(s, "t",
		chatDelta{call: callStart(0, "c1", "web_search")},
		chatDelta{finish: "tool_calls", usage: usage(5)},
	)
	assert.False(t, s.continues())
	terminal := emits[len(emits)-1]
	assert.True(t, terminal.terminal)
	assert.Empty(t, terminal.resp.Choices[0].Delta.ToolCalls, "an unexecuted injected call never reaches the client")
	assert.Equal(t, "stop", *terminal.resp.Choices[0].FinishReason)
}

// gateCountingTracer counts every chunk that passes through the pause/resume gate.
type gateCountingTracer struct {
	schemas.NoOpTracer
	sends atomic.Int32
}

func (t *gateCountingTracer) GateSend(traceID string, chunk *schemas.BifrostStreamChunk, isFinal, isHardErr bool, ch chan *schemas.BifrostStreamChunk, ctx *schemas.BifrostContext) bool {
	t.sends.Add(1)
	return t.NoOpTracer.GateSend(traceID, chunk, isFinal, isHardErr, ch, ctx)
}

// A provider gates every chunk it sends on its own channel. Gating it again on the way
// to the client would buffer or replay it twice, so the pump forwards it as is.
func TestForwardUpstreamChunks_DoesNotGateTwice(t *testing.T) {
	tracer := &gateCountingTracer{}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStreamGated, true)
	ctx.SetValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace")

	upstream := make(chan *schemas.BifrostStreamChunk, 2)
	upstream <- &schemas.BifrostStreamChunk{}
	upstream <- &schemas.BifrostStreamChunk{}
	close(upstream)
	out := make(chan *schemas.BifrostStreamChunk, 2)
	forwardUpstreamChunks(ctx, upstream, out)

	assert.Len(t, out, 2, "every provider chunk reaches the client")
	assert.Zero(t, tracer.sends.Load(), "chunks the provider already gated are not gated again")
}

type responsesEvents struct {
	seq    int
	respID string
}

func (r *responsesEvents) ev(typ schemas.ResponsesStreamResponseType) *schemas.BifrostResponsesStreamResponse {
	e := &schemas.BifrostResponsesStreamResponse{Type: typ, SequenceNumber: r.seq}
	r.seq++
	return e
}

func (r *responsesEvents) created() *schemas.BifrostResponsesStreamResponse {
	e := r.ev(schemas.ResponsesStreamResponseTypeCreated)
	e.Response = &schemas.BifrostResponsesResponse{ID: schemas.Ptr(r.respID)}
	return e
}

func (r *responsesEvents) item(typ schemas.ResponsesStreamResponseType, index int, item schemas.ResponsesMessage) *schemas.BifrostResponsesStreamResponse {
	e := r.ev(typ)
	e.OutputIndex = schemas.Ptr(index)
	e.Item = &item
	return e
}

func (r *responsesEvents) textDelta(index int, itemID, text string) *schemas.BifrostResponsesStreamResponse {
	e := r.ev(schemas.ResponsesStreamResponseTypeOutputTextDelta)
	e.OutputIndex = schemas.Ptr(index)
	e.ItemID = schemas.Ptr(itemID)
	e.Delta = schemas.Ptr(text)
	return e
}

func (r *responsesEvents) argsDelta(index int, itemID, args string) *schemas.BifrostResponsesStreamResponse {
	e := r.ev(schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta)
	e.OutputIndex = schemas.Ptr(index)
	e.ItemID = schemas.Ptr(itemID)
	e.Delta = schemas.Ptr(args)
	return e
}

func (r *responsesEvents) completed(input int) *schemas.BifrostResponsesStreamResponse {
	e := r.ev(schemas.ResponsesStreamResponseTypeCompleted)
	e.Response = &schemas.BifrostResponsesResponse{
		ID:    schemas.Ptr(r.respID),
		Usage: &schemas.ResponsesResponseUsage{InputTokens: input, OutputTokens: 1, TotalTokens: input + 1},
	}
	return e
}

func textItem(id, text string) schemas.ResponsesMessage {
	m := responsesText(text)
	m.ID = schemas.Ptr(id)
	return m
}

func feedResponses(s *injectedResponsesStream, events ...*schemas.BifrostResponsesStreamResponse) []responsesEmit {
	var out []responsesEmit
	for i, e := range events {
		out = append(out, s.onEvent(e, i == len(events)-1)...)
	}
	return out
}

func TestInjectedResponsesStream_TwoTurnsBecomeOneResponse(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	t1 := &responsesEvents{respID: "resp_1"}
	turn1 := feedResponses(s,
		t1.created(),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, textItem("msg_1", "")),
		t1.textDelta(0, "msg_1", "Searching."),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, textItem("msg_1", "Searching.")),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, responsesFunctionCall("c1", "web_search")),
		t1.argsDelta(1, "fc_c1", `{"query":"q"}`),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 1, responsesFunctionCall("c1", "web_search")),
		t1.completed(10),
	)
	require.True(t, s.continues())
	items, injected := s.endTurn()
	require.Len(t, injected, 1)
	assert.Equal(t, "c1", *injected[0].ID)
	require.Len(t, items, 2, "the turn's text and the injected call are replayed")

	t2 := &responsesEvents{respID: "resp_2"}
	turn2 := feedResponses(s,
		t2.created(),
		t2.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, textItem("msg_2", "")),
		t2.textDelta(0, "msg_2", "Sunny."),
		t2.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, textItem("msg_2", "Sunny.")),
		t2.completed(20),
	)
	assert.False(t, s.continues())

	all := append(turn1, turn2...)
	var types []schemas.ResponsesStreamResponseType
	var indexes []int
	for i, e := range all {
		assert.Equal(t, i, e.event.SequenceNumber, "sequence numbers run across turns without gaps")
		types = append(types, e.event.Type)
		if e.event.OutputIndex != nil {
			indexes = append(indexes, *e.event.OutputIndex)
		}
		assert.NotEqual(t, schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta, e.event.Type, "no injected call event reaches the client")
	}
	assert.Equal(t, []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeCreated,
		schemas.ResponsesStreamResponseTypeOutputItemAdded, schemas.ResponsesStreamResponseTypeOutputTextDelta, schemas.ResponsesStreamResponseTypeOutputItemDone,
		schemas.ResponsesStreamResponseTypeOutputItemAdded, schemas.ResponsesStreamResponseTypeOutputTextDelta, schemas.ResponsesStreamResponseTypeOutputItemDone,
		schemas.ResponsesStreamResponseTypeCompleted,
	}, types)
	assert.Equal(t, []int{0, 0, 0, 1, 1, 1}, indexes, "the second turn's message takes the next client output index")

	last := all[len(all)-1]
	require.True(t, last.terminal)
	assert.Equal(t, "resp_1", *last.event.Response.ID)
	require.Len(t, last.event.Response.Output, 2)
	assert.Equal(t, 30, last.event.Response.Usage.InputTokens)
}

func TestInjectedResponsesStream_ClientCallIsReleasedAtTurnEnd(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.argsDelta(0, "fc_c1", `{}`),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
		r.completed(5),
	)
	assert.False(t, s.continues())
	var types []schemas.ResponsesStreamResponseType
	for _, e := range emits {
		types = append(types, e.event.Type)
	}
	assert.Equal(t, []schemas.ResponsesStreamResponseType{
		schemas.ResponsesStreamResponseTypeCreated,
		schemas.ResponsesStreamResponseTypeOutputItemAdded,
		schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
		schemas.ResponsesStreamResponseTypeOutputItemDone,
		schemas.ResponsesStreamResponseTypeCompleted,
	}, types, "the client call's events are held, then released in order before completion")
	last := emits[len(emits)-1]
	require.Len(t, last.event.Response.Output, 1)
	assert.Equal(t, "c1", *last.event.Response.Output[0].CallID)
}

// A call inside a caller's namespace is the caller's tool even when it shares a name
// with an injected one, so the stream releases it to the client instead of hiding it.
func TestInjectedResponsesStream_CallerNamespacedCallReachesClient(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	call := responsesFunctionCall("c1", "web_search")
	call.Namespace = schemas.Ptr("mcp__demo")
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, call),
		r.argsDelta(0, "fc_c1", `{}`),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, call),
		r.completed(5),
	)
	assert.False(t, s.continues(), "the gateway does not run the caller's namespaced call")
	last := emits[len(emits)-1]
	require.True(t, last.terminal)
	require.Len(t, last.event.Response.Output, 1, "the caller's call reaches the client")
	assert.Equal(t, "c1", *last.event.Response.Output[0].CallID)
	assert.Equal(t, "mcp__demo", *last.event.Response.Output[0].Namespace)
}

func TestInjectedResponsesStream_ClientCallBeforeInjectedCallIsDropped(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, responsesFunctionCall("c2", "web_search")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 1, responsesFunctionCall("c2", "web_search")),
		r.completed(5),
	)
	require.Len(t, emits, 1, "only response.created reaches the client")
	require.True(t, s.continues())
	items, injected := s.endTurn()
	require.Len(t, injected, 1)
	require.Len(t, items, 1, "the client call is not replayed: it has no output to pair with")
	assert.Equal(t, "c2", *items[0].CallID)
}

// A client call the model sends before a text item stays ahead of it: once a client
// call is held, later items in the turn are held too and released in upstream order,
// so output indexes and response.completed output keep the model's order.
func TestInjectedResponsesStream_ClientCallBeforeTextKeepsOrder(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, textItem("msg_1", "")),
		r.textDelta(1, "msg_1", "Checking."),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 1, textItem("msg_1", "Checking.")),
		r.completed(5),
	)
	var order []string
	for _, e := range emits {
		if e.event.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded {
			order = append(order, fmt.Sprintf("%s@%d", *e.event.Item.Type, *e.event.OutputIndex))
		}
	}
	assert.Equal(t, []string{"function_call@0", "message@1"}, order)
	output := emits[len(emits)-1].event.Response.Output
	require.Len(t, output, 2)
	assert.Equal(t, schemas.ResponsesMessageTypeFunctionCall, *output[0].Type, "response.completed keeps the model's order")
	assert.Equal(t, schemas.ResponsesMessageTypeMessage, *output[1].Type)
}

// When an injected call follows, the held client call is dropped and the text held
// behind it is released at once, under the next contiguous index.
func TestInjectedResponsesStream_HeldTextReleasedWhenInjectedCallDropsClientCall(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, textItem("msg_1", "")),
		r.textDelta(1, "msg_1", "Checking."),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 2, responsesFunctionCall("c2", "web_search")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 2, responsesFunctionCall("c2", "web_search")),
		r.completed(5),
	)
	require.True(t, s.continues())
	var got []string
	for _, e := range emits {
		if e.event.OutputIndex != nil {
			got = append(got, fmt.Sprintf("%s@%d", e.event.Type, *e.event.OutputIndex))
		}
	}
	assert.Equal(t, []string{"response.output_item.added@0", "response.output_text.delta@0"}, got,
		"the text takes index 0; the dropped client call never reaches the client")
}

// response.completed describes the same response as response.created, so it keeps the
// first turn's creation time.
func TestInjectedResponsesStream_CompletedKeepsFirstTurnCreatedAt(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	t1 := &responsesEvents{respID: "resp_1"}
	created := t1.created()
	created.Response.CreatedAt = 100
	feedResponses(s, created,
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "web_search")),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "web_search")),
		t1.completed(10),
	)
	s.endTurn()
	t2 := &responsesEvents{respID: "resp_2"}
	created2 := t2.created()
	created2.Response.CreatedAt = 200
	done := t2.completed(20)
	done.Response.CreatedAt = 200
	emits := feedResponses(s, created2, done)
	assert.Equal(t, 100, emits[len(emits)-1].event.Response.CreatedAt)
}

// Holding items behind a client call keeps the model's order, but not without bound:
// once held text passes heldTextLimit everything held is released in order, the client
// call first, and the rest of the turn streams live.
func TestInjectedResponsesStream_HoldIsBounded(t *testing.T) {
	defer func(limit int) { heldTextLimit = limit }(heldTextLimit)
	heldTextLimit = 8

	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	var live []responsesEmit
	for _, e := range []*schemas.BifrostResponsesStreamResponse{
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, textItem("msg_1", "")),
		r.textDelta(1, "msg_1", "a long "),
		r.textDelta(1, "msg_1", "answer that keeps going"),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
	} {
		live = append(live, s.onEvent(e, false)...)
	}
	var order []string
	var text string
	for _, e := range live {
		switch {
		case e.event.Item != nil && e.event.Item.Type != nil && *e.event.Item.Type == schemas.ResponsesMessageTypeFunctionCall:
			order = append(order, string(e.event.Type))
		case e.event.Type == schemas.ResponsesStreamResponseTypeOutputTextDelta:
			if len(order) == 0 || order[len(order)-1] != "text" {
				order = append(order, "text")
			}
			text += *e.event.Delta
		}
	}
	assert.Equal(t, []string{
		string(schemas.ResponsesStreamResponseTypeOutputItemAdded),
		"text",
		string(schemas.ResponsesStreamResponseTypeOutputItemDone),
	}, order, "the client call keeps its place ahead of the text, and its later events stream live")
	assert.Equal(t, "a long answer that keeps going", text, "text past the limit streams live, in order")

	end := s.onEvent(r.completed(5), true)
	require.NotEmpty(t, end)
	var calls int
	for _, item := range end[len(end)-1].event.Response.Output {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeFunctionCall {
			calls++
		}
	}
	assert.Equal(t, 1, calls, "the released client call is in the final output once")
}

// A client call released past the bound has reached the client, which will answer it.
// An injected call later in the turn therefore cannot re-ask the model: the next request
// would leave out the call the client already holds. The turn ends the loop as maxDepth
// does: every client call stays, and the injected call stays hidden and unexecuted.
func TestInjectedResponsesStream_ReleasedClientCallEndsTheLoop(t *testing.T) {
	defer func(limit int) { heldTextLimit = limit }(heldTextLimit)
	heldTextLimit = 8

	s := newInjectedResponsesStream(testInjectedSet(t))
	r := &responsesEvents{respID: "resp_1"}
	var emits []responsesEmit
	for _, e := range []*schemas.BifrostResponsesStreamResponse{
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, textItem("msg_1", "")),
		r.textDelta(1, "msg_1", "a long answer that keeps going"),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 2, responsesFunctionCall("c2", "web_search")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 2, responsesFunctionCall("c2", "web_search")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 3, responsesFunctionCall("c3", "get_time")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 3, responsesFunctionCall("c3", "get_time")),
	} {
		emits = append(emits, s.onEvent(e, false)...)
	}
	emits = append(emits, s.onEvent(r.completed(5), true)...)

	assert.False(t, s.continues(), "the client already holds a call, so the model is not re-asked")
	var calls []string
	for _, item := range emits[len(emits)-1].event.Response.Output {
		if item.ResponsesToolMessage != nil && item.CallID != nil {
			calls = append(calls, *item.CallID)
		}
	}
	assert.Equal(t, []string{"c1", "c3"}, calls, "every client call stays; the unexecuted injected call stays hidden")
}

// On the last permitted turn the loop stops executing, so a turn mixing injected and
// client calls keeps its client calls, as chat does at maxDepth.
func TestInjectedResponsesStream_ClientCallsSurviveAtMaxDepth(t *testing.T) {
	set := testInjectedSet(t)
	set.maxDepth = 1
	s := newInjectedResponsesStream(set)
	r := &responsesEvents{respID: "resp_1"}
	emits := feedResponses(s,
		r.created(),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "get_weather")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 1, responsesFunctionCall("c2", "web_search")),
		r.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 1, responsesFunctionCall("c2", "web_search")),
		r.completed(5),
	)
	assert.False(t, s.continues())
	output := emits[len(emits)-1].event.Response.Output
	require.Len(t, output, 1, "the client call survives; the unexecuted injected call stays hidden")
	assert.Equal(t, "c1", *output[0].CallID)
}

func TestInjectedResponsesStream_KeepsAdvisorIterations(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	withAdvisorPass := func(e *schemas.BifrostResponsesStreamResponse, input int) *schemas.BifrostResponsesStreamResponse {
		e.Response.Usage.Iterations = []schemas.ResponsesResponseUsage{{Type: schemas.Ptr("advisor_message"), Model: schemas.Ptr("claude-opus-4-8"), InputTokens: input, OutputTokens: 1}}
		return e
	}
	t1 := &responsesEvents{respID: "resp_1"}
	feedResponses(s, t1.created(),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "web_search")),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "web_search")),
		withAdvisorPass(t1.completed(10), 100),
	)
	s.endTurn()
	t2 := &responsesEvents{respID: "resp_2"}
	turn2 := feedResponses(s, t2.created(),
		t2.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, textItem("msg_2", "Sunny.")),
		t2.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, textItem("msg_2", "Sunny.")),
		withAdvisorPass(t2.completed(20), 200),
	)

	last := turn2[len(turn2)-1]
	require.True(t, last.terminal)
	iterations := last.event.Response.Usage.Iterations
	require.Len(t, iterations, 2, "both turns' advisor passes must reach pricing")
	assert.Equal(t, 100, iterations[0].InputTokens)
	assert.Equal(t, 200, iterations[1].InputTokens)
}

// A failure delivered as an ordinary event ends the client stream; it must still carry
// the usage of the turns that finished before it.
func TestInjectedResponsesStream_FailureEventCarriesEarlierUsage(t *testing.T) {
	s := newInjectedResponsesStream(testInjectedSet(t))
	t1 := &responsesEvents{respID: "resp_1"}
	feedResponses(s, t1.created(),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemAdded, 0, responsesFunctionCall("c1", "web_search")),
		t1.item(schemas.ResponsesStreamResponseTypeOutputItemDone, 0, responsesFunctionCall("c1", "web_search")),
		t1.completed(10),
	)
	s.endTurn()
	t2 := &responsesEvents{respID: "resp_2"}
	failed := t2.ev(schemas.ResponsesStreamResponseTypeFailed)
	failed.Response = &schemas.BifrostResponsesResponse{ID: schemas.Ptr("resp_2"), Usage: &schemas.ResponsesResponseUsage{InputTokens: 3, TotalTokens: 3}}
	emits := feedResponses(s, failed)
	require.Len(t, emits, 1)
	require.NotNil(t, emits[0].event.Response.Usage)
	assert.Equal(t, 13, emits[0].event.Response.Usage.InputTokens, "the failure bills the finished turn too")
}

// A streaming Responses request that defers tools on gpt-4o (no native tool search)
// goes through the gateway search: the first upstream turn searches, the second
// carries the loaded tool, and the client stream shows neither the search call nor a
// second response.created.
func TestResponsesStream_GatewayToolSearch(t *testing.T) {
	searchTurn := sseHandler(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"gpt-4o","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_s1","name":"bifrost_tool_search","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{\"query\":\"weather\"}"}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_s1","name":"bifrost_tool_search","arguments":"{\"query\":\"weather\"}"}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_s1","name":"bifrost_tool_search","arguments":"{\"query\":\"weather\"}"}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`,
	)
	answerTurn := sseHandler(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_2","object":"response","created_at":2,"status":"in_progress","model":"gpt-4o","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_2","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_2","delta":"It is sunny."}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"msg_2","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"It is sunny.","annotations":[]}]}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_2","object":"response","created_at":2,"status":"completed","model":"gpt-4o","output":[{"id":"msg_2","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"It is sunny.","annotations":[]}]}],"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}}`,
	)
	recorder := &recordingServer{}
	recorder.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if recorder.record(string(body)) == 1 {
			searchTurn(w, r)
			return
		}
		answerTurn(w, r)
	}))
	defer recorder.Close()

	account := NewMockAccount()
	configureUpstream(account, schemas.OpenAI, "openai-key", recorder.URL, 0)
	client := newStreamTestClient(t, account)

	req := deferredToolsResponsesRequest(schemas.OpenAI, "gpt-4o").ResponsesRequest
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	stream, bifrostErr := client.ResponsesStreamRequest(ctx, req)
	require.Nil(t, bifrostErr)

	var text strings.Builder
	var created, completed int
	var final *schemas.BifrostResponsesResponse
	for chunk := range stream {
		require.Nil(t, chunk.BifrostError, "unexpected stream error")
		ev := chunk.BifrostResponsesStreamResponse
		if ev == nil {
			continue
		}
		if ev.Item != nil && ev.Item.ResponsesToolMessage != nil && ev.Item.Name != nil {
			assert.NotEqual(t, "bifrost_tool_search", *ev.Item.Name, "the search call reached the client")
		}
		switch ev.Type {
		case schemas.ResponsesStreamResponseTypeCreated:
			created++
		case schemas.ResponsesStreamResponseTypeOutputTextDelta:
			if ev.Delta != nil {
				text.WriteString(*ev.Delta)
			}
		case schemas.ResponsesStreamResponseTypeCompleted:
			completed++
			final = ev.Response
		}
	}

	bodies := recorder.snapshot()
	require.Len(t, bodies, 2, "want a search turn and an answer turn")
	names := func(body string) []string {
		var out []string
		for _, tool := range gjson.Get(body, "tools").Array() {
			out = append(out, tool.Get("name").String())
		}
		return out
	}
	assert.Equal(t, []string{"lookup_city", "bifrost_tool_search"}, names(bodies[0]))
	assert.Equal(t, []string{"lookup_city", "get_weather", "bifrost_tool_search"}, names(bodies[1]))
	assert.Contains(t, gjson.Get(bodies[1], `input.#(type=="function_call_output").output`).String(), "get_weather")

	assert.Equal(t, "It is sunny.", text.String())
	assert.Equal(t, 1, created, "one client response")
	assert.Equal(t, 1, completed)
	require.NotNil(t, final)
	require.NotNil(t, final.Usage)
	assert.Equal(t, 30, final.Usage.InputTokens, "usage summed across turns")
}

// The streaming loop sends its last allowed turn without the search, as the
// non-streaming loop does, so a model that keeps searching answers with what it loaded
// instead of the client receiving a response with no output.
func TestResponsesStream_GatewayToolSearchLastTurnCannotSearch(t *testing.T) {
	searchTurn := sseHandler(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"gpt-4o","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_s1","name":"bifrost_tool_search","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{\"query\":\"weather\"}"}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_s1","name":"bifrost_tool_search","arguments":"{\"query\":\"weather\"}"}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_s1","name":"bifrost_tool_search","arguments":"{\"query\":\"weather\"}"}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`,
	)
	answerTurn := sseHandler(
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_3","object":"response","created_at":3,"status":"in_progress","model":"gpt-4o","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_3","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_3","delta":"It is sunny."}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"id":"msg_3","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"It is sunny.","annotations":[]}]}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_3","object":"response","created_at":3,"status":"completed","model":"gpt-4o","output":[{"id":"msg_3","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"It is sunny.","annotations":[]}]}],"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}}`,
	)
	recorder := &recordingServer{}
	recorder.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorder.record(string(body))
		// The model searches whenever it can.
		if gjson.Get(string(body), `tools.#(name=="bifrost_tool_search")`).Exists() {
			searchTurn(w, r)
			return
		}
		answerTurn(w, r)
	}))
	defer recorder.Close()

	account := NewMockAccount()
	configureUpstream(account, schemas.OpenAI, "openai-key", recorder.URL, 0)
	client := newStreamTestClient(t, account)

	req := deferredToolsResponsesRequest(schemas.OpenAI, "gpt-4o").ResponsesRequest
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	stream, bifrostErr := client.ResponsesStreamRequest(ctx, req)
	require.Nil(t, bifrostErr)

	var text strings.Builder
	var final *schemas.BifrostResponsesResponse
	for chunk := range stream {
		require.Nil(t, chunk.BifrostError, "unexpected stream error")
		ev := chunk.BifrostResponsesStreamResponse
		if ev == nil {
			continue
		}
		switch ev.Type {
		case schemas.ResponsesStreamResponseTypeOutputTextDelta:
			if ev.Delta != nil {
				text.WriteString(*ev.Delta)
			}
		case schemas.ResponsesStreamResponseTypeCompleted:
			final = ev.Response
		}
	}

	bodies := recorder.snapshot()
	require.Len(t, bodies, 3, "two search turns, then the last turn")
	names := func(body string) []string {
		var out []string
		for _, tool := range gjson.Get(body, "tools").Array() {
			out = append(out, tool.Get("name").String())
		}
		return out
	}
	assert.Equal(t, []string{"lookup_city", "get_weather", "bifrost_tool_search"}, names(bodies[1]), "a turn before the last can still search")
	assert.Equal(t, []string{"lookup_city", "get_weather"}, names(bodies[2]), "the last turn has only the tools already loaded")
	assert.False(t, gjson.Get(bodies[2], `input.#(name=="bifrost_tool_search")`).Exists(), "a search call in the last turn's input")
	assert.False(t, gjson.Get(bodies[2], `input.#(type=="function_call_output")`).Exists(), "a search result in the last turn's input")
	assert.Contains(t, bodies[2], "Tool searches already run", "the earlier searches reach the last turn as text")
	assert.Equal(t, "It is sunny.", text.String())
	require.NotNil(t, final)
	assert.NotEmpty(t, final.Output, "the client gets the last turn's answer, not an empty completed response")
}

// TestChainInjectedStream_DelayedFirstTurnFinalizerDoesNotReleasePipelineEarly pins that
// a delayed deferred finalizer from an earlier injected-tool turn cannot call
// postHookSpanFinalizer (and recycle the PluginPipeline) while a later turn is still
// inside its terminal postHookRunner call.
func TestChainInjectedStream_DelayedFirstTurnFinalizerDoesNotReleasePipelineEarly(t *testing.T) {
	turn1FinalizerReady := make(chan struct{})
	turn1ReleaseFinalizer := make(chan struct{})
	turn1FinalizerDone := make(chan struct{})
	turn2InTerminalHook := make(chan struct{})
	turn2ReleaseTerminalHook := make(chan struct{})

	var finalizerCalls atomic.Int32
	var postHookFinished atomic.Bool
	var finalizedBeforeHookFinished atomic.Bool

	turn := 0
	turns := injectedStreamTurns{
		process: func(result *schemas.BifrostResponse, final bool) ([]clientEmit, bool) {
			if turn == 1 {
				// Turn 1 triggers a continuation turn without ending the client stream.
				return nil, true
			}
			// Turn 2 emits the terminal client chunk.
			return []clientEmit{{result: result, terminal: final}}, true
		},
		continues: func() bool { return turn == 1 },
		usage:     func() *schemas.BifrostLLMUsage { return nil },
		advance:   func() {},
		dispatch: func(runner schemas.PostHookRunner, finalizer func(context.Context)) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			turn++
			thisTurn := turn
			ch := make(chan *schemas.BifrostStreamChunk, 1)
			go func() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				resp := &schemas.BifrostResponse{ChatResponse: chatStreamChunk(fmt.Sprintf("turn-%d", thisTurn), chatDelta{text: "ok", finish: "stop"})}
				_, _ = runner(ctx, resp, nil)
				close(ch)
				if thisTurn == 1 {
					// Simulate provider defer order: channel closes first, then delayed finalizer runs.
					close(turn1FinalizerReady)
					<-turn1ReleaseFinalizer
					finalizer(ctx)
					close(turn1FinalizerDone)
					return
				}
				finalizer(ctx)
			}()
			return ch, nil
		},
	}

	postHookRunner := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		close(turn2InTerminalHook)
		<-turn2ReleaseTerminalHook
		postHookFinished.Store(true)
		return result, bifrostErr
	}
	postHookSpanFinalizer := func(_ context.Context) {
		if !postHookFinished.Load() {
			finalizedBeforeHookFinished.Store(true)
		}
		finalizerCalls.Add(1)
	}

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
	out, bifrostErr := chainInjectedStream(ctx, turns, postHookRunner, postHookSpanFinalizer)
	require.Nil(t, bifrostErr)

	<-turn1FinalizerReady
	<-turn2InTerminalHook

	// Let turn 1's delayed finalizer run while turn 2 is still blocked inside postHookRunner.
	close(turn1ReleaseFinalizer)
	<-turn1FinalizerDone

	assert.Zero(t, finalizerCalls.Load(), "turn 1 finalizer must not finalize pipeline while turn 2 postHookRunner is still running")

	close(turn2ReleaseTerminalHook)
	for range out {
	}

	require.Eventually(t, func() bool {
		return finalizerCalls.Load() == 1
	}, 5*time.Second, time.Millisecond)
	assert.False(t, finalizedBeforeHookFinished.Load(), "postHookSpanFinalizer must never run before terminal postHookRunner finishes")
}
