package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/plugins"
	"github.com/jamesandrs/bansos-router-go/internal/protocols"
	"github.com/jamesandrs/bansos-router-go/internal/relay"
	"github.com/jamesandrs/bansos-router-go/internal/routing"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/tlsroots"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

// ---- jsonv <-> map bridges ----

// Direct converters: the marshal+parse round trip re-serialized the
// whole chat history several times per request.
func toJSONV(v any) jsonv.Value { return jsonv.FromAny(v) }

func fromJSONV(v jsonv.Value) any { return v.ToAny() }

// callerTools reads only the tools member: converting the whole body
// (history included) just to find declared tools was pure waste.
func callerTools(body map[string]any) *protocols.CallerTools {
	return protocols.CallerToolsFromBody(jsonv.Object(
		jsonv.Member{Key: "tools", Value: toJSONV(body["tools"])}))
}

func mapFromJSONV(v jsonv.Value) map[string]any {
	m, _ := fromJSONV(v).(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// parseResult unwraps the protocols {ok,value}|{ok,error} shape.
func parseResult(v jsonv.Value, err error) (map[string]any, string) {
	if err != nil {
		return nil, err.Error()
	}
	m := mapFromJSONV(v)
	if ok, _ := m["ok"].(bool); !ok {
		msg, _ := m["error"].(string)
		if msg == "" {
			msg = "invalid request"
		}
		return nil, msg
	}
	value, _ := m["value"].(map[string]any)
	return value, ""
}

func strField(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func boolField(m map[string]any, k string) bool {
	b, _ := m[k].(bool)
	return b
}

// ---- max-token clamp (TS clampMaxTokens) ----

const (
	minReasoningMaxTokens = 8192
	reasoningHeadroom     = 4096
)

func clampMaxTokens(body map[string]any, model upstreams.ModelDef) map[string]any {
	if model.MaxTokens <= 0 {
		return body
	}
	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		value, ok := body[field].(float64)
		if !ok || value <= 0 {
			continue
		}
		wanted := value
		if model.Reasoning {
			wanted = math.Max(value+reasoningHeadroom, minReasoningMaxTokens)
		}
		body[field] = math.Min(wanted, float64(model.MaxTokens))
	}
	return body
}

// ---- combos / failover pick ----

func findCombo(combos []routing.Combo, requested string, isReal func(string) bool) *routing.Combo {
	if strings.HasPrefix(requested, "combo/") {
		name := requested[len("combo/"):]
		for i := range combos {
			if strings.EqualFold(combos[i].Name, name) {
				return &combos[i]
			}
		}
		return nil
	}
	if isReal(requested) {
		return nil
	}
	for i := range combos {
		if strings.EqualFold(combos[i].Name, requested) {
			return &combos[i]
		}
	}
	return nil
}

const failoverContextTolerance = 0.9

// pickFailover: closest-context same-shape model on another upstream;
// paid models never fail over (explicit-only).
func (s *Server) pickFailover(origin upstreams.ModelDef, tried map[string]bool, allowed func(upstreams.ModelDef) bool) (upstreams.ModelDef, bool) {
	var best upstreams.ModelDef
	found := false
	bestShort := true
	bestGap := math.Inf(1)
	for _, c := range s.Catalog().Models() {
		if c.ID == origin.ID || c.Paid || tried[c.ID] || !allowed(c) {
			continue
		}
		if c.Source == origin.Source || c.Reasoning != origin.Reasoning {
			continue
		}
		if c.Compat.SupportsDeveloperRole != origin.Compat.SupportsDeveloperRole ||
			c.Compat.SupportsReasoningEffort != origin.Compat.SupportsReasoningEffort {
			continue
		}
		if float64(c.ContextWindow) < float64(origin.ContextWindow)*failoverContextTolerance {
			continue
		}
		short := c.ContextWindow < origin.ContextWindow
		gap := math.Abs(float64(c.ContextWindow - origin.ContextWindow))
		if found {
			if short != bestShort {
				if short {
					continue
				}
			} else if gap != bestGap {
				if gap > bestGap {
					continue
				}
			} else if c.MaxTokens <= best.MaxTokens {
				continue
			}
		}
		best, found, bestShort, bestGap = c, true, short, gap
	}
	return best, found
}

func (s *Server) selectFailover(current upstreams.ModelDef, currentUp upstreams.Upstream,
	tried map[string]bool, cfg config.Config, failoverAllowed bool, status int,
	started time.Time, upstreamErr string, comboQueue []upstreams.ModelDef) (upstreams.ModelDef, bool) {
	if !failoverAllowed {
		fields := map[string]any{"model": current.ID, "upstream": currentUp.ID(),
			"status": status, "durationMs": time.Since(started).Milliseconds(),
			"failoverBlocked": true}
		if upstreamErr != "" {
			fields["upstreamError"] = upstreamErr
		}
		s.logWarn("upstream rejected", fields)
		return upstreams.ModelDef{}, false
	}
	cat := s.Catalog()
	usable := func(c upstreams.ModelDef) bool {
		up := cat.UpstreamBySource(c.Source)
		return up != nil && cfg.Security.UpstreamAllowed(up.ID())
	}
	// a combo is the user's ordered list: follow it exactly, paid included
	if len(comboQueue) > 0 {
		for _, c := range comboQueue {
			if tried[c.ID] || cat.IsCoolingDown(c.ID) {
				continue
			}
			if usable(c) {
				return c, true
			}
		}
		return upstreams.ModelDef{}, false
	}
	return s.pickFailover(current, tried, func(c upstreams.ModelDef) bool {
		return !cat.IsCoolingDown(c.ID) && usable(c)
	})
}

// ---- retry-after parsing ----

func parseRetryAfterMs(header string) (int64, bool) {
	if header == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(strings.TrimSpace(header), 64); err == nil {
		if secs > 0 {
			return int64(secs * 1000), true
		}
		return 0, false
	}
	if at, err := http.ParseTime(header); err == nil {
		if d := time.Until(at).Milliseconds(); d > 0 {
			return d, true
		}
	}
	return 0, false
}

var retryAfterMsgRE = regexp.MustCompile(`(?i)retry (?:after|in) (\d+(?:\.\d+)?) ?(s|sec|seconds?|ms|m|min|minutes?)\b`)

func retryAfterFromMessage(msg string) (int64, bool) {
	m := retryAfterMsgRE.FindStringSubmatch(msg)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	unit := strings.ToLower(m[2])
	switch {
	case unit == "ms":
		return int64(n), true
	case strings.HasPrefix(unit, "m"):
		return int64(n * 60_000), true
	default:
		return int64(n * 1000), true
	}
}

func retryAfterMs(h http.Header, msg string) (int64, bool) {
	if ms, ok := parseRetryAfterMs(h.Get("Retry-After")); ok {
		return ms, true
	}
	if n, err := strconv.ParseFloat(h.Get("Retry-After-Ms"), 64); err == nil && n > 0 {
		return int64(n), true
	}
	if msg != "" {
		return retryAfterFromMessage(msg)
	}
	return 0, false
}

// ---- capability sniffing ----

var (
	gateToolsetRE      = regexp.MustCompile(`(?i)free usage limit`)
	visionUnsupported  = regexp.MustCompile(`(?i)(does not|doesn't|not) support(s)? (vision|image|images|image input|multimodal)|image input is not supported`)
	toolsUnsupportedRE = regexp.MustCompile(`(?i)(does not|doesn't|not) support(s)? (tools|tool use|tool calls|function calling)|support tool use`)
)

func declaredToolNames(body map[string]any) map[string]bool {
	names := map[string]bool{}
	tools, _ := body["tools"].([]any)
	for _, t := range tools {
		tm, _ := t.(map[string]any)
		if fn, ok := tm["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok {
				names[n] = true
			}
		} else if n, ok := tm["name"].(string); ok {
			names[n] = true
		}
	}
	return names
}

func hasImageInput(body map[string]any) bool {
	messages, _ := body["messages"].([]any)
	for _, m := range messages {
		mm, _ := m.(map[string]any)
		parts, _ := mm["content"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			switch pm["type"] {
			case "image_url", "input_image", "image":
				return true
			}
		}
	}
	return false
}

func sseErrorMessage(v any) string {
	obj, _ := v.(map[string]any)
	if obj == nil {
		return ""
	}
	if e, ok := obj["error"]; ok && e != nil {
		if em, ok := e.(map[string]any); ok {
			if msg, ok := em["message"].(string); ok {
				return msg
			}
		}
		return fmt.Sprint(e)
	}
	if _, ok := obj["choices"]; ok {
		return ""
	}
	switch obj["type"] {
	case "error":
		if msg, ok := obj["message"].(string); ok {
			return msg
		}
		return "upstream stream error"
	case "response.failed":
		if resp, ok := obj["response"].(map[string]any); ok {
			if em, ok := resp["error"].(map[string]any); ok {
				if msg, ok := em["message"].(string); ok {
					return msg
				}
			}
		}
		return "upstream response failed"
	}
	return ""
}

// ---- SSE frame reading / peek ----

// readFrames splits an SSE stream into frames (blank-line separated).
//
// Zen may end a stream with `data: [DONE]` and NO trailing newline,
// keeping the (chunked) connection open with no terminator, so a
// line-oriented read blocks forever after the finish_reason frame.
// Reads therefore happen on a goroutine: complete lines are handled
// as before, and a buffered partial line that is exactly the [DONE]
// sentinel is emitted once the stream goes idle briefly (200ms with
// no new bytes), without waiting for a newline or EOF.
func readFrames(r io.Reader, fn func(frame string) bool) error {
	type chunk struct {
		data []byte
		err  error
	}
	ch := make(chan chunk, 16)
	done := make(chan struct{})
	defer close(done)
	go func() {
		buf := make([]byte, 32768)
		for {
			n, err := r.Read(buf)
			var data []byte
			if n > 0 {
				data = append([]byte{}, buf[:n]...)
			}
			if n > 0 || err != nil {
				select {
				case ch <- chunk{data: data, err: err}:
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var frame strings.Builder
	var buf []byte // bytes not yet terminated by '\n'
	finished := false

	// emitLine folds one complete line into the current frame.
	// Returns true when reading should stop.
	emitLine := func(line string) bool {
		trimmed := strings.TrimRight(line, "\r")
		if trimmed == "" {
			if frame.Len() > 0 {
				f := frame.String()
				if strings.Contains(f, `"finish_reason":"`) || strings.Contains(f, `"finish_reason": "`) {
					finished = true
				}
				cont := fn(f)
				frame.Reset()
				return !cont
			}
			return false
		}
		frame.WriteString(trimmed)
		frame.WriteString("\n")
		// [DONE] without trailing blank line, connection kept
		// open: emit immediately.
		if trimmed == "data: [DONE]" || trimmed == "data:[DONE]" {
			fn(frame.String())
			return true
		}
		return false
	}
	partialDone := func() bool {
		t := bytes.TrimRight(buf, "\r")
		return string(t) == "data: [DONE]" || string(t) == "data:[DONE]"
	}

	var idle *time.Timer
	var idleC <-chan time.Time
	armIdle := func() {
		if idle != nil {
			idle.Stop()
		}
		idle, idleC = nil, nil
		if partialDone() {
			idle = time.NewTimer(200 * time.Millisecond)
			idleC = idle.C
		} else if finished || bytes.Contains(buf, []byte(`"finish_reason":"`)) || bytes.Contains(buf, []byte(`"finish_reason": "`)) {
			// Upstream sent finish_reason but no [DONE]/EOF and
			// keeps connection open: end after brief idle
			// (usage frame, if any, arrives immediately).
			idle = time.NewTimer(2500 * time.Millisecond)
			idleC = idle.C
		}
	}
	defer func() {
		if idle != nil {
			idle.Stop()
		}
	}()

	for {
		select {
		case <-idleC:
			if partialDone() {
				frame.Write(bytes.TrimRight(buf, "\r"))
				frame.WriteString("\n")
				fn(frame.String())
			} else {
				if len(buf) > 0 {
					frame.Write(bytes.TrimRight(buf, "\r"))
					frame.WriteString("\n")
				}
				if frame.Len() > 0 {
					fn(frame.String())
				}
			}
			return nil
		case c := <-ch:
			if len(c.data) > 0 {
				buf = append(buf, c.data...)
				for {
					i := bytes.IndexByte(buf, '\n')
					if i < 0 {
						break
					}
					line := string(buf[:i])
					buf = buf[i+1:]
					if emitLine(line) {
						return nil
					}
				}
				if len(buf) == 0 {
					buf = buf[:0]
				}
				armIdle()
			}
			if c.err != nil {
				if len(buf) > 0 {
					frame.Write(bytes.TrimRight(buf, "\r"))
					frame.WriteString("\n")
					buf = buf[:0]
				}
				if frame.Len() > 0 {
					fn(frame.String())
				}
				if c.err == io.EOF {
					return nil
				}
				return c.err
			}
		}
	}
}

func frameData(frame string) (string, bool) {
	for _, line := range strings.Split(frame, "\n") {
		if strings.HasPrefix(line, "data:") {
			return strings.TrimSpace(line[5:]), true
		}
	}
	return "", false
}

type chanReader struct {
	ch  chan chunkMsg
	buf []byte
	err error
}
type chunkMsg struct {
	data []byte
	err  error
}

func (c *chanReader) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		msg, ok := <-c.ch
		if !ok {
			return 0, io.EOF
		}
		c.buf, c.err = msg.data, msg.err
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

type replayBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayBody) Close() error { return b.closer.Close() }

// peekStreamError: some upstreams answer 200 then put the failure in the
// first SSE frame. Reads ahead (64KiB / 5s) and replays what it took.
func peekStreamError(res *http.Response) (*http.Response, string) {
	if res.Body == nil || strings.Contains(res.Header.Get("Content-Type"), "json") {
		return res, ""
	}
	ch := make(chan chunkMsg, 4)
	origBody := res.Body
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := origBody.Read(buf)
			if n > 0 {
				ch <- chunkMsg{data: append([]byte{}, buf[:n]...)}
			}
			if err != nil {
				ch <- chunkMsg{err: err}
				close(ch)
				return
			}
		}
	}()
	var taken []byte
	var pending *chunkMsg
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	scanned := 0
	done := false
scan:
	for len(taken) < 65536 && !done {
		select {
		case msg, ok := <-ch:
			if !ok {
				done = true
				break
			}
			if msg.err != nil {
				pending = &msg
				done = true
			}
			taken = append(taken, msg.data...)
		case <-deadline.C:
			break scan
		}
		text := strings.ReplaceAll(string(taken), "\r\n", "\n")
		for {
			end := strings.Index(text[scanned:], "\n\n")
			if end < 0 {
				break
			}
			frame := text[scanned : scanned+end]
			scanned += end + 2
			data, ok := frameData(frame)
			if !ok || data == "" {
				continue
			}
			if data == "[DONE]" {
				break scan
			}
			var v any
			if json.Unmarshal([]byte(data), &v) != nil {
				break scan
			}
			if msg := sseErrorMessage(v); msg != "" {
				_ = res.Body.Close()
				return res, msg
			}
			if obj, ok := v.(map[string]any); ok {
				if _, has := obj["choices"]; has {
					break scan
				}
				if _, has := obj["type"].(string); has {
					break scan
				}
			}
		}
	}
	rest := &chanReader{ch: ch}
	if pending != nil {
		rest.err = pending.err
	}
	res.Body = &replayBody{Reader: io.MultiReader(bytes.NewReader(taken), rest), closer: origBody}
	return res, ""
}

// streamToChatResponse collapses a forced-stream SSE reply into one
// chat.completion JSON body (TS streamToChatResponse): declared calls
// get their arguments renamed back, injected calls are bridged onto the
// caller's tools, and unbridgeable undeclared calls are dropped. tools
// is nil when the caller declared none, so every call drops.
func streamToChatResponse(res *http.Response, modelID string, tools *protocols.CallerTools) *http.Response {
	if res.Body == nil {
		return res
	}
	text, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	mk := func(status int, payload []byte) *http.Response {
		return &http.Response{StatusCode: status,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(payload))}
	}
	if strings.HasPrefix(strings.TrimSpace(string(text)), "{") {
		return mk(res.StatusCode, text)
	}
	var content, reasoning strings.Builder
	finish := "stop"
	var usage any
	streamErr := ""
	type call struct {
		id, name string
		args     strings.Builder
	}
	calls := map[int]*call{}
	_ = readFrames(bytes.NewReader(text), func(frame string) bool {
		data, ok := frameData(frame)
		if !ok || data == "[DONE]" {
			return data != "[DONE]"
		}
		var v map[string]any
		if json.Unmarshal([]byte(data), &v) != nil {
			return true
		}
		if streamErr == "" {
			streamErr = sseErrorMessage(v)
		}
		if u, ok := v["usage"]; ok && u != nil {
			usage = u
		}
		choices, _ := v["choices"].([]any)
		if len(choices) == 0 {
			return true
		}
		choice, _ := choices[0].(map[string]any)
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			finish = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok {
			content.WriteString(c)
		}
		if r, ok := delta["reasoning"].(string); ok && r != "" {
			reasoning.WriteString(r)
		} else if r, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(r)
		}
		tcs, _ := delta["tool_calls"].([]any)
		for _, t := range tcs {
			tm, _ := t.(map[string]any)
			idx := 0
			if n, ok := tm["index"].(float64); ok {
				idx = int(n)
			}
			slot := calls[idx]
			if slot == nil {
				slot = &call{}
				calls[idx] = slot
			}
			if id, ok := tm["id"].(string); ok {
				slot.id = id
			}
			if fn, ok := tm["function"].(map[string]any); ok {
				if n, ok := fn["name"].(string); ok {
					slot.name = n
				}
				if a, ok := fn["arguments"].(string); ok {
					slot.args.WriteString(a)
				}
			}
		}
		return true
	})
	idxs := make([]int, 0, len(calls))
	for i := range calls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	toolCalls := []any{}
	for _, i := range idxs {
		c := calls[i]
		if c.name == "" {
			continue
		}
		id := c.id
		if id == "" {
			id = fmt.Sprintf("call_%d", time.Now().UnixNano()%1_000_000_000)
		}
		args := c.args.String()
		if args == "" {
			args = "{}"
		}
		var fn *protocols.TranslatedCall
		if tools.Has(c.name) {
			fn = tools.OwnArgs(c.name, args)
			if fn == nil {
				fn = &protocols.TranslatedCall{Name: c.name, Arguments: args}
			}
		} else if bridge := tools.Bridge(c.name); bridge != nil {
			fn = bridge(args, id)
		}
		if fn == nil {
			continue
		}
		toolCalls = append(toolCalls, map[string]any{"id": id, "type": "function",
			"function": map[string]any{"name": fn.Name, "arguments": fn.Arguments}})
	}
	if len(toolCalls) == 0 && finish == "tool_calls" {
		finish = "stop"
	}
	if streamErr != "" && content.Len() == 0 && reasoning.Len() == 0 && len(toolCalls) == 0 {
		payload, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": streamErr, "type": "upstream_error"}})
		return mk(502, payload)
	}
	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		// TS: reasoning_content when some calls were filtered out
		key := "reasoning"
		if len(toolCalls) < len(calls) {
			key = "reasoning_content"
		}
		message[key] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	out := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()%1_000_000_000_000),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelID,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
	}
	if usage != nil {
		out["usage"] = usage
	}
	payload, _ := json.Marshal(out)
	return mk(res.StatusCode, payload)
}

