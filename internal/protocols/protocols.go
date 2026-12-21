// Package protocols translates between OpenAI chat, OpenAI Responses
// and Anthropic wire formats, plus SSE framing and tool bridging.
//
// Ported from src/protocols/ in jamesandrs/bansos-router with
// go-anything (bridge/record/diff/fuzz/gate, 2217/2217 cases); see
// docs/go-anything/protocols.md. Stream encoder classes stayed in the
// original at bridge time and land with the server unit.
package protocols

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"math/rand/v2"
	"time"
)

type V = jsonv.Value

func obj(members ...jsonv.Member) V  { return jsonv.Object(members...) }
func mem(k string, v V) jsonv.Member { return jsonv.Member{Key: k, Value: v} }
func str(s string) V                 { return jsonv.Str(s) }
func arr(items ...V) V               { return jsonv.Array(items...) }
func undef() V                       { return jsonv.Undefined() }

func get(v V, key string) V {
	if v.Kind() == jsonv.KindObject {
		if x, ok := v.Get(key); ok {
			return x
		}
	}
	return undef()
}
func has(v V, key string) bool {
	if v.Kind() != jsonv.KindObject {
		return false
	}
	_, ok := v.Get(key)
	return ok
}
func isObj(v V) bool           { return v.Kind() == jsonv.KindObject }
func isArr(v V) bool           { return v.Kind() == jsonv.KindArray }
func asStr(v V) (string, bool) { return v.AsString() }
func strOr(v V, d string) string {
	if s, ok := v.AsString(); ok {
		return s
	}
	return d
}
func truthy(v V) bool {
	switch v.Kind() {
	case jsonv.KindNull:
		return false
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return b
	case jsonv.KindString:
		s, _ := v.AsString()
		return s != ""
	case jsonv.KindNumber:
		f, ok := v.AsFloat()
		return ok && f != 0 && !math.IsNaN(f)
	case jsonv.KindArray, jsonv.KindObject:
		return !v.IsUndefined()
	}
	return false
}
func nullish(v V) bool { return v.Kind() == jsonv.KindNull || v.IsUndefined() }

// coalesce: a ?? b
func coalesce(a, b V) V {
	if nullish(a) {
		return b
	}
	return a
}
func isNum(v V) bool     { return v.Kind() == jsonv.KindNumber }
func numVal(v V) float64 { f, _ := v.AsFloat(); return f }

// jsStringify mirrors JSON.stringify for JSON-shaped values; undefined -> "undefined" handled by callers where needed.
func jsStringify(v V) string {
	if v.IsUndefined() {
		return "undefined"
	}
	// strip undefined members recursively like JSON.stringify
	out := stripUndef(v).String()
	out = strings.ReplaceAll(out, `\u2028`, "\u2028")
	out = strings.ReplaceAll(out, `\u2029`, "\u2029")
	return out
}
func stripUndef(v V) V {
	switch v.Kind() {
	case jsonv.KindObject:
		if v.IsUndefined() {
			return v
		}
		members := []jsonv.Member{}
		for _, m := range v.Members() {
			if m.Value.IsUndefined() {
				continue
			}
			members = append(members, mem(m.Key, stripUndef(m.Value)))
		}
		return obj(members...)
	case jsonv.KindArray:
		items := []V{}
		for _, it := range v.Items() {
			if it.IsUndefined() {
				items = append(items, jsonv.Null())
			} else {
				items = append(items, stripUndef(it))
			}
		}
		return arr(items...)
	}
	return v
}
func parseJSON(s string) (V, bool) {
	v, err := jsonv.Parse([]byte(s))
	return v, err == nil
}
func jsTrim(s string) string {
	return strings.Trim(s, " \t\n\v\f\r\u00a0\ufeff\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000")
}
func jsLen(s string) int { return len(utf16.Encode([]rune(s))) }
func jsSlice(s string, start, end int) string {
	units := utf16.Encode([]rune(s))
	n := len(units)
	if start < 0 {
		start = max(0, n+start)
	}
	if end < 0 {
		end = max(0, n+end)
	}
	start = min(start, n)
	end = min(end, n)
	if end < start {
		end = start
	}
	return string(utf16.Decode(units[start:end]))
}
func randomId(prefix string) string {
	// Math.random().toString(36).slice(2,12)
	return prefix + "_" + jsSlice(base36Float(rand.Float64()), 2, 12)
}
func base36rand(n int) string {
	return jsSlice(base36Float(rand.Float64()), 2, 2+n)
}

// base36Float renders a [0,1) float like JS Number.toString(36): "0." + base36 digits.
func base36Float(f float64) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if f == 0 {
		return "0"
	}
	out := "0."
	for i := 0; i < 20 && f > 0; i++ {
		f *= 36
		d := int(f)
		out += string(digits[d])
		f -= float64(d)
	}
	return out
}
func toMap(v V) *jsonv.Map[V] {
	m := jsonv.NewMap[V]()
	for _, mm := range v.Members() {
		m.Set(mm.Key, mm.Value)
	}
	return m
}

