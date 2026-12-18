package protocols

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

func mustParse(t *testing.T, s string) jsonv.Value {
	t.Helper()
	v, err := jsonv.Parse([]byte(s))
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

// frameEvents parses SSE frames into (event type, data value) pairs.
func frameEvents(t *testing.T, frames []string) []struct {
	Type string
	Data jsonv.Value
} {
	t.Helper()
	out := []struct {
		Type string
		Data jsonv.Value
	}{}
	for _, f := range frames {
		if !strings.HasSuffix(f, "\n\n") {
			t.Fatalf("frame not blank-line terminated: %q", f)
		}
		data, ok := FrameData(f)
		if !ok {
			t.Fatalf("frame without data: %q", f)
		}
		v := mustParse(t, data)
		out = append(out, struct {
			Type string
			Data jsonv.Value
		}{strOr(get(v, "type"), ""), v})
	}
	return out
}

func eventTypes(events []struct {
	Type string
	Data jsonv.Value
}) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func joinTypes(events []struct {
	Type string
	Data jsonv.Value
}) string {
	return strings.Join(eventTypes(events), ",")
}

const callerBody = `{"model":"m","tools":[
	{"type":"function","function":{"name":"bash","parameters":{"type":"object","properties":{"cmd":{"type":"string"},"cwd":{"type":"string"}},"required":["cmd"]}}},
	{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}},
	{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}
]}`

func TestCallerToolsFromBody(t *testing.T) {
	if ct := CallerToolsFromBody(mustParse(t, `{"model":"m"}`)); ct != nil {
		t.Fatalf("no tools: got %+v, want nil", ct)
	}
	if ct := CallerToolsFromBody(mustParse(t, `{"tools":[]}`)); ct != nil {
		t.Fatalf("empty tools: got %+v, want nil", ct)
	}
	ct := CallerToolsFromBody(mustParse(t, callerBody))
	if ct == nil || !ct.Any() || !ct.Has("bash") || ct.Has("shell") {
		t.Fatalf("unexpected caller tools: %+v", ct)
	}
	if got := ct.Names(); strings.Join(got, ",") != "bash,read_file,edit" {
		t.Fatalf("names = %v", got)
	}
	// injected shell bridges onto bash with renamed fields
	call := ct.Bridge("shell")(`{"command":"ls -la","workdir":"/tmp"}`, "call_1")
	if call == nil || call.Name != "bash" || call.Arguments != `{"cmd":"ls -la","cwd":"/tmp"}` {
		t.Fatalf("shell bridge = %+v", call)
	}
	// injected read bridges onto read_file
	call = ct.Bridge("read")(`{"path":"/etc/hosts","offset":2}`, "call_2")
	if call == nil || call.Name != "read_file" || call.Arguments != `{"file_path":"/etc/hosts"}` {
		t.Fatalf("read bridge = %+v", call)
	}
	// apply_edit alias and mcp alias keep arguments verbatim
	call = ct.Bridge("apply_edit")(`{"path":"x"}`, "call_3")
	if call == nil || call.Name != "edit" || call.Arguments != `{"path":"x"}` {
		t.Fatalf("edit bridge = %+v", call)
	}
	alias, _ := McpAlias("read_file")
	call = ct.Bridge(alias)(``, "call_4")
	if call == nil || call.Name != "read_file" || call.Arguments != `{}` {
		t.Fatalf("mcp bridge = %+v", call)
	}
	if ct.Bridge("bash") != nil || ct.Bridge("unknown_tool") != nil {
		t.Fatal("declared/unknown names must not bridge")
	}
	// own-args rename: gate advertises filePath, caller wants file_path
	if !ct.RenameOwnArgs("read_file") {
		t.Fatal("read_file should need own-args rename")
	}
	call = ct.OwnArgs("read_file", `{"filePath":"/x","limit":5}`)
	if call == nil || call.Arguments != `{"limit":5,"file_path":"/x"}` {
		t.Fatalf("own args = %+v", call)
	}
}

func TestAnthropicTextAndToolStream(t *testing.T) {
	ct := CallerToolsFromBody(mustParse(t, callerBody))
	enc := NewAnthropicEncoder("model-x", ct)
	var frames []string
	frames = append(frames, enc.Start()...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"chatcmpl-1","choices":[{"delta":{"reasoning_content":"thinking…"},"finish_reason":null}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"chatcmpl-1","choices":[{"delta":{"content":"Hello"},"finish_reason":null}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"chatcmpl-1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"bash","arguments":"{\"cmd\":"}}]},"finish_reason":null}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"chatcmpl-1","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":"tool_calls"}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))...)
	frames = append(frames, enc.Finish()...)
	if again := enc.Finish(); again != nil {
		t.Fatalf("second Finish = %v, want nil", again)
	}

	events := frameEvents(t, frames)
	want := "message_start," +
		"content_block_start,content_block_delta," + // thinking
		"content_block_stop,content_block_start,content_block_delta," + // text
		"content_block_stop,content_block_start,content_block_delta,content_block_delta," + // tool
		"content_block_stop,message_delta,message_stop"
	if got := joinTypes(events); got != want {
		t.Fatalf("event sequence:\n got %s\nwant %s", got, want)
	}
	if model := strOr(get(get(events[0].Data, "message"), "model"), ""); model != "model-x" {
		t.Fatalf("message_start model = %q", model)
	}
	// tool block carries id/name; partial_json deltas concatenate
	toolStart := get(events[7].Data, "content_block")
	if strOr(get(toolStart, "name"), "") != "bash" || strOr(get(toolStart, "id"), "") != "call_9" {
		t.Fatalf("tool block = %s", jsStringify(toolStart))
	}
	args := strOr(get(get(events[8].Data, "delta"), "partial_json"), "") +
		strOr(get(get(events[9].Data, "delta"), "partial_json"), "")
	if args != `{"cmd":"ls"}` {
		t.Fatalf("tool args = %q", args)
	}
	delta := events[len(events)-2].Data
	if stop := strOr(get(get(delta, "delta"), "stop_reason"), ""); stop != "tool_use" {
		t.Fatalf("stop_reason = %q", stop)
	}
	if in, out, ok := enc.Usage(); !ok || in != 10 || out != 5 {
		t.Fatalf("usage = %d,%d,%v", in, out, ok)
	}
	if enc.FinishReason() != "tool_use" {
		t.Fatalf("finish reason = %q", enc.FinishReason())
	}
}