// ---- the forward pipeline ----

type forwardError struct {
	status      int
	message     string
	typ         string
	secretTypes []string
	// retryAfterMs is the upstream/cooldown wait when known; the
	// client schema caps the Retry-After header at 60s so harnesses
	// like omp wake, re-ask, and land on a fallback instead of
	// sleeping through a 30-minute provider park or aborting.
	retryAfterMs int64
}

// clientError maps an internal forward failure to the schema clients
// act on. Provider-side deactivation (401/403 refusal, 429 park,
// 5xx, unavailable model) must never reach the client as 401/403:
// omp and OpenAI-SDK clients treat those as fatal auth errors and
// end the session, while 429/503 + Retry-After + x-should-retry is
// the continue-and-retry contract. Only genuine client/config
// errors (unknown model, capability, security policy, paid-model
// auth) keep their status.
func (fe *forwardError) clientError() (status int, typ, code string, retryAfterSec int, retryable bool) {
	retryAfterSec = int((fe.retryAfterMs + 999) / 1000)
	switch {
	case fe.typ == "security_policy_error":
		return fe.status, "invalid_request_error", "security_policy_error", 0, false
	case fe.typ == "authentication_error":
		return fe.status, "authentication_error", "authentication_error", 0, false
	case fe.status == 429:
		if retryAfterSec <= 0 {
			retryAfterSec = 60
		}
		return 429, "rate_limit_error", "rate_limit_exceeded", min(retryAfterSec, 60), true
	case fe.status == 401 || fe.status == 403 || fe.status == 404:
		if retryAfterSec <= 0 {
			retryAfterSec = 30
		}
		return 503, "server_error", "provider_unavailable", min(retryAfterSec, 60), true
	case fe.status >= 500:
		if retryAfterSec <= 0 {
			retryAfterSec = 5
		}
		return fe.status, "server_error", "upstream_error", min(retryAfterSec, 60), true
	case fe.status == 400 && strings.HasPrefix(fe.message, "unknown model"):
		return 400, "invalid_request_error", "model_not_found", 0, false
	default:
		return fe.status, "invalid_request_error", "invalid_request_error", 0, false
	}
}