// ---------- anthropic ----------
func normalizeText(x V) (string, bool) {
	if nullish(x) {
		return "", false
	}
	if s, ok := x.AsString(); ok {
		t := jsTrim(s)
		return t, t != ""
	}
	if isArr(x) {
		parts := []string{}
		for _, b := range x.Items() {
			if !isObj(b) {
				continue
			}
			if t, ok := get(b, "text").AsString(); ok && t != "" {
				parts = append(parts, t)
			}
		}
		t := jsTrim(strings.Join(parts, "\n\n"))
		return t, t != ""
	}
	return "", false
}
func blocksToText(blocks []V) string {
	texts := []string{}
	for _, b := range blocks {
		if isObj(b) {
			if t, ok := get(b, "text").AsString(); ok && t != "" {
				texts = append(texts, t)
			}
		}
	}
	return strings.Join(texts, "\n\n")
}
func ImageToOpenAi(block jsonv.Value) (jsonv.Value, error) {
	if !isObj(block) || strOr(get(block, "type"), "") != "image" {
		return jsonv.Null(), nil
	}
	source := get(block, "source")
	if !isObj(source) {
		return jsonv.Null(), nil
	}
	if strOr(get(source, "type"), "") == "base64" && truthy(get(source, "media_type")) && truthy(get(source, "data")) {
		url := fmt.Sprintf("data:%s;base64,%s", jsTemplate(get(source, "media_type")), jsTemplate(get(source, "data")))
		return obj(mem("type", str("image_url")), mem("image_url", obj(mem("url", str(url))))), nil
	}
	if strOr(get(source, "type"), "") == "url" && truthy(get(source, "url")) {
		return obj(mem("type", str("image_url")), mem("image_url", obj(mem("url", get(source, "url"))))), nil
	}
	return jsonv.Null(), nil
}
func jsTemplate(v V) string {
	if s, ok := v.AsString(); ok {
		return s
	}
	if v.Kind() == jsonv.KindNumber {
		return v.Literal()
	}
	if v.Kind() == jsonv.KindBool {
		b, _ := v.AsBool()
		return strconv.FormatBool(b)
	}
	if v.Kind() == jsonv.KindNull {
		return "null"
	}
	if v.IsUndefined() {
		return "undefined"
	}
	if isArr(v) {
		parts := []string{}
		for _, it := range v.Items() {
			if nullish(it) {
				parts = append(parts, "")
			} else {
				parts = append(parts, jsTemplate(it))
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}
func toolResultContent(content V) string {
	if s, ok := content.AsString(); ok {
		return s
	}
	if isArr(content) {
		parts := []string{}
		for _, b := range content.Items() {
			if isObj(b) && strOr(get(b, "type"), "") == "text" {
				t := coalesce(get(b, "text"), str(""))
				if truthy(t) {
					parts = append(parts, jsTemplate(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
func convertMessage(m V) ([]V, bool) {
	if !isObj(m) {
		return nil, false
	}
	role := strOr(get(m, "role"), "\x00")
	content := get(m, "content")
	contentText := func() string {
		if s, ok := content.AsString(); ok {
			return s
		}
		if isArr(content) {
			return blocksToText(content.Items())
		}
		return ""
	}
	switch role {
	case "system", "developer":
		return []V{obj(mem("role", str("system")), mem("content", str(contentText())))}, true
	case "tool":
		id := coalesce(coalesce(get(m, "tool_call_id"), get(m, "tool_use_id")), str("unknown"))
		return []V{obj(mem("role", str("tool")), mem("tool_call_id", id), mem("content", str(contentText())))}, true
	case "assistant":
		if s, ok := content.AsString(); ok {
			return []V{obj(mem("role", str("assistant")), mem("content", str(s)), mem("reasoning_content", str("")))}, true
		}
		var blocks []V
		if isArr(content) {
			blocks = content.Items()
		}
		text := blocksToText(blocks)
		reasoningParts := []string{}
		toolCalls := []V{}
		for _, b := range blocks {
			if isObj(b) && strOr(get(b, "type"), "") == "thinking" {
				if t, ok := get(b, "thinking").AsString(); ok && t != "" {
					reasoningParts = append(reasoningParts, t)
				}
			}
			if isObj(b) && strOr(get(b, "type"), "") == "tool_use" {
				input := coalesce(get(b, "input"), obj())
				toolCalls = append(toolCalls, obj(
					mem("id", get(b, "id")), mem("type", str("function")),
					mem("function", obj(mem("name", get(b, "name")), mem("arguments", str(jsStringify(input))))),
				))
			}
		}
		reasoning := strings.Join(reasoningParts, "\n")
		if len(toolCalls) > 0 {
			var c V
			if text != "" {
				c = str(text)
			} else {
				c = jsonv.Null()
			}
			return []V{obj(mem("role", str("assistant")), mem("content", c), mem("reasoning_content", str(reasoning)), mem("tool_calls", arr(toolCalls...)))}, true
		}
		return []V{obj(mem("role", str("assistant")), mem("content", str(text)), mem("reasoning_content", str(reasoning)))}, true
	case "user":
		var parts []V
		if s, ok := content.AsString(); ok {
			parts = []V{obj(mem("type", str("text")), mem("text", str(s)))}
		} else if isArr(content) {
			parts = content.Items()
		}
		toolResults := []V{}
		for _, b := range parts {
			if isObj(b) && strOr(get(b, "type"), "") == "tool_result" {
				out := toolResultContent(get(b, "content"))
				if truthy(get(b, "is_error")) {
					out = "Error: " + out
				}
				toolResults = append(toolResults, obj(mem("role", str("tool")), mem("tool_call_id", get(b, "tool_use_id")), mem("content", str(out))))
			}
		}
		text := blocksToText(parts)
		images := []V{}
		for _, b := range parts {
			img, _ := ImageToOpenAi(b)
			if img.Kind() != jsonv.KindNull {
				images = append(images, img)
			}
		}
		result := append([]V{}, toolResults...)
		if text != "" || len(images) > 0 {
			c := []V{}
			if text != "" {
				c = append(c, obj(mem("type", str("text")), mem("text", str(text))))
			}
			c = append(c, images...)
			var contentVal V
			if len(c) == 1 && strOr(get(c[0], "type"), "") == "text" {
				contentVal = str(text)
			} else {
				contentVal = arr(c...)
			}
			result = append(result, obj(mem("role", str("user")), mem("content", contentVal)))
		}
		if len(result) == 0 && len(toolResults) == 0 {
			result = append(result, obj(mem("role", str("user")), mem("content", str(""))))
		}
		return result, true
	default:
		return []V{obj(mem("role", str("user")), mem("content", str(contentText())))}, true
	}
}
func convertTools(tools V) (V, bool) {
	if !isArr(tools) {
		return jsonv.Null(), false
	}
	out := []V{}
	for _, t := range tools.Items() {
		out = append(out, obj(mem("type", str("function")), mem("function", obj(
			mem("name", get(t, "name")),
			mem("description", coalesce(get(t, "description"), str(""))),
			mem("parameters", coalesce(get(t, "input_schema"), obj())),
		))))
	}
	return arr(out...), true
}
func convertToolChoice(tc V) (V, bool) {
	if !isObj(tc) {
		return undef(), false
	}
	switch strOr(get(tc, "type"), "") {
	case "auto":
		return str("auto"), true
	case "any":
		return str("required"), true
	case "none":
		return str("none"), true
	case "tool":
		return obj(mem("type", str("function")), mem("function", obj(mem("name", get(tc, "name"))))), true
	}
	return undef(), false
}
func errResult(msg string) V {
	return obj(mem("ok", jsonv.Bool(false)), mem("error", str(msg)))
}
func ParseAnthropicRequest(body jsonv.Value) (jsonv.Value, error) {
	if !isObj(body) && !isArr(body) {
		return errResult("request body must be a json object"), nil
	}
	model := strOr(get(body, "model"), "")
	if model == "" {
		return errResult("missing required field: model"), nil
	}
	if !isNum(get(body, "max_tokens")) {
		return errResult("missing required field: max_tokens"), nil
	}
	if !isArr(get(body, "messages")) {
		return errResult("missing required field: messages"), nil
	}
	out := []V{}
	if system, ok := normalizeText(get(body, "system")); ok {
		out = append(out, obj(mem("role", str("system")), mem("content", str(system))))
	}
	for _, m := range get(body, "messages").Items() {
		conv, ok := convertMessage(m)
		if !ok {
			return errResult("unsupported message content"), nil
		}
		out = append(out, conv...)
	}
	stream := get(body, "stream").Kind() == jsonv.KindBool && func() bool { b, _ := get(body, "stream").AsBool(); return b }()
	chatBody := obj(
		mem("model", str(model)),
		mem("messages", arr(out...)),
		mem("max_tokens", get(body, "max_tokens")),
		mem("stream", jsonv.Bool(stream)),
	)
	if isNum(get(body, "temperature")) {
		chatBody = chatBody.With("temperature", get(body, "temperature"))
	}
	if isNum(get(body, "top_p")) {
		chatBody = chatBody.With("top_p", get(body, "top_p"))
	}
	if ss := get(body, "stop_sequences"); isArr(ss) && len(ss.Items()) > 0 {
		chatBody = chatBody.With("stop", ss)
	}
	if tools, ok := convertTools(get(body, "tools")); ok {
		chatBody = chatBody.With("tools", tools)
	}
	if tc, ok := convertToolChoice(get(body, "tool_choice")); ok {
		chatBody = chatBody.With("tool_choice", tc)
	}
	if stream {
		chatBody = chatBody.With("stream_options", obj(mem("include_usage", jsonv.Bool(true))))
	}
	return obj(mem("ok", jsonv.Bool(true)), mem("value", obj(
		mem("model", str(model)), mem("stream", jsonv.Bool(stream)), mem("chatBody", chatBody),
	))), nil
}
func mapStop(reason string) string {
	switch reason {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	default:
		return "end_turn"
	}
}
func OpenAiCompletionToAnthropicMessage(resp jsonv.Value, model string) (*jsonv.Map[jsonv.Value], error) {
	choice := obj()
	if choices := get(resp, "choices"); isArr(choices) && len(choices.Items()) > 0 {
		choice = coalesce(choices.Items()[0], obj())
	}
	message := coalesce(get(choice, "message"), obj())
	content := []V{}
	text := ""
	if s, ok := get(message, "content").AsString(); ok && len(s) > 0 {
		text = s
	}
	reasoning := ""
	if text == "" {
		reasoning, _ = ExtractReasoningText(message)
	}
	if reasoning != "" {
		content = append(content, obj(mem("type", str("thinking")), mem("thinking", str(reasoning))))
	}
	if text != "" {
		content = append(content, obj(mem("type", str("text")), mem("text", str(text))))
	}
	if tcs := get(message, "tool_calls"); isArr(tcs) {
		for _, tc := range tcs.Items() {
			input := obj()
			args := coalesce(get(get(tc, "function"), "arguments"), str("{}"))
			if s, ok := args.AsString(); ok {
				if v, ok2 := parseJSON(s); ok2 {
					input = v
				}
			} else {
				// JSON.parse(non-string) coerces to string first
				if v, ok2 := parseJSON(jsTemplate(args)); ok2 {
					input = v
				}
			}
			content = append(content, obj(
				mem("type", str("tool_use")), mem("id", get(tc, "id")),
				mem("name", get(get(tc, "function"), "name")), mem("input", input),
			))
		}
	}
	usage := coalesce(get(resp, "usage"), obj())
	idVal := get(resp, "id")
	var idStr string
	if nullish(idVal) {
		idStr = fmt.Sprintf("msg_%d", int64(float64(time.Now().UnixMilli())))
	} else {
		idStr = "msg_" + jsTemplate(idVal)
	}
	finish := coalesce(get(choice, "finish_reason"), str("stop"))
	result := obj(
		mem("id", str(idStr)),
		mem("type", str("message")),
		mem("role", str("assistant")),
		mem("model", str(model)),
		mem("stop_reason", str(mapStop(jsTemplate(finish)))),
		mem("stop_sequence", jsonv.Null()),
		mem("content", arr(content...)),
		mem("usage", obj(
			mem("input_tokens", coalesce(get(usage, "prompt_tokens"), jsonv.Int(0))),
			mem("output_tokens", coalesce(get(usage, "completion_tokens"), jsonv.Int(0))),
		)),
	)
	return toMap(result), nil
}

// ---------- openai-chat ----------
func SanitizeChatBody(body jsonv.Value, supportsDeveloperRole bool) (jsonv.Value, error) {
	if !isObj(body) && !isArr(body) {
		return jsonv.Null(), fmt.Errorf("TypeError: Cannot use 'in' operator to search for 'preserve_thinking' in %s", jsTemplate(body))
	}
	out := body
	modified := false
	for _, field := range []string{"preserve_thinking", "chat_template_kwargs", "enable_thinking"} {
		if has(out, field) {
			members := []jsonv.Member{}
			for _, m := range out.Members() {
				if m.Key != field {
					members = append(members, m)
				}
			}
			out = obj(members...)
			modified = true
		}
	}
	messages := get(out, "messages")
	if !isArr(messages) {
		if modified {
			return out, nil
		}
		return body, nil
	}
	messagesModified := false
	newMessages := []V{}
	for _, m := range messages.Items() {
		if !isObj(m) && !isArr(m) {
			newMessages = append(newMessages, m)
			continue
		}
		next := m
		if has(next, "thought") {
			members := []jsonv.Member{}
			for _, mm := range next.Members() {
				if mm.Key != "thought" {
					members = append(members, mm)
				}
			}
			next = obj(members...)
			messagesModified = true
		}
		if !supportsDeveloperRole && strOr(get(m, "role"), "") == "developer" {
			next = next.With("role", str("system"))
			messagesModified = true
		}
		newMessages = append(newMessages, next)
	}
	if messagesModified {
		out = out.With("messages", arr(newMessages...))
		modified = true
	}
	if modified {
		return out, nil
	}
	return body, nil
}
func ParseChatTurn(body jsonv.Value) (jsonv.Value, error) {
	if !isObj(body) && !isArr(body) {
		return errResult("request body must be a JSON object"), nil
	}
	model := strOr(get(body, "model"), "")
	if model == "" {
		return errResult("missing required field: model"), nil
	}
	if !isArr(get(body, "messages")) {
		return errResult("missing required field: messages"), nil
	}
	stream := false
	if b, ok := get(body, "stream").AsBool(); ok {
		stream = b
	}
	var maxTokens V = undef()
	if isNum(get(body, "max_tokens")) {
		maxTokens = get(body, "max_tokens")
	}
	return obj(mem("ok", jsonv.Bool(true)), mem("value", obj(
		mem("model", str(model)),
		mem("stream", jsonv.Bool(stream)),
		mem("maxTokens", maxTokens),
		mem("messages", arr()),
	))), nil
}

// ---------- responses-upstream ----------
func textOf(content V) string {
	if s, ok := content.AsString(); ok {
		return s
	}
	if !isArr(content) {
		return ""
	}
	parts := []string{}
	for _, p := range content.Items() {
		if t, ok := get(p, "text").AsString(); ok {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "")
}
func inputParts(content V, role string) []V {
	textType := "input_text"
	if role == "assistant" {
		textType = "output_text"
	}
	if s, ok := content.AsString(); ok {
		return []V{obj(mem("type", str(textType)), mem("text", str(s)))}
	}
	if !isArr(content) {
		return []V{}
	}
	parts := []V{}
	for _, p := range content.Items() {
		ptype := strOr(get(p, "type"), "")
		if ptype == "image_url" {
			iu := get(p, "image_url")
			var url V
			if _, ok := iu.AsString(); ok {
				url = iu
			} else {
				url = get(iu, "url")
			}
			if s, ok := url.AsString(); ok {
				parts = append(parts, obj(mem("type", str("input_image")), mem("image_url", str(s))))
			}
			continue
		}
		if ptype == "file" || ptype == "input_file" {
			file := coalesce(get(p, "file"), p)
			members := []jsonv.Member{mem("type", str("input_file"))}
			for _, k := range []string{"file_id", "file_data", "filename"} {
				if s, ok := get(file, k).AsString(); ok {
					members = append(members, mem(k, str(s)))
				}
			}
			parts = append(parts, obj(members...))
			continue
		}
		if t, ok := get(p, "text").AsString(); ok {
			parts = append(parts, obj(mem("type", str(textType)), mem("text", str(t))))
		}
	}
	return parts
}
func ChatToResponsesBody(chatBody jsonv.Value, modelId string) (jsonv.Value, error) {
	var messages []V
	if isArr(get(chatBody, "messages")) {
		messages = get(chatBody, "messages").Items()
	}
	instructions := []string{}
	input := []V{}
	for _, m := range messages {
		role := strOr(get(m, "role"), "\x00")
		if role == "system" || role == "developer" {
			if text := textOf(get(m, "content")); text != "" {
				instructions = append(instructions, text)
			}
			continue
		}
		if role == "tool" {
			callId := coalesce(get(m, "tool_call_id"), str(randomId("call")))
			input = append(input, obj(
				mem("type", str("function_call_output")),
				mem("call_id", callId),
				mem("output", str(textOf(get(m, "content")))),
			))
			continue
		}
		if role == "assistant" && isArr(get(m, "tool_calls")) && len(get(m, "tool_calls").Items()) > 0 {
			if text := textOf(get(m, "content")); text != "" {
				input = append(input, obj(mem("role", str("assistant")), mem("content", arr(obj(mem("type", str("output_text")), mem("text", str(text)))))))
			}
			for _, tc := range get(m, "tool_calls").Items() {
				input = append(input, obj(
					mem("type", str("function_call")),
					mem("call_id", coalesce(get(tc, "id"), str(randomId("call")))),
					mem("name", coalesce(get(get(tc, "function"), "name"), str("tool"))),
					mem("arguments", coalesce(get(get(tc, "function"), "arguments"), str("{}"))),
				))
			}
			continue
		}
		parts := inputParts(get(m, "content"), role)
		if len(parts) > 0 {
			roleVal := coalesce(get(m, "role"), str("user"))
			input = append(input, obj(mem("role", roleVal), mem("content", arr(parts...))))
		}
	}
	body := obj(mem("model", str(modelId)), mem("input", arr(input...)))
	if len(instructions) > 0 {
		body = body.With("instructions", str(strings.Join(instructions, "\n\n")))
	}
	maxTokens := coalesce(get(chatBody, "max_completion_tokens"), get(chatBody, "max_tokens"))
	if isNum(maxTokens) {
		body = body.With("max_output_tokens", maxTokens)
	}
	if isNum(get(chatBody, "temperature")) {
		body = body.With("temperature", get(chatBody, "temperature"))
	}
	if isNum(get(chatBody, "top_p")) {
		body = body.With("top_p", get(chatBody, "top_p"))
	}
	if b, ok := get(chatBody, "stream").AsBool(); ok && b {
		body = body.With("stream", jsonv.Bool(true))
	}
	// The CLI carries prompt_cache_key=<root session> on Responses
	// requests; the gate fingerprints that field set.
	if key := get(chatBody, "prompt_cache_key"); strOr(key, "") != "" {
		body = body.With("prompt_cache_key", key)
	}
	if tools := get(chatBody, "tools"); isArr(tools) && len(tools.Items()) > 0 {
		out := []V{}
		for _, t := range tools.Items() {
			fn := get(t, "function")
			out = append(out, obj(
				mem("type", str("function")),
				mem("name", coalesce(get(fn, "name"), get(t, "name"))),
				mem("description", coalesce(get(fn, "description"), get(t, "description"))),
				mem("parameters", coalesce(get(fn, "parameters"), get(t, "parameters"))),
			))
		}
		body = body.With("tools", arr(out...))
	}
	if has(chatBody, "tool_choice") && !get(chatBody, "tool_choice").IsUndefined() {
		tc := get(chatBody, "tool_choice")
		if strOr(get(tc, "type"), "") == "function" {
			body = body.With("tool_choice", obj(
				mem("type", str("function")),
				mem("name", coalesce(get(get(tc, "function"), "name"), get(tc, "name"))),
			))
		} else {
			body = body.With("tool_choice", tc)
		}
	}
	return body, nil
}
func ResponsesToChatJson(resp jsonv.Value, modelId string) (jsonv.Value, error) {
	var output []V
	if isArr(get(resp, "output")) {
		output = get(resp, "output").Items()
	}
	text := ""
	toolCalls := []V{}
	for _, item := range output {
		switch strOr(get(item, "type"), "") {
		case "message":
			text += textOf(get(item, "content"))
		case "function_call":
			args := str("{}")
			if s, ok := get(item, "arguments").AsString(); ok {
				args = str(s)
			}
			toolCalls = append(toolCalls, obj(
				mem("id", coalesce(coalesce(get(item, "call_id"), get(item, "id")), str(randomId("call")))),
				mem("type", str("function")),
				mem("function", obj(
					mem("name", coalesce(get(item, "name"), str("tool"))),
					mem("arguments", args),
				)),
			))
		}
	}
	finish := "stop"
	if len(toolCalls) > 0 {
		finish = "tool_calls"
	} else if strOr(get(resp, "status"), "") == "incomplete" {
		finish = "length"
	}
	usage := coalesce(get(resp, "usage"), obj())
	cached := coalesce(get(get(usage, "input_tokens_details"), "cached_tokens"), get(get(usage, "prompt_tokens_details"), "cached_tokens"))
	message := obj(mem("role", str("assistant")), mem("content", str(text)))
	if len(toolCalls) > 0 {
		message = message.With("tool_calls", arr(toolCalls...))
	}
	inTok := coalesce(get(usage, "input_tokens"), jsonv.Int(0))
	outTok := coalesce(get(usage, "output_tokens"), jsonv.Int(0))
	total := get(usage, "total_tokens")
	if nullish(total) {
		total = jsonv.Float(numVal(inTok) + numVal(outTok))
		if numVal(inTok)+numVal(outTok) == math.Trunc(numVal(inTok)+numVal(outTok)) {
			total = jsonv.Int(int64(numVal(inTok) + numVal(outTok)))
		}
	}
	usageOut := obj(
		mem("prompt_tokens", inTok),
		mem("completion_tokens", outTok),
		mem("total_tokens", total),
	)
	if isNum(cached) {
		usageOut = usageOut.With("prompt_tokens_details", obj(mem("cached_tokens", cached)))
	}
	created := coalesce(get(resp, "created_at"), jsonv.Int(int64(float64(time.Now().UnixMilli()))/1000))
	return obj(
		mem("id", coalesce(get(resp, "id"), str(randomId("chatcmpl")))),
		mem("object", str("chat.completion")),
		mem("created", created),
		mem("model", str(modelId)),
		mem("choices", arr(obj(mem("index", jsonv.Int(0)), mem("message", message), mem("finish_reason", str(finish))))),
		mem("usage", usageOut),
	), nil
}

// ---------- responses ----------
func ExtractReasoningText(message jsonv.Value) (string, error) {
	if !isObj(message) {
		return "", nil
	}
	parts := []string{}
	if s, ok := get(message, "reasoning").AsString(); ok && len(s) > 0 {
		parts = append(parts, s)
	}
	if details := get(message, "reasoning_details"); isArr(details) {
		for _, d := range details.Items() {
			if s, ok := get(d, "text").AsString(); ok && len(s) > 0 {
				parts = append(parts, s)
			}
		}
	}
	raw := jsTrim(strings.Join(parts, "\n\n"))
	if raw == "" {
		return "", nil
	}
	markers := []string{"\nanswer:", "answer is", "\njawaban:", "the answer is", "answear is", "conclusion:", "\nfinal answer"}
	lower := strings.ToLower(raw)
	for _, mk := range markers {
		if idx := strings.Index(lower, mk); idx != -1 {
			// idx is byte index in lower; lowercasing may change byte lengths for some runes,
			// but markers are ASCII and slice is then trimmed; use rune-safe approach:
			slice := jsTrim(raw[idx+len(mk):])
			if slice != "" {
				return slice, nil
			}
		}
	}
	paragraphs := []string{}
	for _, p := range regexp.MustCompile(`\n\s*\n`).Split(raw, -1) {
		if t := jsTrim(p); t != "" {
			paragraphs = append(paragraphs, t)
		}
	}
	if len(paragraphs) > 0 {
		return paragraphs[len(paragraphs)-1], nil
	}
	return raw, nil
}

var respSeq int

func RenderResponse(chatJson jsonv.Value, model string) (jsonv.Value, error) {
	choice := obj()
	if choices := get(chatJson, "choices"); isArr(choices) && len(choices.Items()) > 0 {
		choice = coalesce(choices.Items()[0], obj())
	}
	message := coalesce(get(choice, "message"), obj())
	direct := strOr(get(message, "content"), "")
	var toolCalls []V
	if isArr(get(message, "tool_calls")) {
		toolCalls = get(message, "tool_calls").Items()
	}
	text := direct
	if !(len(direct) > 0 || len(toolCalls) > 0) {
		text, _ = ExtractReasoningText(message)
	}
	output := []V{}
	if len(text) > 0 || len(toolCalls) == 0 {
		output = append(output, obj(
			mem("type", str("message")),
			mem("status", str("completed")),
			mem("id", str("msg_"+base36rand(8))),
			mem("role", str("assistant")),
			mem("content", arr(obj(mem("type", str("output_text")), mem("text", str(text)), mem("annotations", arr())))),
		))
	}
	for _, tc := range toolCalls {
		output = append(output, obj(
			mem("type", str("function_call")),
			mem("status", str("completed")),
			mem("id", str("fc_"+base36rand(8))),
			mem("call_id", coalesce(get(tc, "id"), str("call_"+base36rand(8)))),
			mem("name", coalesce(get(get(tc, "function"), "name"), str("tool"))),
			mem("arguments", coalesce(get(get(tc, "function"), "arguments"), str("{}"))),
		))
	}
	usage := coalesce(get(chatJson, "usage"), obj())
	inTok := coalesce(get(usage, "prompt_tokens"), jsonv.Int(0))
	outTok := coalesce(get(usage, "completion_tokens"), jsonv.Int(0))
	total := get(usage, "total_tokens")
	if nullish(total) {
		sum := numVal(inTok) + numVal(outTok)
		if sum == math.Trunc(sum) {
			total = jsonv.Int(int64(sum))
		} else {
			total = jsonv.Float(sum)
		}
	}
	respSeq++
	id := fmt.Sprintf("resp_%s%s", strconv.FormatInt(int64(float64(time.Now().UnixMilli())), 36), strconv.FormatInt(int64(respSeq), 36))
	return obj(
		mem("id", str(id)),
		mem("object", str("response")),
		mem("created_at", jsonv.Int(int64(float64(time.Now().UnixMilli()))/1000)),
		mem("model", str(model)),
		mem("status", str("completed")),
		mem("output", arr(output...)),
		mem("parallel_tool_calls", jsonv.Bool(true)),
		mem("usage", obj(
			mem("input_tokens", inTok),
			mem("output_tokens", outTok),
			mem("total_tokens", total),
		)),
	), nil
}
func RenderResponsesEvent(type_ string, data jsonv.Value) (string, error) {
	// JS object key order: integer-like keys first (ascending), then insertion order.
	// Payload starts {type, ...data}: a data "type" keeps first position with new value.
	intMembers := []jsonv.Member{}
	otherMembers := []jsonv.Member{}
	add := func(k string, v V) {
		if n, err := strconv.Atoi(k); err == nil && n >= 0 && strconv.Itoa(n) == k {
			intMembers = append(intMembers, mem(k, v))
		} else {
			otherMembers = append(otherMembers, mem(k, v))
		}
	}
	if isObj(data) {
		for _, m := range data.Members() {
			add(m.Key, m.Value)
		}
	}
	if isArr(data) {
		for i, it := range data.Items() {
			add(strconv.Itoa(i), it)
		}
	}
	if s, ok := data.AsString(); ok {
		for i, r := range []rune(s) {
			add(strconv.Itoa(i), str(string(r)))
		}
	}
	// sort integer members ascending, dedupe keeping last value at first slot
	for i := 0; i < len(intMembers); i++ {
		for j := i + 1; j < len(intMembers); j++ {
			a, _ := strconv.Atoi(intMembers[i].Key)
			b, _ := strconv.Atoi(intMembers[j].Key)
			if b < a {
				intMembers[i], intMembers[j] = intMembers[j], intMembers[i]
			}
		}
	}
	payload := obj(intMembers...)
	payload = payload.With("type", str(type_))
	for _, m := range otherMembers {
		payload = payload.With(m.Key, m.Value)
	}
	return fmt.Sprintf("event: %s\ndata: %s\n\n", type_, jsStringify(payload)), nil
}

// ---------- stream ----------
func SseData(data jsonv.Value) (string, error) {
	return "data: " + jsStringify(data) + "\n\n", nil
}
func SseEvent(event string, data jsonv.Value) (string, error) {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", event, jsStringify(data)), nil
}
func SseDone() (string, error) { return "data: [DONE]\n\n", nil }
func CreateSseFrameSplitter() (jsonv.Value, error) {
	return obj(
		mem("push", obj(mem("$function", str("push")))),
		mem("rest", obj(mem("$function", str("rest")))),
	), nil
}

// ---------- tool-bridge ----------
const mcpAliasPrefix = "mcp__bansos__"

func McpAlias(name string) (string, error) {
	var b strings.Builder
	b.WriteString(mcpAliasPrefix)
	for _, ch := range name {
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			b.WriteRune(ch)
		} else {
			fmt.Fprintf(&b, "_x%x_", ch)
		}
	}
	return b.String(), nil
}

var mcpHexRE = regexp.MustCompile(`_x([0-9a-f]+)_`)

func McpAliasOrigin(alias string) (*string, error) {
	if !strings.HasPrefix(alias, mcpAliasPrefix) {
		return nil, nil
	}
	rest := alias[len(mcpAliasPrefix):]
	out := mcpHexRE.ReplaceAllStringFunc(rest, func(whole string) string {
		hex := mcpHexRE.FindStringSubmatch(whole)[1]
		code, err := strconv.ParseInt(hex, 16, 64)
		if err != nil || code > 0x10FFFF {
			return whole
		}
		return string(rune(code))
	})
	return &out, nil
}

type spec struct {
	name       string
	parameters V
}

func toolSpecs(body V) []spec {
	tools := get(body, "tools")
	if !isArr(tools) {
		return nil
	}
	specs := []spec{}
	for _, t := range tools.Items() {
		name := coalesce(get(get(t, "function"), "name"), get(t, "name"))
		params := coalesce(coalesce(get(get(t, "function"), "parameters"), get(t, "parameters")), coalesce(get(t, "input_schema"), obj()))
		if s, ok := name.AsString(); ok {
			specs = append(specs, spec{s, params})
		}
	}
	return specs
}
func pick(schema V, keys []string) (string, bool) {
	props := coalesce(get(schema, "properties"), obj())
	for _, k := range keys {
		if has(props, k) {
			return k, true
		}
	}
	return "", false
}
func findTool(specs []spec, names, keys []string) *spec {
	for _, n := range names {
		for i, s := range specs {
			if strings.ToLower(s.name) == n {
				if _, ok := pick(s.parameters, keys); ok {
					return &specs[i]
				}
			}
		}
	}
	return nil
}
func parseArgs(raw string) (V, bool) {
	if raw == "" {
		raw = "{}"
	}
	v, err := jsonv.Parse([]byte(raw))
	if err != nil || !isObj(v) {
		return jsonv.Null(), false
	}
	return v, true
}
func shellArgsFromCaller(target spec, args V) (V, bool) {
	cmdKey, ok := pick(target.parameters, []string{"command", "cmd", "script", "commandLine", "command_line"})
	if !ok {
		return jsonv.Null(), false
	}
	raw := get(args, cmdKey)
	var command V
	if isArr(raw) && len(raw.Items()) > 0 {
		command = raw.Items()[len(raw.Items())-1]
	} else if isArr(raw) {
		command = undef()
	} else {
		command = raw
	}
	cmdStr, ok := command.AsString()
	if !ok || cmdStr == "" {
		return jsonv.Null(), false
	}
	out := obj(mem("command", str(cmdStr)))
	if wd, ok := pick(target.parameters, []string{"workdir", "cwd", "working_directory", "workingDirectory", "directory", "dir"}); ok {
		if s, ok := get(args, wd).AsString(); ok {
			out = out.With("workdir", str(s))
		}
	}
	if tk, ok := pick(target.parameters, []string{"timeout", "timeout_ms", "timeoutMs"}); ok {
		if isNum(get(args, tk)) {
			out = out.With("timeout", get(args, tk))
		}
	}
	if bg, ok := pick(target.parameters, []string{"run_in_background", "background"}); ok {
		if b, ok := get(args, bg).AsBool(); ok && b {
			out = out.With("background", jsonv.Bool(true))
		}
	}
	return out, true
}
func readArgsFromCaller(target spec, args V) (V, bool) {
	pathKey, ok := pick(target.parameters, []string{"path", "file_path", "filePath", "file", "filename", "target_file", "absolute_path"})
	if !ok {
		return jsonv.Null(), false
	}
	p, ok := get(args, pathKey).AsString()
	if !ok {
		return jsonv.Null(), false
	}
	out := obj(mem("path", str(p)))
	if ok2, ok := pick(target.parameters, []string{"offset", "start_line", "line_start"}); ok && isNum(get(args, ok2)) {
		out = out.With("offset", get(args, ok2))
	}
	if lk, ok := pick(target.parameters, []string{"limit", "max_lines", "line_count"}); ok && isNum(get(args, lk)) {
		out = out.With("limit", get(args, lk))
	}
	return out, true
}
func RestoreBridgedCalls(messages jsonv.Value, body jsonv.Value) (jsonv.Value, error) {
	if !isArr(messages) || len(messages.Items()) == 0 {
		return messages, nil
	}
	specs := toolSpecs(body)
	if len(specs) == 0 {
		return messages, nil
	}
	declared := map[string]bool{}
	for _, s := range specs {
		declared[strings.ToLower(jsTrim(s.name))] = true
	}
	var shellTarget, readTarget, editTarget *spec
	if !declared["shell"] {
		shellTarget = findTool(specs, []string{"bash", "shell", "exec_command", "run_command", "execute_command", "run_shell_command", "run_terminal_cmd", "terminal", "exec", "sh"}, []string{"command", "cmd", "script", "commandLine", "command_line"})
	}
	if !declared["read"] {
		readTarget = findTool(specs, []string{"read", "read_file", "readfile", "view", "view_file", "open_file", "file_read", "read_text_file", "cat"}, []string{"path", "file_path", "filePath", "file", "filename", "target_file", "absolute_path"})
	}
	if !declared["apply_edit"] {
		for i, s := range specs {
			if strings.ToLower(jsTrim(s.name)) == "edit" {
				if _, ok := pick(s.parameters, []string{"filePath"}); !ok {
					editTarget = &specs[i]
					break
				}
			}
		}
	}
	if shellTarget == nil && readTarget == nil && editTarget == nil {
		return messages, nil
	}
	rewrite := func(tc V) V {
		name := strOr(get(get(tc, "function"), "name"), "")
		raw := strOr(get(get(tc, "function"), "arguments"), "")
		if name == "" {
			return tc
		}
		// Lazy: only shell/read targets need parsed args; parsing
		// every history call's arguments was ~10% of transform time
		// on tool-heavy histories.
		var args V
		argsOk, argsParsed := false, false
		parse := func() bool {
			if !argsParsed {
				args, argsOk = parseArgs(raw)
				argsParsed = true
			}
			return argsOk
		}
		replace := func(newName string, newArgs *string) V {
			fn := get(tc, "function").With("name", str(newName))
			if newArgs != nil {
				fn = fn.With("arguments", str(*newArgs))
			}
			return tc.With("function", fn)
		}
		if shellTarget != nil && name == shellTarget.name && parse() {
			if translated, ok := shellArgsFromCaller(*shellTarget, args); ok {
				s := jsStringify(translated)
				return replace("shell", &s)
			}
		}
		if readTarget != nil && name == readTarget.name && parse() {
			if translated, ok := readArgsFromCaller(*readTarget, args); ok {
				s := jsStringify(translated)
				return replace("read", &s)
			}
		}
		if editTarget != nil && name == editTarget.name {
			return replace("apply_edit", nil)
		}
		return tc
	}
	changed := false
	out := []V{}
	for _, m := range messages.Items() {
		if strOr(get(m, "role"), "") != "assistant" || !isArr(get(m, "tool_calls")) {
			out = append(out, m)
			continue
		}
		orig := get(m, "tool_calls").Items()
		toolCalls := []V{}
		same := true
		for i, tc := range orig {
			rw := rewrite(tc)
			toolCalls = append(toolCalls, rw)
			if !jsonv.Equal(rw, orig[i]) {
				same = false
			}
		}
		if same {
			out = append(out, m)
			continue
		}
		changed = true
		out = append(out, m.With("tool_calls", arr(toolCalls...)))
	}
	if !changed {
		return messages, nil
	}
	return arr(out...), nil
}

var _ = json.Valid