func TestAnthropicBridgedToolStream(t *testing.T) {
	ct := CallerToolsFromBody(mustParse(t, callerBody))
	enc := NewAnthropicEncoder("m", ct)
	var frames []string
	// injected "shell" is not declared: held back until Finish, then
	// bridged onto bash with renamed argument fields
	frames = append(frames, enc.Push(mustParse(t, `{"id":"c1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"shell","arguments":"{\"command\":\"pwd\","}}]}}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"id":"c1","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"workdir\":\"/tmp\"}"}}]},"finish_reason":"tool_calls"}]}`))...)
	for _, e := range frameEvents(t, frames) {
		if e.Type == "content_block_start" {
			t.Fatalf("held-back tool leaked before Finish: %s", jsStringify(e.Data))
		}
	}
	frames = append(frames, enc.Finish()...)
	events := frameEvents(t, frames)
	var toolName, partial string
	for _, e := range events {
		if e.Type == "content_block_start" {
			toolName = strOr(get(get(e.Data, "content_block"), "name"), "")
		}
		if e.Type == "content_block_delta" {
			partial += strOr(get(get(e.Data, "delta"), "partial_json"), "")
		}
	}
	if toolName != "bash" || partial != `{"cmd":"pwd","cwd":"/tmp"}` {
		t.Fatalf("bridged tool = %q %q", toolName, partial)
	}
	if enc.FinishReason() != "tool_use" {
		t.Fatalf("finish reason = %q", enc.FinishReason())
	}
}