func (fe *forwardError) retryHeaders() map[string]string {
	_, _, _, retryAfterSec, retryable := fe.clientError()
	headers := map[string]string{"x-should-retry": "false", "x-bansos-retryable": "false"}
	if retryable {
		headers["x-should-retry"] = "true"
		headers["x-bansos-retryable"] = "true"
		if retryAfterSec > 0 {
			headers["Retry-After"] = strconv.Itoa(retryAfterSec)
		}
	}
	return headers
}

type forwardResult struct {
	res      *http.Response
	model    upstreams.ModelDef
	upstream upstreams.Upstream
}

const maxFailoverRetries = 2

func isExternalUpstream(up upstreams.Upstream) bool {
	u, err := url.Parse(up.ChatURL())
	if err != nil {
		return true
	}
	return !isLoopbackHost(u.Hostname())
}

// forward resolves the model/combo, applies plugins, then tries
// same-model retry (429/5xx, Retry-After/backoff within budget) and
// failover (combo order, else closest-shape pick) per TS runChatForward.
func (s *Server) forward(r *http.Request, requested string, body map[string]any) (*forwardResult, *forwardError) {
	cfg := s.Config()
	cat := s.Catalog()
	ctx := r.Context()

	if !plugins.OptedOut(map[string][]string(r.Header)) {
		res := plugins.Apply(body, cfg.Plugins)
		if len(res.Applied) > 0 {
			body = res.Body
			fields := map[string]any{"plugins": strings.Join(res.Applied, ",")}
			if res.SavedChars > 0 {
				fields["savedChars"] = res.SavedChars
			}
			s.logInfo("plugins applied", fields)
		}
	}

	combo := findCombo(cfg.Combos, requested, func(id string) bool {
		_, ok := cat.Resolve(id)
		return ok
	})
	comboQueue := []upstreams.ModelDef{}
	if combo != nil {
		seen := map[string]bool{}
		for _, id := range combo.Models {
			if m, ok := cat.Resolve(id); ok && !seen[m.ID] {
				seen[m.ID] = true
				comboQueue = append(comboQueue, m)
			}
		}
		if len(comboQueue) == 0 {
			return nil, &forwardError{status: 400, message: fmt.Sprintf(
				"combo %q has no available models (tried: %s)", combo.Name, strings.Join(combo.Models, ", "))}
		}
	}
	var model upstreams.ModelDef
	if len(comboQueue) > 0 {
		model = comboQueue[0]
	} else if m, ok := cat.Resolve(requested); ok {
		model = m
	} else {
		return nil, &forwardError{status: 400, message: "unknown model: " + requested}
	}
	upstream := cat.UpstreamBySource(model.Source)
	if upstream == nil {
		return nil, &forwardError{status: 502, message: "no upstream for source: " + model.Source}
	}

	started := time.Now()
	failoverAllowed := r.Header.Get("x-bansos-no-failover") != "1" &&
		cfg.Security.CrossProviderFailoverAllowed()
	tried := map[string]bool{model.ID: true}
	current, currentUp := model, upstream
	var transient *forwardError
	needsTools := len(declaredToolNames(body)) > 0
	needsVision := hasImageInput(body)
	incapable := func(m upstreams.ModelDef) bool {
		return (needsTools && m.SupportsTools != nil && !*m.SupportsTools) ||
			(needsVision && !hasImage(m))
	}
	for _, m := range cat.Models() {
		if incapable(m) {
			tried[m.ID] = true
		}
	}
	advance := func(next upstreams.ModelDef) {
		tried[next.ID] = true
		current = next
		currentUp = cat.UpstreamBySource(next.Source)
	}
	if failoverAllowed && incapable(current) {
		what := "tool calls"
		if needsVision && !hasImage(current) {
			what = "image input"
		}
		transient = &forwardError{status: 400, message: fmt.Sprintf(
			"model %s does not support %s", current.ID, what)}
		if next, ok := s.selectFailover(current, currentUp, tried, cfg, true, 400, started, transient.message, comboQueue); ok {
			advance(next)
		}
	}
	if failoverAllowed && cat.IsCoolingDown(current.ID) && current.ID == model.ID {
		transient = &forwardError{status: 429, message: "model is cooling down after a recent rate limit; retry shortly or pick another model", retryAfterMs: cat.CooldownRemainingMs(current.ID)}
		if next, ok := s.selectFailover(current, currentUp, tried, cfg, true, 429, started, "", comboQueue); ok {
			advance(next)
		}
	}

	callerTools := callerTools(body)
	relayState := loadRelayState()
	send := func(outURL string, headers http.Header, payload []byte, variant int, fresh bool) (*http.Response, error) {
		if err := currentUp.Pace(ctx, current); err != nil {
			return nil, err
		}
		// Direct Zen goes over the raw ordered transport (Node
		// header order/casing); its Match delegates the relay URL
		// to the stock transport, so relay egress is unchanged and
		// only the direct/fallback opencode.ai request is raw.
		client := s.client
		reqCtx := ctx
		if currentUp.ID() == "zen" {
			reqCtx = tlsroots.WithZenFingerprint(ctx, variant, fresh)
			if s.zenClient != nil {
				client = s.zenClient
			}
		}
		// relay egress (TS relayFetch): strict security and upstreams
		// with relayAllowed=false (local, ovh) always go direct
		return relay.Fetch(reqCtx, client,
			relay.State{Enabled: relayState.Enabled, URL: relayState.URL},
			"POST", outURL, headers, payload,
			cfg.Security.RelayAllowed() && currentUp.RelayAllowed())
	}

	// One Zen fingerprint-rotation budget per client request, shared
	// across inline retries, backoff retries, and failover attempts.
	zenRotations := 0
	zenVariant := 0
	zenFresh := false
	zenFreeAuth := func(h http.Header) bool {
		v := h["authorization"]
		return len(v) == 1 && v[0] == "Bearer public"
	}

	maxAttempts := max(maxFailoverRetries, len(comboQueue)-1)
	for attempt := 0; attempt <= maxAttempts; attempt++ {
		if current.ID != model.ID || attempt > 0 {
			fields := map[string]any{"from": model.ID, "to": current.ID,
				"fromUpstream": upstream.ID(),
				"durationMs":   time.Since(started).Milliseconds(), "attempt": attempt}
			if transient != nil {
				fields["status"] = transient.status
			}
			s.logWarn("upstream rejected - fallback used", fields)
		}
		if !cfg.Security.UpstreamAllowed(currentUp.ID()) {
			s.logWarn("upstream blocked by strict security policy", map[string]any{
				"model": current.ID, "upstream": currentUp.ID(), "status": 403,
				"durationMs": time.Since(started).Milliseconds(), "failoverBlocked": true})
			msg := fmt.Sprintf("upstream %q is not allowed by strict security policy", currentUp.ID())
			if len(cfg.Security.AllowedUpstreams) == 0 {
				msg = "strict security mode blocks external LLM requests until security.allowedUpstreams explicitly permits a provider"
			}
			return nil, &forwardError{status: 403, typ: "security_policy_error", message: msg}
		}

		headers := http.Header{"Content-Type": {"application/json"}}
		for k, v := range currentUp.RequestHeaders(&current, r.Header) {
			headers.Set(k, v)
		}
		if currentUp.ID() == "zen" {
			// Bun fetch accept headers (raw transport reorders/cases);
			// Go canonicalizes (X-Opencode-Session) and sends neither.
			lower := http.Header{}
			for k, vs := range headers {
				lower[strings.ToLower(k)] = vs
			}
			lower["accept"] = []string{"*/*"}
			lower["accept-encoding"] = []string{"gzip, deflate"}
			headers = lower
		}
		responsesWire := current.WireAPI == "responses" && currentUp.ResponsesURL() != ""
		outURL := currentUp.ChatURL()
		if responsesWire {
			outURL = currentUp.ResponsesURL()
		}
		attemptBody := map[string]any{}
		for k, v := range body {
			attemptBody[k] = v
		}
		attemptBody["model"] = current.ID
		attemptBody = clampMaxTokens(attemptBody, current)
		transformed := currentUp.TransformRequestBody(attemptBody, current)
		if transformed == nil {
			transformed = attemptBody
		}
		if currentUp.ID() == "zen" && responsesWire {
			// CLI Responses requests carry prompt_cache_key=<session>;
			// rotation refreshes it with the new session below.
			if session := headers.Get("x-opencode-session"); session != "" {
				transformed["prompt_cache_key"] = session
			}
		}
		encode := func(b map[string]any) []byte {
			if responsesWire {
				// feed caller-ordered bytes so jsonv preserves order
				// into ChatToResponsesBody's construction
				ordered := orderedMarshalWithOrder(b, bodyKeyOrder(r), int(r.ContentLength))
				if parsed, perr := jsonv.Parse(ordered); perr == nil {
					if v, err := protocols.ChatToResponsesBody(parsed, current.ID); err == nil {
						return []byte(v.String())
					}
				}
			}
			if currentUp.ID() == "zen" {
				return orderedMarshalWithOrder(b, bodyKeyOrder(r), int(r.ContentLength))
			}
			data, _ := json.Marshal(b)
			return data
		}
		outbound := encode(transformed)

		if cfg.Security.Strict() && isExternalUpstream(currentUp) {
			scan := security.Scan(string(outbound))
			if scan.Blocked && cfg.Security.DLP == "redact" {
				if red := security.Redact(string(outbound)); red != nil {
					outbound = []byte(red.Body)
					s.logWarn("secret guard redacted request", map[string]any{
						"model": current.ID, "upstream": currentUp.ID(),
						"dlpRedacted": true, "redactions": red.Count,
						"secretTypes": red.SecretTypes})
				}
			} else if scan.Blocked {
				s.logWarn("request blocked by secret guard", map[string]any{
					"model": current.ID, "upstream": currentUp.ID(), "status": 422,
					"durationMs": time.Since(started).Milliseconds(),
					"dlpBlocked": true, "secretTypes": scan.SecretTypes})
				return nil, &forwardError{status: 422, typ: "security_policy_error",
					message: "request blocked by secret guard", secretTypes: scan.SecretTypes}
			}
		}

		if currentUp.ID() == "zen" {
			if zenRotations == 0 {
				zenVariant = upstreams.ZenFingerprintVariant()
			}
			zenFresh = zenRotations > 0 || zenVariant != 0
			s.logWarn("zen attempt", map[string]any{"model": current.ID, "url": outURL, "bytes": len(outbound)})
		}
		zenVariantArg, zenFreshArg := 0, false
		if currentUp.ID() == "zen" {
			zenVariantArg, zenFreshArg = zenVariant, zenFresh
		}
		upRes, err := send(outURL, headers, outbound, zenVariantArg, zenFreshArg)
		if err != nil {
			s.logWarn("upstream send failed", map[string]any{
				"model": current.ID, "upstream": currentUp.ID(), "url": outURL,
				"durationMs": time.Since(started).Milliseconds(), "error": err.Error()})
			transient = &forwardError{status: 502, message: "upstream request failed: " + err.Error()}
			next, ok := s.selectFailover(current, currentUp, tried, cfg, failoverAllowed, 502, started, err.Error(), comboQueue)
			if !ok {
				break
			}
			advance(next)
			continue
		}

		// Zen 429 (free tier only): resend the same turn under a fresh
		// fingerprint, up to 3 rotations. Non-Zen 429 on an
		// unrecognised tool vocabulary: resend once shaped.
		if upRes.StatusCode == 429 {
			peek, _ := io.ReadAll(io.LimitReader(upRes.Body, 1<<20))
			rest, _ := io.ReadAll(upRes.Body)
			_ = upRes.Body.Close()
			upRes.Body = io.NopCloser(bytes.NewReader(append(peek, rest...)))
			if currentUp.ID() == "zen" && zenFreeAuth(headers) && !upstreams.ZenRotationDisabled() {
				for upRes.StatusCode == 429 && zenRotations < 3 &&
					!upstreams.ZenRotationDisabled() &&
					upRes.Header.Get("x-should-retry") != "false" {
					headers, zenVariant = upstreams.RotateZenFingerprint(headers)
					zenFresh = true
					zenRotations++
					// Reshape only on the final rotation: earlier verdicts
					// are about the session budget, and stripping caller
					// tools there loses the turn for nothing.
					payload := transformed
					if zenRotations >= 3 {
						if shaped := currentUp.RetryShape(transformed, current); shaped != nil {
							payload = shaped
						}
					}
					if responsesWire {
						if session := headers.Get("x-opencode-session"); session != "" {
							payload["prompt_cache_key"] = session
						}
					}
					outbound = encode(payload)
					s.logWarn("zen 429, rotated fingerprint and retrying",
						map[string]any{"model": current.ID, "upstream": currentUp.ID(),
							"status": 429, "rotation": zenRotations, "variant": zenVariant})
					res2, err2 := send(outURL, headers, outbound, zenVariant, zenFresh)
					if err2 != nil {
						upRes = &http.Response{StatusCode: 502, Header: http.Header{},
							Body: io.NopCloser(bytes.NewReader(nil))}
						break
					}
					upRes = res2
					if upRes.StatusCode == 429 {
						peek2, _ := io.ReadAll(io.LimitReader(upRes.Body, 1<<20))
						rest2, _ := io.ReadAll(upRes.Body)
						_ = upRes.Body.Close()
						upRes.Body = io.NopCloser(bytes.NewReader(append(peek2, rest2...)))
					}
				}
			} else if currentUp.ID() != "zen" && gateToolsetRE.Match(peek) {
				if shaped := currentUp.RetryShape(transformed, current); shaped != nil {
					s.logWarn("upstream rejected the tool set, retrying with its own vocabulary",
						map[string]any{"model": current.ID, "upstream": currentUp.ID(), "status": 429})
					if res2, err2 := send(outURL, headers, encode(shaped), 0, false); err2 == nil {
						upRes = res2
					} else {
						upRes = &http.Response{StatusCode: 502, Header: http.Header{},
							Body: io.NopCloser(bytes.NewReader(nil))}
					}
				}
			}
		}

		// same-model retry on 429/5xx within the total wait budget
		var waitedMs int64
		for retry := 0; retry < cfg.Retry.MaxRetries; retry++ {
			retryable := failoverAllowed &&
				(upRes.StatusCode == 429 || upRes.StatusCode >= 500) &&
				upRes.Header.Get("x-should-retry") != "false"
			if !retryable {
				break
			}
			retryMs, ok := retryAfterMs(upRes.Header, "")
			if !ok {
				retryMs = min(int64(1000)<<retry, 8000)
			}
			if waitedMs+retryMs > int64(cfg.Retry.MaxTimeoutSeconds)*1000 {
				break
			}
			s.logWarn("upstream transient failure, retrying same model after backoff",
				map[string]any{"model": current.ID, "upstream": currentUp.ID(),
					"status": upRes.StatusCode, "retry": retry + 1,
					"maxRetries": cfg.Retry.MaxRetries, "retryMs": retryMs})
			_, _ = io.Copy(io.Discard, upRes.Body)
			_ = upRes.Body.Close()
			wait := max(retryMs, 250)
			select {
			case <-time.After(time.Duration(wait) * time.Millisecond):
			case <-ctx.Done():
				return nil, &forwardError{status: 502, message: "upstream request failed"}
			}
			waitedMs += retryMs
			if currentUp.ID() == "zen" && upRes.StatusCode == 429 && zenRotations < 3 &&
				!upstreams.ZenRotationDisabled() && zenFreeAuth(headers) {
				headers, zenVariant = upstreams.RotateZenFingerprint(headers)
				zenFresh = true
				zenRotations++
				payload := transformed
				if zenRotations >= 3 {
					if shaped := currentUp.RetryShape(transformed, current); shaped != nil {
						payload = shaped
					}
				}
				if responsesWire {
					if session := headers.Get("x-opencode-session"); session != "" {
						payload["prompt_cache_key"] = session
					}
				}
				outbound = encode(payload)
			}
			zenVariantArg, zenFreshArg := 0, false
			if currentUp.ID() == "zen" {
				zenVariantArg, zenFreshArg = zenVariant, zenFresh
			}
			res2, err2 := send(outURL, headers, outbound, zenVariantArg, zenFreshArg)
			if err2 != nil {
				upRes = &http.Response{StatusCode: 502, Header: http.Header{},
					Body: io.NopCloser(bytes.NewReader(nil))}
				break
			}
			upRes = res2
		}

		if upRes.StatusCode >= 400 {
			text, _ := io.ReadAll(upRes.Body)
			_ = upRes.Body.Close()
			errMsg := fmt.Sprintf("upstream returned HTTP %d", upRes.StatusCode)
			errCode := ""
			var ej map[string]any
			if json.Unmarshal(text, &ej) == nil {
				if em, ok := ej["error"].(map[string]any); ok {
					errCode, _ = em["code"].(string)
				}
				if errCode == "" {
					errCode, _ = ej["error_type"].(string)
				}
				if !cfg.Security.Strict() {
					if em, ok := ej["error"].(map[string]any); ok {
						if m, ok := em["message"].(string); ok {
							errMsg = m
						}
					} else if m, ok := ej["message"].(string); ok {
						errMsg = m
					} else if len(text) > 0 {
						errMsg = string(text[:min(len(text), 256)])
					}
				}
			} else if !cfg.Security.Strict() && len(text) > 0 {
				errMsg = string(text[:min(len(text), 256)])
			}
			if errCode == "PAID_MODEL_AUTH_REQUIRED" {
				s.logWarn("upstream rejected", map[string]any{"model": current.ID,
					"upstream": currentUp.ID(), "status": upRes.StatusCode,
					"durationMs": time.Since(started).Milliseconds(), "upstreamError": errMsg})
				return nil, &forwardError{status: 401, typ: "authentication_error", message: fmt.Sprintf(
					"%s is a paid %s model and needs a signed-in account with credits or a BYOK route "+
						"(set KILO_API_KEY, or kiloApiKey + kiloModels in ~/.bansos/config.json, then restart). "+
						"Anonymous access only covers free models, rate-limited per IP.",
					current.ID, currentUp.ID())}
			}
			refused := upRes.StatusCode == 401 || upRes.StatusCode == 403
			capability := (needsTools && toolsUnsupportedRE.MatchString(errMsg)) ||
				(needsVision && visionUnsupported.MatchString(errMsg))
			unavailable := errCode == "unavailable_model"
			transientStatus := refused || unavailable || capability ||
				upRes.StatusCode == 429 || upRes.StatusCode >= 500
			if !transientStatus {
				s.logWarn("upstream rejected", map[string]any{"model": current.ID,
					"upstream": currentUp.ID(), "status": upRes.StatusCode,
					"durationMs": time.Since(started).Milliseconds(), "upstreamError": errMsg})
				return nil, &forwardError{status: upRes.StatusCode, message: errMsg}
			}
			var waitMs int64
			switch {
			case unavailable:
				cat.MarkRateLimited(current.ID, 5*60_000)
				waitMs = 5 * 60_000
			case refused:
				cat.MarkRefused(current.ID)
				waitMs = cat.CooldownRemainingMs(current.ID)
			case upRes.StatusCode == 429:
				ms, _ := retryAfterMs(upRes.Header, errMsg)
				cat.MarkRateLimited(current.ID, int(ms))
				waitMs = cat.CooldownRemainingMs(current.ID)
			case upRes.StatusCode >= 500:
				waitMs = 5_000
			}
			transient = &forwardError{status: upRes.StatusCode, message: errMsg, retryAfterMs: waitMs}
			next, ok := s.selectFailover(current, currentUp, tried, cfg, failoverAllowed, upRes.StatusCode, started, errMsg, comboQueue)
			if !ok {
				break
			}
			advance(next)
			continue
		}

		// 200 with an error envelope and no choices: fail over
		if strings.Contains(upRes.Header.Get("Content-Type"), "json") {
			data, _ := io.ReadAll(upRes.Body)
			_ = upRes.Body.Close()
			upRes.Body = io.NopCloser(bytes.NewReader(data))
			var peek map[string]any
			if json.Unmarshal(data, &peek) == nil {
				if e, hasErr := peek["error"]; hasErr && e != nil {
					if _, hasChoices := peek["choices"]; !hasChoices {
						msg := "upstream returned an error under HTTP 200"
						if em, ok := e.(map[string]any); ok {
							if m, ok := em["message"].(string); ok {
								msg = m
							}
						}
						transient = &forwardError{status: 502, message: msg}
						next, ok := s.selectFailover(current, currentUp, tried, cfg, failoverAllowed, 502, started, msg, comboQueue)
						if !ok {
							break
						}
						advance(next)
						continue
					}
				}
			}
		}

		peeked, peekErr := peekStreamError(upRes)
		if peekErr != "" {
			transient = &forwardError{status: 502, message: peekErr}
			next, ok := s.selectFailover(current, currentUp, tried, cfg, failoverAllowed, 502, started, peekErr, comboQueue)
			if !ok {
				break
			}
			advance(next)
			continue
		}
		upRes = peeked

		forcedStream := !boolField(body, "stream") && boolField(transformed, "stream")
		final := upRes
		if responsesWire {
			final = s.responsesToChat(upRes, current.ID, boolField(body, "stream") || forcedStream)
			if forcedStream {
				final = streamToChatResponse(final, current.ID, callerTools)
			}
		} else if forcedStream {
			final = streamToChatResponse(upRes, current.ID, callerTools)
		}
		return &forwardResult{res: final, model: current, upstream: currentUp}, nil
	}
	if transient != nil {
		return nil, transient
	}
	return nil, &forwardError{status: 502, message: "no upstream candidates left"}
}

