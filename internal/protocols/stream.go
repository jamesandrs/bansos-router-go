package protocols

// Stream encoders/decoders and the remaining stateful protocol pieces,
// ported from src/protocols/{anthropic,responses,responses-upstream,
// stream,tool-bridge}.ts in jamesandrs/bansos-router. The pure
// request/response translators live in protocols.go; this file adds:
//
//   - CallerTools / CallerToolsFromBody (tool-bridge callerToolsFromBody)
//   - AnthropicEncoder (AnthropicStreamEncoder): chat chunks -> Anthropic SSE
//   - ResponsesEncoder (ResponsesStreamEncoder): chat chunks -> Responses SSE
//   - ParseResponsesTurn (parseResponsesTurn): responses request -> turn
//   - ToChatResponse (toChatResponse, non-streaming JSON half)
//   - ChatStreamDecoder (responsesToChatStream): responses SSE -> chat chunks
//   - ReadSSE (createSseFrameSplitter over an io.Reader)
//
// Contract adaptations from the TS classes: the model is fixed at
// construction (TS passes it to push/open), Start emits the opening
// frames explicitly (Push/Finish auto-start if Start was skipped, so
// either driving style yields the same stream), Finish is idempotent
// and terminal (TS close() would re-emit if called twice; the server
// guards that, here the encoder does), and CallerToolsFromBody returns
// nil when the body declares no tools (TS always returns an object;
// a nil *CallerTools means "no filtering", matching TS's undefined).

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

// ---------- shared helpers ----------

func nowMilli() int64 { return time.Now().UnixMilli() }

// Date.now().toString(36)
func nowBase36() string { return strconv.FormatInt(nowMilli(), 36) }

func intNum(v V) int { return int(numVal(v)) }

// firstChoice returns chunk.choices[0] when present and truthy (TS:
// const choice = chunk?.choices?.[0]; if (!choice) return).
func firstChoice(chunk V) (V, bool) {
	choices := get(chunk, "choices")
	if !isArr(choices) || len(choices.Items()) == 0 {
		return undef(), false
	}
	choice := choices.Items()[0]
	if !truthy(choice) {
		return undef(), false
	}
	return choice, true
}

func choiceDelta(choice V) V { return coalesce(get(choice, "delta"), obj()) }

// applyUsage folds chunk.usage {prompt_tokens, completion_tokens} into
// the running totals, TS-style: only numeric fields overwrite.
func applyUsage(chunk V, input, output *int, saw *bool) {
	usage := get(chunk, "usage")
	if !truthy(usage) {
		return
	}
	if isNum(get(usage, "prompt_tokens")) {
		*input = intNum(get(usage, "prompt_tokens"))
		*saw = true
	}
	if isNum(get(usage, "completion_tokens")) {
		*output = intNum(get(usage, "completion_tokens"))
		*saw = true
	}
}

func sseEventFrame(event string, data V) string {
	s, _ := SseEvent(event, data)
	return s
}

func responsesEventFrame(type_ string, data V) string {
	s, _ := RenderResponsesEvent(type_, data)
	return s
}

// ---------- caller tools (tool-bridge) ----------

// TranslatedCall is a tool call rewritten onto a caller-declared tool.
type TranslatedCall struct {
	Name      string
	Arguments string // JSON-encoded arguments
}

// Translator rewrites raw JSON arguments for an undeclared (injected)
// tool name onto a caller tool; nil result means "cannot translate".
type Translator func(args string, callID string) *TranslatedCall

var (
	shellToolNames = []string{"bash", "shell", "exec_command", "run_command", "execute_command", "run_shell_command", "run_terminal_cmd", "terminal", "exec", "sh"}
	readToolNames  = []string{"read", "read_file", "readfile", "view", "view_file", "open_file", "file_read", "read_text_file", "cat"}
)

const editAlias = "apply_edit"

var (
	commandKeys    = []string{"command", "cmd", "script", "commandLine", "command_line"}
	workdirKeys    = []string{"workdir", "cwd", "working_directory", "workingDirectory", "directory", "dir"}
	timeoutKeys    = []string{"timeout", "timeout_ms", "timeoutMs"}
	backgroundKeys = []string{"run_in_background", "background"}
	pathKeys       = []string{"path", "file_path", "filePath", "file", "filename", "target_file", "absolute_path"}
	offsetKeys     = []string{"offset", "start_line", "line_start"}
	limitKeys      = []string{"limit", "max_lines", "line_count"}
	intentKeys     = []string{"i", "intent", "description", "reason", "summary"}
)

// CallerTools is the caller's declared tool set plus the bridges that
// map injected read/shell/apply_edit/mcp-alias calls back onto it.
// The zero value is a valid empty set (every tool counts as injected);
// CallerToolsFromBody returns nil instead when nothing is declared.
type CallerTools struct {
	specs       []spec
	names       map[string]bool
	shellTarget *spec
	readTarget  *spec
	editTarget  *spec
}

// CallerToolsFromBody builds CallerTools from a chat/responses/anthropic
// body (tools in any of the three shapes), or nil if it declares none.
func CallerToolsFromBody(body jsonv.Value) *CallerTools {
	specs := toolSpecs(body)
	if len(specs) == 0 {
		return nil
	}
	ct := &CallerTools{specs: specs, names: map[string]bool{}}
	for _, s := range specs {
		ct.names[s.name] = true
	}
	ct.shellTarget = findTool(specs, shellToolNames, commandKeys)
	ct.readTarget = findTool(specs, readToolNames, pathKeys)
	for i, s := range specs {
		if strings.ToLower(jsTrim(s.name)) == "edit" {
			ct.editTarget = &specs[i]
			break
		}
	}
	return ct
}

// Has reports whether name is a caller-declared tool.
func (c *CallerTools) Has(name string) bool {
	return c != nil && c.names[name]
}

// Any reports whether the caller declared any tools at all.
func (c *CallerTools) Any() bool {
	return c != nil && len(c.specs) > 0
}

// Names returns the declared tool names in declaration order.
func (c *CallerTools) Names() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.specs))
	for _, s := range c.specs {
		out = append(out, s.name)
	}
	return out
}

func (c *CallerTools) findSpec(name string) *spec {
	if c == nil {
		return nil
	}
	for i, s := range c.specs {
		if s.name == name {
			return &c.specs[i]
		}
	}
	return nil
}

// Bridge returns a translator for an injected tool name (shell, read,
// apply_edit, or an mcp__bansos__ alias of a declared tool), or nil
// when the name is declared already or cannot be bridged.
func (c *CallerTools) Bridge(name string) Translator {
	if c == nil || c.names[name] {
		return nil
	}
	if origin, _ := McpAliasOrigin(name); origin != nil {
		target := c.findSpec(*origin)
		if target == nil {
			return nil
		}
		return func(raw string, _ string) *TranslatedCall {
			if raw == "" {
				raw = "{}"
			}
			return &TranslatedCall{Name: target.name, Arguments: raw}
		}
	}
	if name == editAlias && c.editTarget != nil {
		target := c.editTarget
		return func(raw string, _ string) *TranslatedCall {
			if raw == "" {
				raw = "{}"
			}
			return &TranslatedCall{Name: target.name, Arguments: raw}
		}
	}
	if name == "shell" && c.shellTarget != nil {
		target := *c.shellTarget
		return func(raw string, _ string) *TranslatedCall {
			args, ok := parseArgs(raw)
			if !ok {
				return nil
			}
			return shellCall(target, args)
		}
	}
	if name == "read" && (c.readTarget != nil || c.shellTarget != nil) {
		readTarget, shellTarget := c.readTarget, c.shellTarget
		return func(raw string, _ string) *TranslatedCall {
			args, ok := parseArgs(raw)
			if !ok {
				return nil
			}
			if readTarget != nil {
				return readCall(*readTarget, args)
			}
			asShell, ok := readAsShell(args)
			if !ok {
				return nil
			}
			return shellCall(*shellTarget, asShell)
		}
	}
	return nil
}