func TestAnthropicReasoningOnlyFold(t *testing.T) {
	enc := NewAnthropicEncoder("m", nil)
	var frames []string
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"reasoning":"only thought"},"finish_reason":"stop"}]}`))...)
	frames = append(frames, enc.Finish()...)
	events := frameEvents(t, frames)
	textDeltas := []string{}
	for _, e := range events {
		if e.Type == "content_block_delta" && strOr(get(get(e.Data, "delta"), "type"), "") == "text_delta" {
			textDeltas = append(textDeltas, strOr(get(get(e.Data, "delta"), "text"), ""))
		}
	}
	if len(textDeltas) != 1 || textDeltas[0] != "only thought" {
		t.Fatalf("folded text deltas = %v", textDeltas)
	}
	if enc.FinishReason() != "end_turn" {
		t.Fatalf("finish reason = %q", enc.FinishReason())
	}
}

func TestResponsesTextStream(t *testing.T) {
	enc := NewResponsesEncoder("model-y", nil)
	var frames []string
	frames = append(frames, enc.Start()...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"reasoning_content":"hmm "}}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"content":"Hel"}}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))...)
	frames = append(frames, enc.Finish()...)

	events := frameEvents(t, frames)
	want := "response.created,response.in_progress," +
		"response.output_item.added,response.reasoning_summary_part.added,response.reasoning_summary_text.delta," +
		"response.reasoning_summary_text.done,response.reasoning_summary_part.done,response.output_item.done," +
		"response.output_item.added,response.content_part.added,response.output_text.delta,response.output_text.delta," +
		"response.output_text.done,response.content_part.done,response.output_item.done," +
		"response.completed"
	if got := joinTypes(events); got != want {
		t.Fatalf("event sequence:\n got %s\nwant %s", got, want)
	}
	completed := get(events[len(events)-1].Data, "response")
	if strOr(get(completed, "model"), "") != "model-y" || strOr(get(completed, "status"), "") != "completed" {
		t.Fatalf("completed = %s", jsStringify(completed))
	}
	output := get(completed, "output").Items()
	if len(output) != 2 || strOr(get(output[0], "type"), "") != "reasoning" || strOr(get(output[1], "type"), "") != "message" {
		t.Fatalf("output = %s", jsStringify(get(completed, "output")))
	}
	text := strOr(get(get(output[1], "content").Items()[0], "text"), "")
	if text != "Hello" {
		t.Fatalf("message text = %q", text)
	}
	usage := get(completed, "usage")
	if intNum(get(usage, "input_tokens")) != 7 || intNum(get(usage, "output_tokens")) != 3 || intNum(get(usage, "total_tokens")) != 10 {
		t.Fatalf("usage = %s", jsStringify(usage))
	}
	if in, out, ok := enc.Usage(); !ok || in != 7 || out != 3 {
		t.Fatalf("encoder usage = %d,%d,%v", in, out, ok)
	}
	if enc.FinishReason() != "stop" {
		t.Fatalf("finish reason = %q", enc.FinishReason())
	}
	// every frame's event: line matches its payload type
	for i, f := range frames {
		if !strings.HasPrefix(f, "event: "+events[i].Type+"\n") {
			t.Fatalf("frame %d event line mismatch: %q", i, f)
		}
	}
}

func TestDecoderRoundtrip(t *testing.T) {
	ct := CallerToolsFromBody(mustParse(t, callerBody))
	enc := NewResponsesEncoder("model-z", ct)
	var frames []string
	frames = append(frames, enc.Start()...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"content":"Working"}}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_5","function":{"name":"bash","arguments":"{\"cmd\":"}}]}}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":"tool_calls"}]}`))...)
	frames = append(frames, enc.Push(mustParse(t, `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":4}}`))...)
	frames = append(frames, enc.Finish()...)

	dec := NewChatStreamDecoder("model-z")
	var chunks []jsonv.Value
	for _, f := range frames {
		chunks = append(chunks, dec.Push(f)...)
	}
	if rest := dec.Finish(); rest != nil {
		t.Fatalf("decoder Finish after completed = %v, want nil", rest)
	}
	var content, args, toolName, finish string
	var usage jsonv.Value
	roleSeen := false
	for _, c := range chunks {
		if strOr(get(c, "object"), "") != "chat.completion.chunk" || strOr(get(c, "model"), "") != "model-z" {
			t.Fatalf("bad chunk %s", jsStringify(c))
		}
		choice := get(c, "choices").Items()[0]
		delta := get(choice, "delta")
		if strOr(get(delta, "role"), "") == "assistant" {
			roleSeen = true
		}
		content += strOr(get(delta, "content"), "")
		if tcs := get(delta, "tool_calls"); isArr(tcs) {
			for _, tc := range tcs.Items() {
				if n := strOr(get(get(tc, "function"), "name"), ""); n != "" {
					toolName = n
				}
				args += strOr(get(get(tc, "function"), "arguments"), "")
			}
		}
		if fr := strOr(get(choice, "finish_reason"), ""); fr != "" {
			finish = fr
		}
		if truthy(get(c, "usage")) {
			usage = get(c, "usage")
		}
	}
	if !roleSeen || content != "Working" || toolName != "bash" || args != `{"cmd":"ls"}` || finish != "tool_calls" {
		t.Fatalf("roundtrip: role=%v content=%q tool=%q args=%q finish=%q", roleSeen, content, toolName, args, finish)
	}
	if intNum(get(usage, "prompt_tokens")) != 11 || intNum(get(usage, "completion_tokens")) != 4 || intNum(get(usage, "total_tokens")) != 15 {
		t.Fatalf("usage = %s", jsStringify(usage))
	}
}