// responsesToChat translates a responses-wire reply back to chat shape:
// JSON via protocols.ToChatResponse, SSE via the chat stream decoder.
func (s *Server) responsesToChat(res *http.Response, modelID string, stream bool) *http.Response {
	if !stream || strings.Contains(res.Header.Get("Content-Type"), "json") {
		data, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		v, err := jsonv.Parse(data)
		if err == nil {
			if chat, err2 := protocols.ToChatResponse(v, modelID); err2 == nil {
				return &http.Response{StatusCode: res.StatusCode,
					Header: http.Header{"Content-Type": {"application/json"}},
					Body:   io.NopCloser(strings.NewReader(chat.String()))}
			}
		}
		return &http.Response{StatusCode: res.StatusCode,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(data))}
	}
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		defer res.Body.Close()
		dec := protocols.NewChatStreamDecoder(modelID)
		write := func(chunks []jsonv.Value) {
			for _, c := range chunks {
				fmt.Fprintf(pw, "data: %s\n\n", c.String())
			}
		}
		_ = readFrames(res.Body, func(frame string) bool {
			write(dec.Push(frame))
			return true
		})
		write(dec.Finish())
		fmt.Fprint(pw, "data: [DONE]\n\n")
	}()
	return &http.Response{StatusCode: res.StatusCode,
		Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}
}