// OwnArgs renames a declared read tool's arguments back to the caller's
// own path field name (the gate advertises it as filePath); nil when no
// rename is needed or possible.
func (c *CallerTools) OwnArgs(name string, argumentsJSON string) *TranslatedCall {
	target := c.findSpec(name)
	if target == nil {
		return nil
	}
	args, ok := parseArgs(argumentsJSON)
	if !ok || !isReadName(name) {
		return nil
	}
	aligned, ok := alignOwnReadArgs(*target, args)
	if !ok {
		return nil
	}
	return &TranslatedCall{Name: target.name, Arguments: jsStringify(aligned)}
}

// RenameOwnArgs reports whether a declared tool needs the OwnArgs
// rename, so a streaming caller buffers it instead of forwarding.
func (c *CallerTools) RenameOwnArgs(name string) bool {
	target := c.findSpec(name)
	if target == nil || !isReadName(name) {
		return false
	}
	pathKey, ok := pick(target.parameters, pathKeys)
	return ok && pathKey != "filePath" && pathKey != "path"
}

func isReadName(name string) bool {
	lower := strings.ToLower(jsTrim(name))
	for _, n := range readToolNames {
		if lower == n {
			return true
		}
	}
	return false
}

func fillIntent(schema V, out V, text string) V {
	required := get(schema, "required")
	if !isArr(required) {
		return out
	}
	props := coalesce(get(schema, "properties"), obj())
	for _, k := range intentKeys {
		listed := false
		for _, r := range required.Items() {
			if s, ok := r.AsString(); ok && s == k {
				listed = true
				break
			}
		}
		if listed && !has(out, k) && strOr(get(get(props, k), "type"), "") == "string" {
			out = out.With(k, str(text))
		}
	}
	return out
}