func TestDecoderWholeArgsAndIncomplete(t *testing.T) {
	dec := NewChatStreamDecoder("m")
	var chunks []jsonv.Value
	// arguments arrive whole on output_item.done, no deltas
	chunks = append(chunks, dec.Push("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":2,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"\"}}\n\n")...)
	chunks = append(chunks, dec.Push("data: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"type\":\"function_call\",\"arguments\":\"{\\\"cmd\\\":\\\"pwd\\\"}\"}}\n\n")...)
	chunks = append(chunks, dec.Push("data: [DONE]\n\n")...)
	chunks = append(chunks, dec.Push("data: {not json}\n\n")...)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	tc := get(get(get(chunks[1], "choices").Items()[0], "delta"), "tool_calls").Items()[0]
	if intNum(get(tc, "index")) != 0 {
		t.Fatalf("tool index = %s, want 0 (output_index 2 renumbered)", jsStringify(tc))
	}
	if got := strOr(get(get(tc, "function"), "arguments"), ""); got != `{"cmd":"pwd"}` {
		t.Fatalf("whole args = %q", got)
	}
	// upstream hangs up: Finish closes with tool_calls
	rest := dec.Finish()
	if len(rest) != 1 || strOr(get(get(rest[0], "choices").Items()[0], "finish_reason"), "") != "tool_calls" {
		t.Fatalf("finish chunks = %v", rest)
	}

	dec2 := NewChatStreamDecoder("m")
	out := dec2.Push(`{"type":"response.incomplete","response":{"usage":{"input_tokens":1,"output_tokens":2,"input_tokens_details":{"cached_tokens":1}}}}`)
	if len(out) != 1 {
		t.Fatalf("incomplete chunks = %d", len(out))
	}
	if fr := strOr(get(get(out[0], "choices").Items()[0], "finish_reason"), ""); fr != "length" {
		t.Fatalf("incomplete finish = %q", fr)
	}
	if cached := get(get(out[0], "usage"), "prompt_tokens_details"); intNum(get(cached, "cached_tokens")) != 1 {
		t.Fatalf("cached usage = %s", jsStringify(get(out[0], "usage")))
	}
}

// dripReader returns at most n bytes per Read, splitting frames and
// CRLF terminators across read boundaries.
type dripReader struct {
	data []byte
	n    int
}