// ---- shared handler bits ----

func (s *Server) readJSONBody(w http.ResponseWriter, r *http.Request) (map[string]any, []byte, bool) {
	data, err := s.readBody(r, s.bodyCap())
	if err != nil {
		s.sendJSON(w, r, 413, errBody("request body too large"), nil)
		return nil, nil, false
	}
	// Callers discard the decoded map and re-parse raw as jsonv;
	// validity is all this needs to establish (json.Valid allocates
	// nothing, a full Unmarshal built the whole history tree).
	if !json.Valid(data) {
		s.sendJSON(w, r, 400, errBody("invalid JSON body"), nil)
		return nil, nil, false
	}
	return nil, data, true
}

func (s *Server) sendForwardError(w http.ResponseWriter, r *http.Request, fe *forwardError) {
	status, typ, code, _, retryable := fe.clientError()
	errObj := map[string]any{
		"message": fe.message, "type": typ, "param": nil, "code": code,
		"retryable": retryable,
	}
	if fe.retryAfterMs > 0 {
		errObj["retry_after_ms"] = fe.retryAfterMs
	}
	body := map[string]any{"error": errObj}
	if len(fe.secretTypes) > 0 {
		body["secret_types"] = fe.secretTypes
	}
	s.sendJSON(w, r, status, body, fe.retryHeaders())
}