func requiredMet(schema V, out V) bool {
	required := get(schema, "required")
	if !isArr(required) {
		return true
	}
	for _, r := range required.Items() {
		k, ok := r.AsString()
		if !ok || !has(out, k) {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellCall maps injected-shell arguments {command, workdir, timeout,
// background} onto the caller's own shell tool schema.
func shellCall(target spec, args V) *TranslatedCall {
	command, ok := get(args, "command").AsString()
	cmdKey, hasKey := pick(target.parameters, commandKeys)
	if !ok || command == "" || !hasKey {
		return nil
	}
	out := obj()
	props := coalesce(get(target.parameters, "properties"), obj())
	if strOr(get(get(props, cmdKey), "type"), "") == "array" {
		out = out.With(cmdKey, arr(str("bash"), str("-lc"), str(command)))
	} else {
		out = out.With(cmdKey, str(command))
	}
	if wd, ok := pick(target.parameters, workdirKeys); ok {
		// TS reads args.workdir (the injected name), writes the caller's key
		if s, ok := get(args, "workdir").AsString(); ok {
			out = out.With(wd, str(s))
		}
	}
	if tk, ok := pick(target.parameters, timeoutKeys); ok {
		if isNum(get(args, "timeout")) && numVal(get(args, "timeout")) > 0 {
			out = out.With(tk, get(args, "timeout"))
		}
	}
	if bg, ok := pick(target.parameters, backgroundKeys); ok {
		if b, ok := get(args, "background").AsBool(); ok && b {
			out = out.With(bg, jsonv.Bool(true))
		}
	}
	intent := command
	if jsLen(command) > 60 {
		intent = jsSlice(command, 0, 57) + "..."
	}
	out = fillIntent(target.parameters, out, "Run "+intent)
	if !requiredMet(target.parameters, out) {
		return nil
	}
	return &TranslatedCall{Name: target.name, Arguments: jsStringify(out)}
}

// readCall maps injected-read arguments {path, offset, limit} onto the
// caller's own read tool schema.
func readCall(target spec, args V) *TranslatedCall {
	pathKey, hasKey := pick(target.parameters, pathKeys)
	path, ok := get(args, "path").AsString()
	if !ok || path == "" || !hasKey {
		return nil
	}
	out := obj(mem(pathKey, str(path)))
	if ok2, ok := pick(target.parameters, offsetKeys); ok && isNum(get(args, "offset")) {
		out = out.With(ok2, get(args, "offset"))
	}
	if lk, ok := pick(target.parameters, limitKeys); ok && isNum(get(args, "limit")) {
		out = out.With(lk, get(args, "limit"))
	}
	out = fillIntent(target.parameters, out, "Read "+path)
	if !requiredMet(target.parameters, out) {
		return nil
	}
	return &TranslatedCall{Name: target.name, Arguments: jsStringify(out)}
}

func readAsShell(args V) (V, bool) {
	path, ok := get(args, "path").AsString()
	if !ok || path == "" {
		return jsonv.Null(), false
	}
	offset := 1
	if isNum(get(args, "offset")) && numVal(get(args, "offset")) > 0 {
		offset = int(math.Floor(numVal(get(args, "offset"))))
	}
	limit := 2000
	if isNum(get(args, "limit")) && numVal(get(args, "limit")) > 0 {
		limit = int(math.Floor(numVal(get(args, "limit"))))
	}
	cmd := fmt.Sprintf("sed -n '%d,%dp' -- %s", offset, offset+limit-1, shellQuote(path))
	return obj(mem("command", str(cmd))), true
}

func alignOwnReadArgs(target spec, args V) (V, bool) {
	pathKey, ok := pick(target.parameters, pathKeys)
	if !ok || pathKey == "filePath" || pathKey == "path" {
		return jsonv.Null(), false
	}
	value := coalesce(get(args, "filePath"), get(args, "path"))
	s, ok := value.AsString()
	if !ok {
		return jsonv.Null(), false
	}
	out := args.With(pathKey, str(s))
	members := []jsonv.Member{}
	for _, m := range out.Members() {
		if m.Key != "filePath" && m.Key != "path" {
			members = append(members, m)
		}
	}
	return obj(members...), true
}

// ---------- Anthropic stream encoder ----------

type anthTool struct {
	dropped   bool
	id        V // raw tc.id, may be undefined
	name      string
	args      strings.Builder
	translate Translator
}

type anthBlock struct {
	kind      string // "thinking" | "text" | "tool"
	index     int
	toolIndex int
}

// AnthropicEncoder translates OpenAI chat stream chunks into Anthropic
// SSE events (message_start, content_block_*, message_delta/stop).
// Tool calls to tools the caller never declared are held back and, at
// Finish, bridged onto the caller's own tools when possible.
type AnthropicEncoder struct {
	model     string
	tools     *CallerTools
	started   bool
	finished  bool
	open      *anthBlock
	nextIndex int
	sawText   bool

	thinkingBuffer strings.Builder
	toolCalls      map[int]*anthTool
	toolOrder      []int

	inputTokens  int
	outputTokens int
	sawUsage     bool
	stopReason   string // mapped Anthropic stop_reason, "" until seen
	rawFinish    string
	finalStop    string
}

func NewAnthropicEncoder(model string, tools *CallerTools) *AnthropicEncoder {
	return &AnthropicEncoder{model: model, tools: tools, toolCalls: map[int]*anthTool{}}
}

// Start emits message_start. Push and Finish call it implicitly (using
// the first chunk's id) when it was not called explicitly.
func (e *AnthropicEncoder) Start() []string { return e.start(undef()) }

func (e *AnthropicEncoder) start(id V) []string {
	if e.started {
		return nil
	}
	e.started = true
	idStr := nowBase36()
	if s, ok := id.AsString(); ok && s != "" {
		idStr = s
	}
	return []string{sseEventFrame("message_start", obj(
		mem("type", str("message_start")),
		mem("message", obj(
			mem("id", str("msg_"+idStr)),
			mem("type", str("message")),
			mem("role", str("assistant")),
			mem("model", str(e.model)),
			mem("content", arr()),
			mem("stop_reason", jsonv.Null()),
			mem("stop_sequence", jsonv.Null()),
			mem("usage", obj(
				mem("input_tokens", jsonv.Int(int64(e.inputTokens))),
				mem("output_tokens", jsonv.Int(0)),
			)),
		)),
	))}
}

// Push translates one chat.completion.chunk into Anthropic SSE frames.
func (e *AnthropicEncoder) Push(chunk jsonv.Value) []string {
	if e.finished {
		return nil
	}
	out := e.start(get(chunk, "id"))
	applyUsage(chunk, &e.inputTokens, &e.outputTokens, &e.sawUsage)

	choice, ok := firstChoice(chunk)
	if !ok {
		return out
	}
	delta := choiceDelta(choice)

	reasoningText := ""
	if s, ok := get(delta, "reasoning").AsString(); ok && s != "" {
		reasoningText = s
	} else if s, ok := get(delta, "reasoning_content").AsString(); ok && s != "" {
		reasoningText = s
	}
	if reasoningText != "" {
		e.thinkingBuffer.WriteString(reasoningText)
		out = append(out, e.ensureOpen("thinking", obj(mem("type", str("thinking")), mem("thinking", str(""))))...)
		out = append(out, e.deltaFrame(obj(mem("type", str("thinking_delta")), mem("thinking", str(reasoningText)))))
	}

	if s, ok := get(delta, "content").AsString(); ok && s != "" {
		e.sawText = true
		out = append(out, e.ensureOpen("text", obj(mem("type", str("text")), mem("text", str(""))))...)
		out = append(out, e.deltaFrame(obj(mem("type", str("text_delta")), mem("text", str(s)))))
	}

	if tcs := get(delta, "tool_calls"); isArr(tcs) {
		for _, tc := range tcs.Items() {
			ti := 0
			if isNum(get(tc, "index")) {
				ti = intNum(get(tc, "index"))
			}
			tool, exists := e.toolCalls[ti]
			if !exists {
				name, ok := get(get(tc, "function"), "name").AsString()
				if !ok {
					continue
				}
				dropped := e.tools != nil && !e.tools.Has(name)
				tool = &anthTool{dropped: dropped, id: get(tc, "id"), name: name}
				if dropped {
					tool.translate = e.tools.Bridge(name)
				}
				e.toolCalls[ti] = tool
				e.toolOrder = append(e.toolOrder, ti)
				if !dropped {
					out = append(out, e.closeOpen()...)
					e.open = &anthBlock{kind: "tool", index: e.nextIndex, toolIndex: ti}
					e.nextIndex++
					out = append(out, sseEventFrame("content_block_start", obj(
						mem("type", str("content_block_start")),
						mem("index", jsonv.Int(int64(e.open.index))),
						mem("content_block", obj(
							mem("type", str("tool_use")),
							mem("id", toolIDOr(tool.id, ti)),
							mem("name", str(name)),
							mem("input", obj()),
						)),
					)))
				}
			}
			args, argsOK := get(get(tc, "function"), "arguments").AsString()
			// TS only accumulates args for translatable held-back calls;
			// an untranslatable dropped call falls back to "{}" at close.
			if tool.translate != nil && argsOK {
				tool.args.WriteString(args)
			}
			if tool.dropped || !argsOK || args == "" {
				continue
			}
			if e.open != nil && e.open.kind == "tool" && e.open.toolIndex == ti {
				out = append(out, e.deltaFrame(obj(mem("type", str("input_json_delta")), mem("partial_json", str(args)))))
			}
		}
	}

	if truthy(get(choice, "finish_reason")) {
		e.rawFinish = strOr(get(choice, "finish_reason"), "")
		e.stopReason = mapStop(e.rawFinish)
	}
	return out
}

// Finish flushes held-back bridged tool calls and emits message_delta
// + message_stop. Idempotent; later calls return nil.
func (e *AnthropicEncoder) Finish() []string {
	if e.finished {
		return nil
	}
	e.finished = true
	out := e.start(undef())
	bridged := false
	for _, ti := range e.toolOrder {
		tool := e.toolCalls[ti]
		if !tool.dropped {
			continue
		}
		id := toolIDOr(tool.id, ti)
		var call *TranslatedCall
		if tool.translate != nil {
			call = tool.translate(tool.args.String(), strOr(id, ""))
		}
		if call == nil && e.tools.Any() {
			args := tool.args.String()
			if args == "" {
				args = "{}"
			}
			call = &TranslatedCall{Name: tool.name, Arguments: args}
		}
		if call == nil {
			continue
		}
		tool.dropped = false
		bridged = true
		out = append(out, e.closeOpen()...)
		e.open = &anthBlock{kind: "tool", index: e.nextIndex, toolIndex: ti}
		e.nextIndex++
		out = append(out, sseEventFrame("content_block_start", obj(
			mem("type", str("content_block_start")),
			mem("index", jsonv.Int(int64(e.open.index))),
			mem("content_block", obj(
				mem("type", str("tool_use")),
				mem("id", id),
				mem("name", str(call.Name)),
				mem("input", obj()),
			)),
		)))
		out = append(out, e.deltaFrame(obj(mem("type", str("input_json_delta")), mem("partial_json", str(call.Arguments)))))
	}
	if bridged {
		e.stopReason = "tool_use"
	}
	visibleTools := false
	for _, tool := range e.toolCalls {
		if !tool.dropped {
			visibleTools = true
			break
		}
	}
	// reasoning-only reply: fold the thinking text into a text block too
	if !e.sawText && len(e.toolCalls) == 0 && e.thinkingBuffer.Len() > 0 {
		out = append(out, e.ensureOpen("text", obj(mem("type", str("text")), mem("text", str(""))))...)
		out = append(out, e.deltaFrame(obj(mem("type", str("text_delta")), mem("text", str(e.thinkingBuffer.String())))))
	}
	out = append(out, e.closeOpen()...)
	stopReason := e.stopReason
	if stopReason == "" {
		stopReason = "end_turn"
	}
	if stopReason == "tool_use" && !visibleTools {
		stopReason = "end_turn"
	}
	e.finalStop = stopReason
	out = append(out, sseEventFrame("message_delta", obj(
		mem("type", str("message_delta")),
		mem("delta", obj(mem("stop_reason", str(stopReason)), mem("stop_sequence", jsonv.Null()))),
		mem("usage", obj(
			mem("input_tokens", jsonv.Int(int64(e.inputTokens))),
			mem("output_tokens", jsonv.Int(int64(e.outputTokens))),
		)),
	)))
	out = append(out, sseEventFrame("message_stop", obj(mem("type", str("message_stop")))))
	return out
}

// Fail emits an Anthropic error event (TS fail()).
func (e *AnthropicEncoder) Fail(message string) []string {
	if e.finished {
		return nil
	}
	e.finished = true
	errType := "api_error"
	if regexp.MustCompile(`(?i)overload|busy|capacity`).MatchString(message) {
		errType = "overloaded_error"
	}
	out := e.start(undef())
	return append(out, sseEventFrame("error", obj(
		mem("type", str("error")),
		mem("error", obj(mem("type", str(errType)), mem("message", str(message)))),
	)))
}

// Usage returns the last usage counts seen on the stream; ok is false
// until a chunk carried numeric usage.
func (e *AnthropicEncoder) Usage() (input, output int, ok bool) {
	return e.inputTokens, e.outputTokens, e.sawUsage
}

// FinishReason returns the Anthropic stop_reason ("end_turn",
// "max_tokens", "tool_use"): the final value after Finish, the mapped
// value seen so far before it, or "" if none arrived yet.
func (e *AnthropicEncoder) FinishReason() string {
	if e.finalStop != "" {
		return e.finalStop
	}
	return e.stopReason
}

func toolIDOr(id V, toolIndex int) V {
	if truthy(id) {
		return id
	}
	return str(fmt.Sprintf("toolu_%d_%s", toolIndex, nowBase36()))
}

func (e *AnthropicEncoder) ensureOpen(kind string, block V) []string {
	if e.open != nil && e.open.kind == kind {
		return nil
	}
	out := e.closeOpen()
	e.open = &anthBlock{kind: kind, index: e.nextIndex}
	e.nextIndex++
	return append(out, sseEventFrame("content_block_start", obj(
		mem("type", str("content_block_start")),
		mem("index", jsonv.Int(int64(e.open.index))),
		mem("content_block", block),
	)))
}

func (e *AnthropicEncoder) closeOpen() []string {
	if e.open == nil {
		return nil
	}
	index := e.open.index
	e.open = nil
	return []string{sseEventFrame("content_block_stop", obj(
		mem("type", str("content_block_stop")),
		mem("index", jsonv.Int(int64(index))),
	))}
}

func (e *AnthropicEncoder) deltaFrame(delta V) string {
	return sseEventFrame("content_block_delta", obj(
		mem("type", str("content_block_delta")),
		mem("index", jsonv.Int(int64(e.open.index))),
		mem("delta", delta),
	))
}

// ---------- Responses stream encoder ----------

type respStreamCall struct {
	itemID      string
	callID      string
	name        string
	args        strings.Builder
	outputIndex int
	dropped     bool
	translate   Translator
	bridged     bool
}

type respStreamItem struct {
	outputIndex int
	item        V
}

type respTextItem struct {
	id          string
	outputIndex int
	text        strings.Builder
	closed      bool
}

// ResponsesEncoder translates OpenAI chat stream chunks into Responses
// SSE events (response.created/in_progress, output_item/content_part
// lifecycle, reasoning summary, function_call arguments, completed).
// Undeclared tool calls are held back and bridged at Finish, as in
// AnthropicEncoder.
type ResponsesEncoder struct {
	model      string
	tools      *CallerTools
	started    bool
	finished   bool
	responseID string
	nextIndex  int

	message   *respTextItem
	reasoning *respTextItem
	calls     map[int]*respStreamCall
	callOrder []int
	items     []respStreamItem

	inputTokens  int
	outputTokens int
	sawUsage     bool
	rawFinish    string
}

func NewResponsesEncoder(model string, tools *CallerTools) *ResponsesEncoder {
	respSeq++
	return &ResponsesEncoder{
		model:      model,
		tools:      tools,
		responseID: fmt.Sprintf("resp_%s%s", nowBase36(), strconv.FormatInt(int64(respSeq), 36)),
		calls:      map[int]*respStreamCall{},
	}
}

// Start emits response.created + response.in_progress. Push and Finish
// call it implicitly when it was not called explicitly.
func (e *ResponsesEncoder) Start() []string { return e.open(e.model) }

func (e *ResponsesEncoder) open(model string) []string {
	if e.started {
		return nil
	}
	e.started = true
	created := obj(mem("response", obj(
		mem("id", str(e.responseID)),
		mem("object", str("response")),
		mem("created_at", jsonv.Int(nowMilli()/1000)),
		mem("status", str("in_progress")),
		mem("model", str(model)),
		mem("output", arr()),
		mem("usage", jsonv.Null()),
	)))
	return []string{
		responsesEventFrame("response.created", created),
		responsesEventFrame("response.in_progress", created),
	}
}

// Push translates one chat.completion.chunk into Responses SSE frames.
func (e *ResponsesEncoder) Push(chunk jsonv.Value) []string {
	if e.finished {
		return nil
	}
	out := e.open(e.model)
	applyUsage(chunk, &e.inputTokens, &e.outputTokens, &e.sawUsage)

	choice, ok := firstChoice(chunk)
	if !ok {
		return out
	}
	delta := choiceDelta(choice)
	if s, ok := get(choice, "finish_reason").AsString(); ok && s != "" {
		e.rawFinish = s
	}

	reasoningDelta := strOr(get(delta, "reasoning"), "") + strOr(get(delta, "reasoning_content"), "")
	if reasoningDelta != "" {
		if e.reasoning != nil && e.reasoning.closed {
			e.reasoning = nil
		}
		if e.reasoning == nil {
			e.reasoning = &respTextItem{id: "rs_" + base36rand(10), outputIndex: e.nextIndex}
			e.nextIndex++
			out = append(out, responsesEventFrame("response.output_item.added", obj(
				mem("output_index", jsonv.Int(int64(e.reasoning.outputIndex))),
				mem("item", obj(
					mem("id", str(e.reasoning.id)),
					mem("type", str("reasoning")),
					mem("summary", arr()),
				)),
			)))
			out = append(out, responsesEventFrame("response.reasoning_summary_part.added", obj(
				mem("item_id", str(e.reasoning.id)),
				mem("output_index", jsonv.Int(int64(e.reasoning.outputIndex))),
				mem("summary_index", jsonv.Int(0)),
				mem("part", obj(mem("type", str("summary_text")), mem("text", str("")))),
			)))
		}
		e.reasoning.text.WriteString(reasoningDelta)
		out = append(out, responsesEventFrame("response.reasoning_summary_text.delta", obj(
			mem("item_id", str(e.reasoning.id)),
			mem("output_index", jsonv.Int(int64(e.reasoning.outputIndex))),
			mem("summary_index", jsonv.Int(0)),
			mem("delta", str(reasoningDelta)),
		)))
	}

	if s, ok := get(delta, "content").AsString(); ok && s != "" {
		out = append(out, e.closeReasoning()...)
		out = append(out, e.appendText(s)...)
	}

	if tcs := get(delta, "tool_calls"); isArr(tcs) {
		for _, tc := range tcs.Items() {
			index := 0
			if isNum(get(tc, "index")) {
				index = intNum(get(tc, "index"))
			}
			call, exists := e.calls[index]
			if !exists {
				name, ok := get(get(tc, "function"), "name").AsString()
				if !ok {
					continue
				}
				out = append(out, e.closeReasoning()...)
				out = append(out, e.closeMessage()...)
				dropped := e.tools != nil && !e.tools.Has(name)
				callID := "call_" + base36rand(10)
				if s, ok := get(tc, "id").AsString(); ok && s != "" {
					callID = s
				}
				call = &respStreamCall{
					itemID:      "fc_" + base36rand(10),
					callID:      callID,
					name:        name,
					outputIndex: -1,
					dropped:     dropped,
				}
				if dropped {
					call.translate = e.tools.Bridge(name)
				} else {
					call.outputIndex = e.nextIndex
					e.nextIndex++
				}
				e.calls[index] = call
				e.callOrder = append(e.callOrder, index)
				if !dropped {
					out = append(out, responsesEventFrame("response.output_item.added", obj(
						mem("output_index", jsonv.Int(int64(call.outputIndex))),
						mem("item", obj(
							mem("id", str(call.itemID)),
							mem("type", str("function_call")),
							mem("status", str("in_progress")),
							mem("call_id", str(call.callID)),
							mem("name", str(name)),
							mem("arguments", str("")),
						)),
					)))
				}
			}
			if argDelta, ok := get(get(tc, "function"), "arguments").AsString(); ok && argDelta != "" {
				call.args.WriteString(argDelta)
				if !call.dropped {
					out = append(out, responsesEventFrame("response.function_call_arguments.delta", obj(
						mem("item_id", str(call.itemID)),
						mem("output_index", jsonv.Int(int64(call.outputIndex))),
						mem("delta", str(argDelta)),
					)))
				}
			}
		}
	}
	return out
}

// Finish bridges held-back calls, closes open items and emits
// response.completed. Idempotent; later calls return nil.
func (e *ResponsesEncoder) Finish() []string {
	if e.finished {
		return nil
	}
	e.finished = true
	out := e.open(e.modelOrUnknown())
	for _, index := range e.callOrder {
		call := e.calls[index]
		if !call.dropped {
			continue
		}
		var translated *TranslatedCall
		if call.translate != nil {
			translated = call.translate(call.args.String(), call.callID)
		}
		if translated == nil && e.tools.Any() {
			args := call.args.String()
			if args == "" {
				args = "{}"
			}
			translated = &TranslatedCall{Name: call.name, Arguments: args}
		}
		if translated == nil {
			continue
		}
		call.name = translated.Name
		call.args.Reset()
		call.args.WriteString(translated.Arguments)
		call.dropped = false
		call.bridged = true
	}
	visibleCalls := []*respStreamCall{}
	for _, index := range e.callOrder {
		if !e.calls[index].dropped {
			visibleCalls = append(visibleCalls, e.calls[index])
		}
	}
	if e.message == nil && len(visibleCalls) == 0 {
		// reasoning-only reply folds into an (empty or reasoning) message
		fold := ""
		if len(e.calls) == 0 && e.reasoning != nil {
			fold = e.reasoning.text.String()
		}
		out = append(out, e.closeReasoning()...)
		out = append(out, e.appendText(fold)...)
	}
	out = append(out, e.closeReasoning()...)
	out = append(out, e.closeMessage()...)
	for _, call := range visibleCalls {
		if !call.bridged {
			continue
		}
		call.outputIndex = e.nextIndex
		e.nextIndex++
		out = append(out, responsesEventFrame("response.output_item.added", obj(
			mem("output_index", jsonv.Int(int64(call.outputIndex))),
			mem("item", obj(
				mem("id", str(call.itemID)),
				mem("type", str("function_call")),
				mem("status", str("in_progress")),
				mem("call_id", str(call.callID)),
				mem("name", str(call.name)),
				mem("arguments", str("")),
			)),
		)))
		out = append(out, responsesEventFrame("response.function_call_arguments.delta", obj(
			mem("item_id", str(call.itemID)),
			mem("output_index", jsonv.Int(int64(call.outputIndex))),
			mem("delta", str(call.args.String())),
		)))
	}
	for _, call := range visibleCalls {
		args := call.args.String()
		if args == "" {
			args = "{}"
		}
		out = append(out, responsesEventFrame("response.function_call_arguments.done", obj(
			mem("item_id", str(call.itemID)),
			mem("output_index", jsonv.Int(int64(call.outputIndex))),
			mem("arguments", str(args)),
		)))
		item := obj(
			mem("id", str(call.itemID)),
			mem("type", str("function_call")),
			mem("status", str("completed")),
			mem("call_id", str(call.callID)),
			mem("name", str(call.name)),
			mem("arguments", str(args)),
		)
		e.items = append(e.items, respStreamItem{outputIndex: call.outputIndex, item: item})
		out = append(out, responsesEventFrame("response.output_item.done", obj(
			mem("output_index", jsonv.Int(int64(call.outputIndex))),
			mem("item", item),
		)))
	}
	sorted := append([]respStreamItem{}, e.items...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].outputIndex < sorted[j].outputIndex })
	output := []V{}
	for _, it := range sorted {
		output = append(output, it.item)
	}
	out = append(out, responsesEventFrame("response.completed", obj(
		mem("response", obj(
			mem("id", str(e.responseID)),
			mem("object", str("response")),
			mem("created_at", jsonv.Int(nowMilli()/1000)),
			mem("status", str("completed")),
			mem("model", str(e.model)),
			mem("output", arr(output...)),
			mem("parallel_tool_calls", jsonv.Bool(true)),
			mem("usage", obj(
				mem("input_tokens", jsonv.Int(int64(e.inputTokens))),
				mem("output_tokens", jsonv.Int(int64(e.outputTokens))),
				mem("total_tokens", jsonv.Int(int64(e.inputTokens+e.outputTokens))),
			)),
		)),
	)))
	return out
}

// Fail emits response.failed (TS fail()).
func (e *ResponsesEncoder) Fail(message string) []string {
	if e.finished {
		return nil
	}
	e.finished = true
	out := e.open(e.modelOrUnknown())
	return append(out, responsesEventFrame("response.failed", obj(
		mem("response", obj(
			mem("id", str(e.responseID)),
			mem("object", str("response")),
			mem("created_at", jsonv.Int(nowMilli()/1000)),
			mem("status", str("failed")),
			mem("model", str(e.model)),
			mem("output", arr()),
			mem("error", obj(mem("code", str("server_error")), mem("message", str(message)))),
			mem("usage", jsonv.Null()),
		)),
	)))
}

// Usage returns the last usage counts seen on the stream; ok is false
// until a chunk carried numeric usage.
func (e *ResponsesEncoder) Usage() (input, output int, ok bool) {
	return e.inputTokens, e.outputTokens, e.sawUsage
}

// FinishReason returns the raw chat finish_reason seen on the stream
// ("stop", "tool_calls", "length", ...). TS's encoder does not track
// one; after Finish, when none arrived, it reports "tool_calls" if a
// visible call was emitted and "stop" otherwise. Before Finish with
// none seen it returns "".
func (e *ResponsesEncoder) FinishReason() string {
	if e.rawFinish != "" {
		return e.rawFinish
	}
	if !e.finished {
		return ""
	}
	for _, call := range e.calls {
		if !call.dropped {
			return "tool_calls"
		}
	}
	return "stop"
}

func (e *ResponsesEncoder) modelOrUnknown() string {
	if e.model == "" {
		return "unknown"
	}
	return e.model
}

func (e *ResponsesEncoder) appendText(text string) []string {
	out := []string{}
	if e.message != nil && e.message.closed {
		if text == "" {
			return out
		}
		e.message = nil
	}
	if e.message == nil {
		e.message = &respTextItem{id: "msg_" + base36rand(10), outputIndex: e.nextIndex}
		e.nextIndex++
		out = append(out, responsesEventFrame("response.output_item.added", obj(
			mem("output_index", jsonv.Int(int64(e.message.outputIndex))),
			mem("item", obj(
				mem("id", str(e.message.id)),
				mem("type", str("message")),
				mem("status", str("in_progress")),
				mem("role", str("assistant")),
				mem("content", arr()),
			)),
		)))
		out = append(out, responsesEventFrame("response.content_part.added", obj(
			mem("output_index", jsonv.Int(int64(e.message.outputIndex))),
			mem("content_index", jsonv.Int(0)),
			mem("item_id", str(e.message.id)),
			mem("part", obj(mem("type", str("output_text")), mem("text", str("")), mem("annotations", arr()))),
		)))
	}
	if text != "" {
		e.message.text.WriteString(text)
		out = append(out, responsesEventFrame("response.output_text.delta", obj(
			mem("item_id", str(e.message.id)),
			mem("output_index", jsonv.Int(int64(e.message.outputIndex))),
			mem("content_index", jsonv.Int(0)),
			mem("delta", str(text)),
		)))
	}
	return out
}

func (e *ResponsesEncoder) closeMessage() []string {
	m := e.message
	if m == nil || m.closed {
		return nil
	}
	m.closed = true
	part := obj(mem("type", str("output_text")), mem("text", str(m.text.String())), mem("annotations", arr()))
	item := obj(
		mem("id", str(m.id)),
		mem("type", str("message")),
		mem("status", str("completed")),
		mem("role", str("assistant")),
		mem("content", arr(part)),
	)
	e.items = append(e.items, respStreamItem{outputIndex: m.outputIndex, item: item})
	return []string{
		responsesEventFrame("response.output_text.done", obj(
			mem("item_id", str(m.id)),
			mem("output_index", jsonv.Int(int64(m.outputIndex))),
			mem("content_index", jsonv.Int(0)),
			mem("text", str(m.text.String())),
		)),
		responsesEventFrame("response.content_part.done", obj(
			mem("output_index", jsonv.Int(int64(m.outputIndex))),
			mem("content_index", jsonv.Int(0)),
			mem("item_id", str(m.id)),
			mem("part", part),
		)),
		responsesEventFrame("response.output_item.done", obj(
			mem("output_index", jsonv.Int(int64(m.outputIndex))),
			mem("item", item),
		)),
	}
}

func (e *ResponsesEncoder) closeReasoning() []string {
	r := e.reasoning
	if r == nil || r.closed {
		return nil
	}
	r.closed = true
	part := obj(mem("type", str("summary_text")), mem("text", str(r.text.String())))
	item := obj(
		mem("id", str(r.id)),
		mem("type", str("reasoning")),
		mem("summary", arr(part)),
	)
	e.items = append(e.items, respStreamItem{outputIndex: r.outputIndex, item: item})
	return []string{
		responsesEventFrame("response.reasoning_summary_text.done", obj(
			mem("item_id", str(r.id)),
			mem("output_index", jsonv.Int(int64(r.outputIndex))),
			mem("summary_index", jsonv.Int(0)),
			mem("text", str(r.text.String())),
		)),
		responsesEventFrame("response.reasoning_summary_part.done", obj(
			mem("output_index", jsonv.Int(int64(r.outputIndex))),
			mem("summary_index", jsonv.Int(0)),
			mem("item_id", str(r.id)),
			mem("part", part),
		)),
		responsesEventFrame("response.output_item.done", obj(
			mem("output_index", jsonv.Int(int64(r.outputIndex))),
			mem("item", item),
		)),
	}
}

// ---------- responses request parsing ----------

// ParseResponsesTurn parses a /v1/responses body into an InternalTurn,
// returned in the same {ok, value|error} envelope as ParseAnthropicRequest
// and ParseChatTurn. value is {model, system?, messages, tools?,
// maxTokens?, reasoningEffort?, stream} where messages are
// {role, content, toolCalls?: [{id, name, arguments}], toolCallId?,
// thinking?} and content is a string or [{type:"text",text} |
// {type:"image_url",url}] blocks — the TS InternalTurn shape, which the
// server lowers into a chat body.
func ParseResponsesTurn(body jsonv.Value) (jsonv.Value, error) {
	if !isObj(body) && !isArr(body) {
		return errResult("request body must be a JSON object"), nil
	}
	model := strOr(get(body, "model"), "")
	if model == "" {
		return errResult("missing required field: model"), nil
	}
	if !has(body, "input") {
		return errResult("missing required field: input"), nil
	}
	messages, errMsg := responsesInputToMessages(get(body, "input"))
	if errMsg != "" {
		return errResult(errMsg), nil
	}

	value := obj(mem("model", str(model)))
	if system, ok := responsesInstructions(get(body, "instructions")); ok {
		value = value.With("system", str(system))
	}
	value = value.With("messages", arr(messages...))
	if tools, ok := responsesToolsToInternal(get(body, "tools")); ok {
		value = value.With("tools", tools)
	}
	if isNum(get(body, "max_output_tokens")) {
		value = value.With("maxTokens", get(body, "max_output_tokens"))
	}
	if effort, ok := responsesEffort(get(body, "reasoning")); ok {
		value = value.With("reasoningEffort", str(effort))
	}
	stream := false
	if b, ok := get(body, "stream").AsBool(); ok && b {
		stream = true
	}
	value = value.With("stream", jsonv.Bool(stream))
	return obj(mem("ok", jsonv.Bool(true)), mem("value", value)), nil
}

func responsesInstructions(instructions V) (string, bool) {
	if s, ok := instructions.AsString(); ok && jsTrim(s) != "" {
		return s, true
	}
	if isArr(instructions) {
		var b strings.Builder
		for _, x := range instructions.Items() {
			if (isObj(x) || isArr(x)) && has(x, "text") {
				b.WriteString(jsTemplate(get(x, "text")))
			}
		}
		if jsTrim(b.String()) != "" {
			return b.String(), true
		}
	}
	return "", false
}

func responsesEffort(reasoning V) (string, bool) {
	if (isObj(reasoning) || isArr(reasoning)) && has(reasoning, "effort") {
		switch e := strOr(get(reasoning, "effort"), ""); e {
		case "minimal", "low", "medium", "high", "xhigh", "max":
			return e, true
		}
	}
	return "", false
}

func responsesToolsToInternal(tools V) (V, bool) {
	if !isArr(tools) {
		return undef(), false
	}
	out := []V{}
	for _, t := range tools.Items() {
		if !isObj(t) || strOr(get(t, "type"), "") != "function" {
			continue
		}
		tool := obj(mem("name", str(jsTemplate(coalesce(get(t, "name"), str(""))))))
		if s, ok := get(t, "description").AsString(); ok {
			tool = tool.With("description", str(s))
		}
		tool = tool.With("parameters", coalesce(get(t, "parameters"), obj()))
		out = append(out, tool)
	}
	if len(out) == 0 {
		return undef(), false
	}
	return arr(out...), true
}

var skippedInputItems = map[string]bool{
	"item_reference": true, "web_search_call": true, "file_search_call": true,
	"computer_call": true, "image_generation_call": true,
}

// responsesInputToMessages converts a responses `input` (string or typed
// items) into InternalTurn messages; errMsg is set on unmappable shapes.
func responsesInputToMessages(input V) ([]V, string) {
	var items []V
	if s, ok := input.AsString(); ok {
		items = []V{obj(mem("role", str("user")), mem("content", str(s)))}
	} else if isArr(input) {
		items = input.Items()
	} else {
		items = []V{input}
	}

	messages := []V{}
	// reasoning items precede the assistant output they belong to
	thinking := ""
	claimThinking := func(idx int) {
		if thinking == "" {
			return
		}
		if existing, ok := get(messages[idx], "thinking").AsString(); ok && existing != "" {
			messages[idx] = messages[idx].With("thinking", str(existing+"\n"+thinking))
		} else {
			messages[idx] = messages[idx].With("thinking", str(thinking))
		}
		thinking = ""
	}

	for _, item := range items {
		if !isObj(item) && !isArr(item) {
			return nil, "unsupported responses input item"
		}
		itemType := strOr(get(item, "type"), "")
		if skippedInputItems[itemType] {
			continue
		}
		if itemType == "reasoning" {
			if text := reasoningItemText(item); text != "" {
				if thinking != "" {
					thinking += "\n" + text
				} else {
					thinking = text
				}
			}
			continue
		}
		if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			callID := "unknown"
			if s, ok := get(item, "call_id").AsString(); ok {
				callID = s
			}
			content, ok := get(item, "output").AsString()
			if !ok {
				content = jsStringify(coalesce(get(item, "output"), str("")))
			}
			messages = append(messages, obj(
				mem("role", str("tool")),
				mem("toolCallId", str(callID)),
				mem("content", str(content)),
			))
			continue
		}
		if itemType == "function_call" || itemType == "custom_tool_call" {
			callID := fmt.Sprintf("call_%d", len(messages))
			if s, ok := get(item, "call_id").AsString(); ok {
				callID = s
			}
			name := "tool"
			if s, ok := get(item, "name").AsString(); ok {
				name = s
			}
			arguments := ""
			if s, ok := get(item, "arguments").AsString(); ok {
				arguments = s
			} else if s, ok := get(item, "input").AsString(); ok {
				arguments = s
			} else {
				arguments = jsStringify(coalesce(get(item, "arguments"), obj()))
			}
			call := obj(mem("id", str(callID)), mem("name", str(name)), mem("arguments", str(arguments)))
			if n := len(messages); n > 0 && strOr(get(messages[n-1], "role"), "") == "assistant" {
				existing := []V{}
				if isArr(get(messages[n-1], "toolCalls")) {
					existing = get(messages[n-1], "toolCalls").Items()
				}
				messages[n-1] = messages[n-1].With("toolCalls", arr(append(append([]V{}, existing...), call)...))
			} else {
				messages = append(messages, obj(
					mem("role", str("assistant")),
					mem("toolCalls", arr(call)),
					mem("content", str("")),
				))
			}
			claimThinking(len(messages) - 1)
			continue
		}

		role, ok := get(item, "role").AsString()
		if !ok {
			return nil, "responses input item missing role"
		}
		content, errMsg := responsesContent(get(item, "content"))
		if errMsg != "" {
			return nil, errMsg
		}
		if role == "tool" {
			callID := "unknown"
			if s, ok := get(item, "tool_call_id").AsString(); ok {
				callID = s
			}
			text, isText := content.AsString()
			if !isText {
				text = respBlocksToText(content.Items())
			}
			messages = append(messages, obj(
				mem("role", str("tool")),
				mem("toolCallId", str(callID)),
				mem("content", str(text)),
			))
			continue
		}
		messages = append(messages, obj(mem("role", str(role)), mem("content", content)))
		if role == "assistant" {
			claimThinking(len(messages) - 1)
		}
	}
	return messages, ""
}

func reasoningItemText(item V) string {
	texts := func(parts V) []string {
		out := []string{}
		if isArr(parts) {
			for _, p := range parts.Items() {
				if s, ok := get(p, "text").AsString(); ok && s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	}
	content := texts(get(item, "content"))
	if len(content) == 0 {
		content = texts(get(item, "summary"))
	}
	return strings.Join(content, "\n")
}

func respBlocksToText(blocks []V) string {
	parts := []string{}
	for _, b := range blocks {
		if strOr(get(b, "type"), "") == "text" {
			parts = append(parts, strOr(get(b, "text"), ""))
		} else {
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n")
}

// responsesContent maps a string or typed parts (input_text /
// input_image / output_text / text) to a string or content blocks.
func responsesContent(content V) (V, string) {
	if s, ok := content.AsString(); ok {
		return str(s), ""
	}
	if isArr(content) {
		blocks := []V{}
		for _, c := range content.Items() {
			if !isObj(c) && !isArr(c) {
				continue
			}
			if s, ok := get(c, "text").AsString(); ok {
				blocks = append(blocks, obj(mem("type", str("text")), mem("text", str(s))))
			} else if strOr(get(c, "type"), "") == "input_image" || get(c, "image_url").Kind() == jsonv.KindString {
				url := get(c, "image_url")
				if !isStr(url) {
					url = get(url, "url")
				}
				if s, ok := url.AsString(); ok && s != "" {
					blocks = append(blocks, obj(mem("type", str("image_url")), mem("url", str(s))))
				}
			}
		}
		allText := true
		texts := []string{}
		for _, b := range blocks {
			if strOr(get(b, "type"), "") != "text" {
				allText = false
				break
			}
			texts = append(texts, strOr(get(b, "text"), ""))
		}
		if allText {
			return str(strings.Join(texts, "\n")), ""
		}
		return arr(blocks...), ""
	}
	if nullish(content) {
		return str(""), ""
	}
	return undef(), "unsupported responses content shape"
}

func isStr(v V) bool { return v.Kind() == jsonv.KindString }

// ToChatResponse re-shapes a non-streaming upstream Responses JSON body
// into the OpenAI chat completion the daemon expects (the JSON half of
// TS toChatResponse; streaming goes through ChatStreamDecoder).
func ToChatResponse(resp jsonv.Value, model string) (jsonv.Value, error) {
	return ResponsesToChatJson(resp, model)
}

// ---------- responses -> chat stream decoder ----------

// ChatStreamDecoder translates upstream Responses SSE frames into OpenAI
// chat.completion.chunk values (TS responsesToChatStream). Push takes
// one complete SSE frame (as yielded by ReadSSE; a bare data payload or
// several frames at once also work) and returns the chat chunks it
// produced. The terminal [DONE] marker has no jsonv representation and
// is not returned; Finish emits the closing chunk if the upstream hung
// up before response.completed/incomplete.
type ChatStreamDecoder struct {
	model     string
	id        string
	created   int64
	roleSent  bool
	sawTool   bool
	closed    bool
	toolIndex map[string]int // output_index -> chat tool-call ordinal
	argsSent  map[string]bool
}

func NewChatStreamDecoder(model string) *ChatStreamDecoder {
	return &ChatStreamDecoder{
		model:     model,
		id:        "chatcmpl_" + base36rand(10),
		created:   nowMilli() / 1000,
		toolIndex: map[string]int{},
		argsSent:  map[string]bool{},
	}
}

// Push decodes one SSE frame into zero or more chat chunks.
func (d *ChatStreamDecoder) Push(frame string) []jsonv.Value {
	out := []jsonv.Value{}
	for _, payload := range framePayloads(frame) {
		if payload == "" || payload == "[DONE]" {
			continue
		}
		event, ok := parseJSON(payload)
		if !ok {
			continue // a malformed frame is not worth killing the stream over
		}
		out = append(out, d.handle(event)...)
	}
	return out
}

// Finish closes the chat stream if no terminal event arrived.
func (d *ChatStreamDecoder) Finish() []jsonv.Value {
	if d.closed {
		return nil
	}
	d.closed = true
	finish := "stop"
	if d.sawTool {
		finish = "tool_calls"
	}
	return []jsonv.Value{d.chunk(obj(), str(finish))}
}

func (d *ChatStreamDecoder) chunk(delta V, finish V) V {
	return obj(
		mem("id", str(d.id)),
		mem("object", str("chat.completion.chunk")),
		mem("created", jsonv.Int(d.created)),
		mem("model", str(d.model)),
		mem("choices", arr(obj(
			mem("index", jsonv.Int(0)),
			mem("delta", delta),
			mem("finish_reason", finish),
		))),
	)
}

func (d *ChatStreamDecoder) withRole(delta V) V {
	if d.roleSent {
		return delta
	}
	d.roleSent = true
	members := []jsonv.Member{mem("role", str("assistant"))}
	for _, m := range delta.Members() {
		if m.Key != "role" {
			members = append(members, m)
		}
	}
	return obj(members...)
}

func outputIndexKey(event V) string {
	oi := get(event, "output_index")
	if oi.IsUndefined() {
		return "undefined"
	}
	return jsStringify(oi)
}

func (d *ChatStreamDecoder) handle(event V) []jsonv.Value {
	switch strOr(get(event, "type"), "") {
	case "response.output_text.delta":
		if s, ok := get(event, "delta").AsString(); ok && s != "" {
			return []jsonv.Value{d.chunk(d.withRole(obj(mem("content", str(s)))), jsonv.Null())}
		}
	case "response.output_item.added":
		item := get(event, "item")
		if strOr(get(item, "type"), "") != "function_call" {
			return nil
		}
		index := len(d.toolIndex)
		key := outputIndexKey(event)
		d.toolIndex[key] = index
		d.sawTool = true
		upfront := strOr(get(item, "arguments"), "")
		if upfront != "" {
			d.argsSent[key] = true
		}
		id := coalesce(coalesce(get(item, "call_id"), get(item, "id")), str("call_"+base36rand(10)))
		delta := obj(mem("tool_calls", arr(obj(
			mem("index", jsonv.Int(int64(index))),
			mem("id", id),
			mem("type", str("function")),
			mem("function", obj(
				mem("name", coalesce(get(item, "name"), str("tool"))),
				mem("arguments", str(upfront)),
			)),
		))))
		return []jsonv.Value{d.chunk(d.withRole(delta), jsonv.Null())}
	case "response.function_call_arguments.delta":
		index, ok := d.toolIndex[outputIndexKey(event)]
		delta, isString := get(event, "delta").AsString()
		if !ok || !isString {
			return nil
		}
		d.argsSent[outputIndexKey(event)] = true
		return []jsonv.Value{d.toolArgsChunk(index, delta)}
	case "response.function_call_arguments.done", "response.output_item.done":
		key := outputIndexKey(event)
		index, ok := d.toolIndex[key]
		if !ok || d.argsSent[key] {
			return nil
		}
		whole := strOr(get(event, "arguments"), "")
		if whole == "" {
			// TS: typeof event.arguments === "string" ? it : item.arguments;
			// an empty-string arguments falls through only when non-string,
			// but whole == "" then breaks either way.
			if _, isString := get(event, "arguments").AsString(); !isString {
				whole = strOr(get(get(event, "item"), "arguments"), "")
			}
		}
		if whole == "" {
			return nil
		}
		d.argsSent[key] = true
		return []jsonv.Value{d.toolArgsChunk(index, whole)}
	case "response.completed", "response.incomplete":
		if d.closed {
			return nil
		}
		d.closed = true
		finish := "stop"
		if d.sawTool {
			finish = "tool_calls"
		} else if strOr(get(event, "type"), "") == "response.incomplete" {
			finish = "length"
		}
		final := d.chunk(obj(), str(finish))
		if usage := get(get(event, "response"), "usage"); truthy(usage) {
			final = final.With("usage", chatUsage(usage))
		}
		return []jsonv.Value{final}
	}
	// response.created / in_progress / content_part.* / reasoning / ping
	// carry nothing chat expresses (TS default case)
	return nil
}

func (d *ChatStreamDecoder) toolArgsChunk(index int, args string) V {
	return d.chunk(obj(mem("tool_calls", arr(obj(
		mem("index", jsonv.Int(int64(index))),
		mem("function", obj(mem("arguments", str(args)))),
	)))), jsonv.Null())
}

// chatUsage maps Responses usage {input_tokens, output_tokens, ...} to
// chat usage {prompt_tokens, completion_tokens, ...}.
func chatUsage(usage V) V {
	inTok := coalesce(get(usage, "input_tokens"), jsonv.Int(0))
	outTok := coalesce(get(usage, "output_tokens"), jsonv.Int(0))
	total := get(usage, "total_tokens")
	if nullish(total) {
		sum := numVal(inTok) + numVal(outTok)
		if sum == math.Trunc(sum) {
			total = jsonv.Int(int64(sum))
		} else {
			total = jsonv.Float(sum)
		}
	}
	out := obj(
		mem("prompt_tokens", inTok),
		mem("completion_tokens", outTok),
		mem("total_tokens", total),
	)
	cached := coalesce(
		get(get(usage, "input_tokens_details"), "cached_tokens"),
		get(get(usage, "prompt_tokens_details"), "cached_tokens"),
	)
	if isNum(cached) {
		out = out.With("prompt_tokens_details", obj(mem("cached_tokens", cached)))
	}
	return out
}

// ---------- SSE framing ----------

// ReadSSE splits an SSE byte stream into complete frames and calls fn
// for each, in order. Frames are normalized to "\n" line endings and
// include the terminating blank line (TS createSseFrameSplitter), so
// "\n\n", "\r\n\r\n" and mixed terminators all split, across arbitrary
// read boundaries. A final partial frame without its blank line is
// delivered as-is at EOF. fn returning an error stops the read and
// that error is returned; a read error is returned without delivering
// the partial frame.
func ReadSSE(r io.Reader, fn func(frame string) error) error {
	if fn == nil {
		return fmt.Errorf("protocols: ReadSSE requires a callback")
	}
	var buf []byte
	tmp := make([]byte, 32*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			for {
				frame, rest, ok := splitFrame(buf)
				if !ok {
					break
				}
				buf = rest
				if ferr := fn(frame); ferr != nil {
					return ferr
				}
			}
		}
		if err == io.EOF {
			if len(buf) > 0 {
				return fn(normalizeCRLF(string(buf)))
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

var frameTerminators = [][]byte{[]byte("\r\n\r\n"), []byte("\n\r\n"), []byte("\r\n\n"), []byte("\n\n")}

// splitFrame cuts the first blank-line-terminated frame off buf.
func splitFrame(buf []byte) (frame string, rest []byte, ok bool) {
	best, bestLen := -1, 0
	for _, term := range frameTerminators {
		if idx := bytes.Index(buf, term); idx != -1 && (best == -1 || idx < best || (idx == best && len(term) > bestLen)) {
			best, bestLen = idx, len(term)
		}
	}
	if best == -1 {
		return "", buf, false
	}
	end := best + bestLen
	return normalizeCRLF(string(buf[:end])), buf[end:], true
}

func normalizeCRLF(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// FrameData extracts the joined data: payload of one SSE frame (TS
// readSseStream semantics: comment lines skipped, one leading space
// stripped, multiple data lines joined with "\n"). ok is false when
// the frame carries no data lines. A bare payload with no field lines
// is returned as itself.
func FrameData(frame string) (data string, ok bool) {
	payloads := framePayloads(frame)
	if len(payloads) == 0 {
		return "", false
	}
	return payloads[0], true
}

// framePayloads returns one payload per SSE event in frame: data lines
// accumulate until a blank line; a trailing accumulation flushes at the
// end (the frame is complete by contract). Input with no data: lines
// at all is treated as a single bare payload.
func framePayloads(frame string) []string {
	lines := strings.Split(normalizeCRLF(frame), "\n")
	payloads := []string{}
	dataLines := []string{}
	sawData := false
	sawSSEField := false
	flush := func() {
		if len(dataLines) > 0 {
			payloads = append(payloads, strings.Join(dataLines, "\n"))
			dataLines = nil
		}
	}
	for _, line := range lines {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			sawSSEField = true
			continue
		}
		field, value := line, ""
		if colon := strings.Index(line, ":"); colon != -1 {
			field, value = line[:colon], strings.TrimPrefix(line[colon+1:], " ")
		}
		switch field {
		case "data":
			sawData = true
			sawSSEField = true
			dataLines = append(dataLines, value)
		case "event", "id", "retry":
			sawSSEField = true
		}
	}
	flush()
	if !sawData && !sawSSEField {
		if trimmed := strings.TrimSpace(frame); trimmed != "" {
			return []string{trimmed}
		}
		return nil
	}
	return payloads
}