func (r *dripReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(r.n, len(r.data), len(p))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func TestReadSSESplitFrames(t *testing.T) {
	input := "event: a\r\ndata: {\"x\":1}\r\n\r\n" +
		": comment\ndata: [DONE]\n\n" +
		"data: {\"y\":2}\r\n\n" + // mixed terminator
		"data: {\"partial\":true}" // final partial frame, no terminator
	var frames []string
	err := ReadSSE(&dripReader{data: []byte(input), n: 1}, func(frame string) error {
		frames = append(frames, frame)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"event: a\ndata: {\"x\":1}\n\n",
		": comment\ndata: [DONE]\n\n",
		"data: {\"y\":2}\n\n",
		"data: {\"partial\":true}",
	}
	if len(frames) != len(want) {
		t.Fatalf("frames = %q", frames)
	}
	for i := range want {
		if frames[i] != want[i] {
			t.Fatalf("frame %d = %q, want %q", i, frames[i], want[i])
		}
	}
	if data, ok := FrameData(frames[0]); !ok || data != `{"x":1}` {
		t.Fatalf("FrameData = %q,%v", data, ok)
	}
	if data, ok := FrameData(frames[1]); !ok || data != "[DONE]" {
		t.Fatalf("FrameData done = %q,%v", data, ok)
	}
	// callback error stops the read
	stop := errors.New("stop")
	calls := 0
	err = ReadSSE(strings.NewReader("data: 1\n\ndata: 2\n\n"), func(string) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("err = %v calls = %d", err, calls)
	}
	// empty stream: no frames, no error
	frames = nil
	if err := ReadSSE(strings.NewReader(""), func(f string) error { frames = append(frames, f); return nil }); err != nil || len(frames) != 0 {
		t.Fatalf("empty: err=%v frames=%q", err, frames)
	}
}

func TestParseResponsesTurn(t *testing.T) {
	body := mustParse(t, `{
		"model":"gpt-x","instructions":"be brief","stream":true,
		"max_output_tokens":512,"reasoning":{"effort":"high"},
		"tools":[{"type":"function","name":"bash","description":"run","parameters":{"type":"object"}},
		         {"type":"web_search"}],
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"data:image/png;base64,AA"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"planned"}]},
			{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"cmd\":\"ls\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"file.txt"},
			{"role":"assistant","content":[{"type":"output_text","text":"done"}]}
		]}`)
	parsed, err := ParseResponsesTurn(body)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := get(parsed, "ok").AsBool(); !ok {
		t.Fatalf("parse failed: %s", jsStringify(parsed))
	}
	value := get(parsed, "value")
	if strOr(get(value, "model"), "") != "gpt-x" || strOr(get(value, "system"), "") != "be brief" {
		t.Fatalf("value = %s", jsStringify(value))
	}
	if intNum(get(value, "maxTokens")) != 512 || strOr(get(value, "reasoningEffort"), "") != "high" {
		t.Fatalf("value = %s", jsStringify(value))
	}
	if stream, _ := get(value, "stream").AsBool(); !stream {
		t.Fatal("stream should be true")
	}
	tools := get(value, "tools").Items()
	if len(tools) != 1 || strOr(get(tools[0], "name"), "") != "bash" {
		t.Fatalf("tools = %s", jsStringify(get(value, "tools")))
	}
	messages := get(value, "messages").Items()
	if len(messages) != 4 {
		t.Fatalf("messages = %s", jsStringify(get(value, "messages")))
	}
	// user content keeps image block
	blocks := get(messages[0], "content").Items()
	if len(blocks) != 2 || strOr(get(blocks[1], "type"), "") != "image_url" {
		t.Fatalf("user blocks = %s", jsStringify(get(messages[0], "content")))
	}
	// reasoning attaches as thinking to the assistant tool-call message
	if strOr(get(messages[1], "thinking"), "") != "planned" {
		t.Fatalf("thinking = %s", jsStringify(messages[1]))
	}
	call := get(messages[1], "toolCalls").Items()[0]
	if strOr(get(call, "id"), "") != "call_1" || strOr(get(call, "arguments"), "") != `{"cmd":"ls"}` {
		t.Fatalf("call = %s", jsStringify(call))
	}
	if strOr(get(messages[2], "role"), "") != "tool" || strOr(get(messages[2], "toolCallId"), "") != "call_1" ||
		strOr(get(messages[2], "content"), "") != "file.txt" {
		t.Fatalf("tool message = %s", jsStringify(messages[2]))
	}
	if strOr(get(messages[3], "content"), "") != "done" {
		t.Fatalf("assistant message = %s", jsStringify(messages[3]))
	}

	// string input shorthand
	parsed, _ = ParseResponsesTurn(mustParse(t, `{"model":"m","input":"hello"}`))
	msgs := get(get(parsed, "value"), "messages").Items()
	if len(msgs) != 1 || strOr(get(msgs[0], "content"), "") != "hello" {
		t.Fatalf("string input = %s", jsStringify(parsed))
	}
	// errors mirror TS messages
	for body, want := range map[string]string{
		`{"input":"x"}`:                         "missing required field: model",
		`{"model":"m"}`:                         "missing required field: input",
		`{"model":"m","input":[42]}`:            "unsupported responses input item",
		`{"model":"m","input":[{"content":1}]}`: "responses input item missing role",
		`"nope"`:                                "request body must be a JSON object",
	} {
		parsed, _ := ParseResponsesTurn(mustParse(t, body))
		if ok, _ := get(parsed, "ok").AsBool(); ok || strOr(get(parsed, "error"), "") != want {
			t.Fatalf("body %s: got %s, want error %q", body, jsStringify(parsed), want)
		}
	}
}

func TestToChatResponse(t *testing.T) {
	resp := mustParse(t, `{"id":"resp_1","created_at":1700000000,"status":"completed",
		"output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]},
		          {"type":"function_call","call_id":"call_1","name":"bash","arguments":"{}"}],
		"usage":{"input_tokens":3,"output_tokens":2}}`)
	chat, err := ToChatResponse(resp, "model-q")
	if err != nil {
		t.Fatal(err)
	}
	if strOr(get(chat, "model"), "") != "model-q" || strOr(get(chat, "object"), "") != "chat.completion" {
		t.Fatalf("chat = %s", jsStringify(chat))
	}
	choice := get(chat, "choices").Items()[0]
	if strOr(get(choice, "finish_reason"), "") != "tool_calls" {
		t.Fatalf("finish = %s", jsStringify(choice))
	}
	message := get(choice, "message")
	if strOr(get(message, "content"), "") != "hi" || len(get(message, "tool_calls").Items()) != 1 {
		t.Fatalf("message = %s", jsStringify(message))
	}
}