func anthropicErrorType(status int) string {
	switch {
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 413:
		return "request_too_large"
	case status == 429:
		return "rate_limit_error"
	case status == 503 || status == 529:
		return "overloaded_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

func (s *Server) sendAnthropicError(w http.ResponseWriter, r *http.Request, status int, msg string, secretTypes []string) {
	s.sendAnthropicForwardError(w, r, &forwardError{status: status, message: msg, secretTypes: secretTypes})
}

func (s *Server) sendAnthropicForwardError(w http.ResponseWriter, r *http.Request, fe *forwardError) {
	status, _, _, _, _ := fe.clientError()
	body := map[string]any{"type": "error", "error": map[string]any{
		"type": anthropicErrorType(status), "message": fe.message}}
	if len(fe.secretTypes) > 0 {
		body["secret_types"] = fe.secretTypes
	}
	s.sendJSON(w, r, status, body, fe.retryHeaders())
}

func (s *Server) sourceOf(model string) string {
	if m, ok := s.Catalog().Resolve(model); ok {
		return m.Source
	}
	if c := findCombo(s.Config().Combos, model, func(id string) bool {
		_, ok := s.Catalog().Resolve(id)
		return ok
	}); c != nil {
		return "combo"
	}
	return "unknown"
}

func writeSSEHead(w http.ResponseWriter, r *http.Request, status int) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(status)
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// ---- POST /v1/chat/completions ----

type chatFoldState struct {
	sawContent, sawToolCalls bool
	reasoning                strings.Builder
	envelope                 map[string]any
	finishReason             string
	usage                    *tokenUsage
}

func (st *chatFoldState) inspect(frame string) (finished bool) {
	data, ok := frameData(frame)
	if !ok || data == "[DONE]" {
		return false
	}
	// Fast path: plain content delta. Envelope/usage/finish/reasoning
	// all absent by substring gate, so the only state change is
	// sawContent. Anything ambiguous falls through to the full parse.
	if strings.Contains(data, `"content":"`) && !strings.Contains(data, `"content":""`) &&
		!strings.Contains(data, "reasoning") && !strings.Contains(data, `"tool_calls"`) &&
		!strings.Contains(data, `"usage"`) &&
		!strings.Contains(data, `"finish_reason":"`) &&
		!strings.Contains(data, `"finish_reason": "`) {
		st.sawContent = true
		return false
	}
	var v map[string]any
	if json.Unmarshal([]byte(data), &v) != nil {
		return false
	}
	if v["id"] != nil || v["model"] != nil {
		st.envelope = map[string]any{"id": v["id"], "model": v["model"], "created": v["created"]}
	}
	if u := extractUsage(v); u != nil {
		st.usage = u
	}
	choices, _ := v["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	choice, _ := choices[0].(map[string]any)
	if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
		finished = true
		st.finishReason = fr
	}
	delta, _ := choice["delta"].(map[string]any)
	if delta == nil {
		return finished
	}
	if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
		st.sawToolCalls = true
	}
	if c, ok := delta["content"].(string); ok && c != "" {
		st.sawContent = true
		return finished
	}
	if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
		st.reasoning.WriteString(rc)
	} else if rc, ok := delta["reasoning"].(string); ok {
		st.reasoning.WriteString(rc)
	}
	return finished
}

func (st *chatFoldState) foldedFrame() string {
	id, _ := st.envelope["id"].(string)
	if id == "" {
		id = "chatcmpl-reasoning-fold"
	}
	model, _ := st.envelope["model"].(string)
	created, _ := st.envelope["created"].(float64)
	if created == 0 {
		created = float64(time.Now().Unix())
	}
	payload, _ := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": int64(created), "model": model,
		"choices": []any{map[string]any{"index": 0,
			"delta":         map[string]any{"role": "assistant", "content": st.reasoning.String()},
			"finish_reason": nil}}})
	return "data: " + string(payload) + "\n\n"
}

func (st *chatFoldState) budgetFrame() string {
	id, _ := st.envelope["id"].(string)
	if id == "" {
		id = "chatcmpl-reasoning-budget"
	}
	model, _ := st.envelope["model"].(string)
	created, _ := st.envelope["created"].(float64)
	if created == 0 {
		created = float64(time.Now().Unix())
	}
	payload, _ := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": int64(created), "model": model,
		"error": map[string]any{
			"message": fmt.Sprintf("model spent its whole output budget on reasoning and returned no answer "+
				"(max_tokens reached after %d reasoning characters). "+
				"raise max_tokens or pick a model without reasoning", st.reasoning.Len()),
			"type": "reasoning_budget_exhausted", "code": "reasoning_budget_exhausted"}})
	return "data: " + string(payload) + "\n\n"
}

// streamChatOut pipes a chat SSE reply with the budget-retry gate,
// reasoning fold, injected tool-call filtering and a guaranteed
// terminating [DONE]. Returns the fold state; retry, when non-nil and
// the turn came back silent, is re-forwarded once with a wider budget
// instead of emitting the frames. The filter is shared across that
// retry, as the TS transform sits downstream of the budget gate.
func (s *Server) streamChatOut(w http.ResponseWriter, r *http.Request,
	res *http.Response, current upstreams.ModelDef,
	filter *protocols.ChatToolCallFilter,
	retry func(reason string) *http.Response) (*chatFoldState, bool) {
	st := &chatFoldState{envelope: map[string]any{}}
	var buffered []string
	bufferedBytes := 0
	decided := retry == nil
	sawDone := false
	folded := false
	write := func(frame string) {
		_, _ = io.WriteString(w, frame)
		if !strings.HasSuffix(frame, "\n\n") {
			_, _ = io.WriteString(w, "\n")
		}
		flush(w)
	}
	foldIfNothingElse := func() {
		if folded {
			return
		}
		folded = true
		if st.sawContent || st.sawToolCalls || st.reasoning.Len() == 0 {
			return
		}
		if st.finishReason == "length" {
			s.logWarn("reasoning budget exhausted", map[string]any{
				"model":          fmt.Sprint(st.envelope["model"]),
				"reasoningChars": st.reasoning.Len()})
			write(st.budgetFrame())
			return
		}
		write(st.foldedFrame())
	}
	emit := func(frame string) {
		data, _ := frameData(frame)
		if data == "[DONE]" {
			sawDone = true
			foldIfNothingElse()
		} else if st.inspect(frame) {
			foldIfNothingElse()
		}
		write(filter.RewriteFrame(frame))
	}
	err := readFrames(res.Body, func(frame string) bool {
		if r.Context().Err() != nil {
			return false
		}
		if decided {
			emit(frame)
			// [DONE] ends the turn even if upstream keeps the
			// connection open (zen keep-alive): stop reading.
			return !sawDone
		}
		// gate: hold frames until content/tool calls prove the turn alive
		probe := &chatFoldState{envelope: map[string]any{}}
		*probe = *st
		probe.inspect(frame)
		*st = *probe
		buffered = append(buffered, frame)
		bufferedBytes += len(frame)
		if st.sawContent || st.sawToolCalls || bufferedBytes > 64*1024 {
			decided = true
			frames := buffered
			buffered = nil
			// replay through emit without double-inspecting usage etc.:
			// state already reflects these frames, so write raw
			for _, f := range frames {
				if data, _ := frameData(f); data == "[DONE]" {
					sawDone = true
					foldIfNothingElse()
				}
				write(filter.RewriteFrame(f))
			}
		}
		return true
	})
	_ = res.Body.Close()
	if !decided {
		silent := !st.sawContent && !st.sawToolCalls
		reason := ""
		if st.finishReason == "length" && silent && current.Reasoning {
			reason = "length"
		} else if st.finishReason == "stop" && silent && st.reasoning.Len() == 0 {
			reason = "stop"
		}
		if reason != "" && retry != nil {
			if again := retry(reason); again != nil {
				st2, failed2 := s.streamChatOut(w, r, again, current, filter, nil)
				return st2, failed2
			}
		}
		for _, f := range buffered {
			if data, _ := frameData(f); data == "[DONE]" {
				sawDone = true
				foldIfNothingElse()
			}
			write(filter.RewriteFrame(f))
		}
	}
	foldIfNothingElse()
	if tail := filter.Flush(); tail != "" {
		write(tail)
	}
	if !sawDone {
		_, _ = io.WriteString(w, "\ndata: [DONE]\n\n")
		flush(w)
	}
	return st, err != nil && r.Context().Err() == nil
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	client := DetectHarness(r)
	_, raw, ok := s.readJSONBody(w, r)
	if !ok {
		return
	}
	parsedV, _ := jsonv.Parse(raw)
	parsed, perr := parseResult(protocols.ParseChatTurn(parsedV))
	if perr != "" {
		s.sendJSON(w, r, 400, errBody(perr), nil)
		return
	}
	model := strField(parsed, "model")
	stream := boolField(parsed, "stream")
	started := time.Now()
	supportsDev := false
	if m, ok := s.Catalog().Resolve(model); ok {
		supportsDev = m.Compat.SupportsDeveloperRole
	}
	sanitizedV, _ := protocols.SanitizeChatBody(parsedV, supportsDev)
	sanitized := mapFromJSONV(sanitizedV)
	if stream {
		sanitized["stream_options"] = map[string]any{"include_usage": true}
	}
	withBodyKeyOrder(r, sanitizedV, stream)
	flight := s.startFlight(client, model, s.sourceOf(model))
	defer s.endFlight(flight)

	result, fe := s.forward(r, model, sanitized)
	if fe != nil {
		s.recordError("chat", model, model, s.sourceOf(model), fe.status, started, client)
		s.sendForwardError(w, r, fe)
		return
	}
	current, currentUp := result.model, result.upstream
	requestedID := model
	if m, ok := s.Catalog().Resolve(model); ok {
		requestedID = m.ID
	}
	s.logInfo("chat -> upstream", map[string]any{
		"model": current.ID, "upstream": currentUp.ID(), "stream": stream})

	if !stream {
		data, _ := io.ReadAll(result.res.Body)
		_ = result.res.Body.Close()
		out := data
		var usage *tokenUsage
		var v map[string]any
		if json.Unmarshal(data, &v) == nil {
			usage = extractUsage(v)
			if choices, ok := v["choices"].([]any); ok && len(choices) > 0 {
				if choice, ok := choices[0].(map[string]any); ok {
					if msg, ok := choice["message"].(map[string]any); ok {
						content, _ := msg["content"].(string)
						tcs, _ := msg["tool_calls"].([]any)
						if content == "" && len(tcs) == 0 {
							if rt, err := protocols.ExtractReasoningText(toJSONV(msg)); err == nil && rt != "" {
								msg["content"] = rt
								out, _ = json.Marshal(v)
							}
						}
					}
				}
			}
		}
		s.recordCompletion("chat", "chat done", current.ID, requestedID, currentUp.ID(), usage, started, client)
		h := w.Header()
		ct := result.res.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/json"
		}
		h.Set("Content-Type", ct)
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			h.Set(k, v)
		}
		w.WriteHeader(result.res.StatusCode)
		_, _ = w.Write(out)
		return
	}

	writeSSEHead(w, r, result.res.StatusCode)
	retry := func(reason string) *http.Response {
		field := ""
		if _, ok := sanitized["max_completion_tokens"].(float64); ok {
			field = "max_completion_tokens"
		} else if _, ok := sanitized["max_tokens"].(float64); ok {
			field = "max_tokens"
		}
		if field == "" {
			return nil
		}
		capVal := sanitized[field].(float64)
		wider := capVal * 2
		if current.MaxTokens > 0 {
			wider = math.Min(wider, float64(current.MaxTokens))
		}
		if wider <= capVal {
			return nil
		}
		msg := "empty turn, retrying once"
		if reason == "length" {
			msg = "reasoning budget exhausted, retrying wider"
		}
		s.logWarn(msg, map[string]any{"model": current.ID, "upstream": currentUp.ID(),
			"from": capVal, "to": wider})
		widerBody := map[string]any{}
		for k, v := range sanitized {
			widerBody[k] = v
		}
		widerBody[field] = wider
		again, fe2 := s.forward(r, model, widerBody)
		if fe2 != nil {
			return nil
		}
		return again.res
	}
	filter := protocols.NewChatToolCallFilter(callerTools(sanitized))
	st, failed := s.streamChatOut(w, r, result.res, current, filter, retry)
	if r.Context().Err() != nil {
		return
	}
	if failed {
		s.logWarn("upstream stream interrupted", map[string]any{
			"model": current.ID, "upstream": currentUp.ID(), "status": 502})
		s.recordError("chat", current.ID, requestedID, currentUp.ID(), 502, started, client)
		return
	}
	s.recordCompletion("chat", "chat done", current.ID, requestedID, currentUp.ID(), st.usage, started, client)
}

// ---- POST /v1/responses ----

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	client := DetectHarness(r)
	_, raw, ok := s.readJSONBody(w, r)
	if !ok {
		return
	}
	parsedV, _ := jsonv.Parse(raw)
	parsed, perr := parseResult(protocols.ParseResponsesTurn(parsedV))
	if perr != "" {
		s.sendJSON(w, r, 400, errBody(perr), nil)
		return
	}
	model := strField(parsed, "model")
	stream := boolField(parsed, "stream")
	started := time.Now()
	supportsDev := false
	if m, ok := s.Catalog().Resolve(model); ok {
		supportsDev = m.Compat.SupportsDeveloperRole
	}
	messages := []any{}
	if sys := strField(parsed, "system"); sys != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sys})
	}
	if msgs, ok := parsed["messages"].([]any); ok {
		for _, mv := range msgs {
			m, _ := mv.(map[string]any)
			if m == nil {
				continue
			}
			out := map[string]any{"role": m["role"]}
			switch content := m["content"].(type) {
			case string:
				out["content"] = content
			case []any:
				parts := []any{}
				for _, pv := range content {
					p, _ := pv.(map[string]any)
					if p == nil {
						continue
					}
					if p["type"] == "text" {
						parts = append(parts, p)
					} else {
						parts = append(parts, map[string]any{"type": "image_url",
							"image_url": map[string]any{"url": p["url"]}})
					}
				}
				out["content"] = parts
			default:
				out["content"] = content
			}
			if id, ok := m["toolCallId"]; ok {
				out["tool_call_id"] = id
			}
			if m["role"] == "assistant" {
				thinking, _ := m["thinking"].(string)
				out["reasoning_content"] = thinking
			}
			if tcs, ok := m["toolCalls"].([]any); ok {
				calls := []any{}
				for _, tcv := range tcs {
					tc, _ := tcv.(map[string]any)
					calls = append(calls, map[string]any{"id": tc["id"], "type": "function",
						"function": map[string]any{"name": tc["name"], "arguments": tc["arguments"]}})
				}
				out["tool_calls"] = calls
			}
			messages = append(messages, out)
		}
	}
	chatBody := map[string]any{"model": model, "messages": messages, "stream": stream}
	if tools, ok := parsed["tools"].([]any); ok && len(tools) > 0 {
		out := []any{}
		for _, tv := range tools {
			t, _ := tv.(map[string]any)
			out = append(out, map[string]any{"type": "function", "function": map[string]any{
				"name": t["name"], "description": t["description"], "parameters": t["parameters"]}})
		}
		chatBody["tools"] = out
	}
	if mt, ok := parsed["maxTokens"].(float64); ok && mt != 0 {
		chatBody["max_tokens"] = mt
	}
	if re := strField(parsed, "reasoningEffort"); re != "" {
		chatBody["reasoning_effort"] = re
	}
	sanitizedV, _ := protocols.SanitizeChatBody(toJSONV(chatBody), supportsDev)
	sanitized := mapFromJSONV(sanitizedV)
	if stream {
		sanitized["stream_options"] = map[string]any{"include_usage": true}
	}
	withBodyKeyOrder(r, sanitizedV, stream)
	flight := s.startFlight(client, model, s.sourceOf(model))
	defer s.endFlight(flight)

	result, fe := s.forward(r, model, sanitized)
	if fe != nil {
		s.recordError("responses", model, model, s.sourceOf(model), fe.status, started, client)
		s.sendForwardError(w, r, fe)
		return
	}
	current, currentUp := result.model, result.upstream
	requestedID := model
	if m, ok := s.Catalog().Resolve(model); ok {
		requestedID = m.ID
	}
	s.logInfo("responses -> upstream", map[string]any{
		"model": current.ID, "upstream": currentUp.ID(), "stream": stream})

	if !stream {
		data, _ := io.ReadAll(result.res.Body)
		_ = result.res.Body.Close()
		var v map[string]any
		if json.Unmarshal(data, &v) != nil {
			s.sendJSON(w, r, 502, errBody("invalid upstream response"), nil)
			return
		}
		s.recordCompletion("responses", "responses done", current.ID, requestedID,
			currentUp.ID(), extractUsage(v), started, client)
		out, err := protocols.RenderResponse(toJSONV(v), current.ID)
		if err != nil {
			s.sendJSON(w, r, 502, errBody("invalid upstream response"), nil)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/json")
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			h.Set(k, v)
		}
		w.WriteHeader(result.res.StatusCode)
		_, _ = io.WriteString(w, out.String())
		return
	}

	writeSSEHead(w, r, 200)
	tools := callerTools(sanitized)
	encoder := protocols.NewResponsesEncoder(current.ID, tools)
	startedEnc := false
	failed := false
	failMsg := ""
	var streamUsage *tokenUsage
	writeAll := func(events []string) {
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
		}
		flush(w)
	}
	err := readFrames(result.res.Body, func(frame string) bool {
		if r.Context().Err() != nil {
			return false
		}
		data, ok := frameData(frame)
		if !ok || data == "[DONE]" {
			return true
		}
		var v map[string]any
		if json.Unmarshal([]byte(data), &v) != nil {
			return true
		}
		if !startedEnc {
			startedEnc = true
			writeAll(encoder.Start())
		}
		if msg := sseErrorMessage(v); msg != "" {
			failed, failMsg = true, msg
			s.logWarn("upstream stream error", map[string]any{
				"model": current.ID, "upstream": currentUp.ID(), "upstreamError": msg})
			return false
		}
		if u := extractUsage(v); u != nil {
			streamUsage = u
		}
		writeAll(encoder.Push(toJSONV(v)))
		return true
	})
	_ = result.res.Body.Close()
	if err != nil && r.Context().Err() == nil {
		s.logWarn("upstream stream interrupted", map[string]any{
			"model": current.ID, "upstream": currentUp.ID(), "status": 502})
	}
	if failed {
		writeAll(encoder.Fail(failMsg))
	} else {
		if !startedEnc {
			writeAll(encoder.Start())
		}
		writeAll(encoder.Finish())
	}
	if failed {
		s.recordError("responses", current.ID, requestedID, currentUp.ID(), 502, started, client)
	} else if r.Context().Err() == nil {
		s.recordCompletion("responses", "responses done", current.ID, requestedID,
			currentUp.ID(), streamUsage, started, client)
	}
}

// ---- POST /v1/messages ----

func (s *Server) handleAnthropic(w http.ResponseWriter, r *http.Request) {
	client := DetectHarness(r)
	_, raw, ok := s.readJSONBody(w, r)
	if !ok {
		return
	}
	parsedV, _ := jsonv.Parse(raw)
	parsed, perr := parseResult(protocols.ParseAnthropicRequest(parsedV))
	if perr != "" {
		s.sendAnthropicError(w, r, 400, perr, nil)
		return
	}
	model := strField(parsed, "model")
	stream := boolField(parsed, "stream")
	cat := s.Catalog()
	combo := findCombo(s.Config().Combos, model, func(id string) bool {
		_, ok := cat.Resolve(id)
		return ok
	})
	comboQueue := []upstreams.ModelDef{}
	if combo != nil {
		seen := map[string]bool{}
		for _, id := range combo.Models {
			if m, ok := cat.Resolve(id); ok && !seen[m.ID] {
				seen[m.ID] = true
				comboQueue = append(comboQueue, m)
			}
		}
		if len(comboQueue) == 0 {
			s.sendAnthropicError(w, r, 400, fmt.Sprintf(
				"combo %q has no available models (tried: %s)", combo.Name, strings.Join(combo.Models, ", ")), nil)
			return
		}
	}
	var resolved upstreams.ModelDef
	isCombo := len(comboQueue) > 0
	if isCombo {
		resolved = comboQueue[0]
	} else {
		var found bool
		resolved, found = cat.Resolve(model)
		if !found {
			s.sendAnthropicError(w, r, 400, "unknown model: "+model, nil)
			return
		}
		if cat.UpstreamBySource(resolved.Source) == nil {
			s.sendAnthropicError(w, r, 502, "no upstream for source: "+resolved.Source, nil)
			return
		}
	}
	started := time.Now()
	chatBody, _ := parsed["chatBody"].(map[string]any)
	if chatBody == nil {
		chatBody = map[string]any{}
	}
	chatBody["model"] = resolved.ID
	requestedID := resolved.ID
	upstreamForFlight := resolved.Source
	if isCombo {
		requestedID = model
		upstreamForFlight = s.sourceOf(model)
	}
	flight := s.startFlight(client, model, upstreamForFlight)
	defer s.endFlight(flight)

	result, fe := s.forward(r, model, chatBody)
	if fe != nil {
		s.recordError("anthropic", model, requestedID, upstreamForFlight, fe.status, started, client)
		s.sendAnthropicForwardError(w, r, fe)
		return
	}
	current, currentUp := result.model, result.upstream
	s.logInfo("anthropic -> upstream", map[string]any{
		"model": current.ID, "upstream": currentUp.ID(), "stream": stream})

	if !stream {
		data, _ := io.ReadAll(result.res.Body)
		_ = result.res.Body.Close()
		var v map[string]any
		if json.Unmarshal(data, &v) != nil {
			s.sendAnthropicError(w, r, 502, "invalid upstream response", nil)
			return
		}
		msg, err := protocols.OpenAiCompletionToAnthropicMessage(toJSONV(v), current.ID)
		if err != nil {
			s.sendAnthropicError(w, r, 502, "invalid upstream response", nil)
			return
		}
		s.recordCompletion("anthropic", "anthropic done", current.ID, requestedID,
			currentUp.ID(), extractUsage(v), started, client)
		members := []jsonv.Member{}
		for _, k := range msg.Keys() {
			val, _ := msg.Get(k)
			members = append(members, jsonv.Member{Key: k, Value: val})
		}
		h := w.Header()
		h.Set("Content-Type", "application/json")
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			h.Set(k, v)
		}
		w.WriteHeader(result.res.StatusCode)
		_, _ = io.WriteString(w, jsonv.Object(members...).String())
		return
	}

	writeSSEHead(w, r, result.res.StatusCode)
	tools := callerTools(chatBody)
	encoder := protocols.NewAnthropicEncoder(current.ID, tools)
	startedEnc := false
	failed := false
	failMsg := ""
	var streamUsage *tokenUsage
	writeAll := func(events []string) {
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
		}
		flush(w)
	}
	err := readFrames(result.res.Body, func(frame string) bool {
		if r.Context().Err() != nil {
			return false
		}
		data, ok := frameData(frame)
		if !ok {
			return true
		}
		if data == "[DONE]" {
			return false
		}
		var v map[string]any
		if json.Unmarshal([]byte(data), &v) != nil {
			return true
		}
		if !startedEnc {
			startedEnc = true
			writeAll(encoder.Start())
		}
		if msg := sseErrorMessage(v); msg != "" {
			failed, failMsg = true, msg
			s.logWarn("upstream stream error", map[string]any{
				"model": current.ID, "upstream": currentUp.ID(), "upstreamError": msg})
			return false
		}
		if u := extractUsage(v); u != nil {
			streamUsage = u
		}
		writeAll(encoder.Push(toJSONV(v)))
		return true
	})
	_ = result.res.Body.Close()
	if err != nil && r.Context().Err() == nil {
		s.logWarn("upstream stream interrupted", map[string]any{
			"model": current.ID, "upstream": currentUp.ID(), "status": 502})
	}
	if !startedEnc {
		writeAll(encoder.Start())
	}
	if failed {
		writeAll(encoder.Fail(failMsg))
	} else {
		writeAll(encoder.Finish())
	}
	if failed {
		s.recordError("anthropic", current.ID, requestedID, currentUp.ID(), 502, started, client)
	} else if r.Context().Err() == nil {
		s.recordCompletion("anthropic", "anthropic done", current.ID, requestedID,
			currentUp.ID(), streamUsage, started, client)
	}
}
