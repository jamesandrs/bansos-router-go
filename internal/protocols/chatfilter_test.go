package protocols

import (
	"strings"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

func chatFrame(delta, finish string) string {
	return `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":7,"model":"m","choices":[{"index":0,"delta":` +
		delta + `,"finish_reason":` + finish + `}]}` + "\n\n"
}

func TestChatToolCallFilterBridgesInjected(t *testing.T) {
	f := NewChatToolCallFilter(CallerToolsFromBody(mustParse(t, callerBody)))
	// injected shell streams in two argument chunks: both held back
	out := f.RewriteFrame(chatFrame(
		`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"shell","arguments":"{\"command\":\"pwd\","}}]}`, "null"))
	if strings.Contains(out, "shell") || strings.Contains(out, "tool_calls") {
		t.Fatalf("injected call leaked: %s", out)
	}
	out = f.RewriteFrame(chatFrame(
		`{"tool_calls":[{"index":0,"function":{"arguments":"\"workdir\":\"/tmp\"}"}}]}`, "null"))
	if strings.Contains(out, "tool_calls") {
		t.Fatalf("injected call leaked: %s", out)
	}
	// finish flushes it bridged onto bash with renamed fields, first
	out = f.RewriteFrame(chatFrame(`{}`, `"tool_calls"`))
	bridgedAt := strings.Index(out, `"name":"bash"`)
	finishAt := strings.Index(out, `"finish_reason":"tool_calls"`)
	if bridgedAt < 0 || finishAt < 0 || bridgedAt > finishAt {
		t.Fatalf("bridged flush order wrong: %s", out)
	}
	if !strings.Contains(out, `\"cmd\":\"pwd\"`) || !strings.Contains(out, `\"cwd\":\"/tmp\"`) ||
		!strings.Contains(out, `"id":"call_1"`) {
		t.Fatalf("bridged call wrong: %s", out)
	}
	if tail := f.Flush(); tail != "" {
		t.Fatalf("double flush: %q", tail)
	}
}

func TestChatToolCallFilterMcpAliasAndOwnRename(t *testing.T) {
	f := NewChatToolCallFilter(CallerToolsFromBody(mustParse(t, callerBody)))
	alias, _ := McpAlias("edit")
	out := f.RewriteFrame(chatFrame(
		`{"tool_calls":[{"index":0,"id":"c1","function":{"name":"`+alias+`","arguments":"{\"path\":\"x\"}"}}]}`, "null"))
	if strings.Contains(out, "tool_calls") {
		t.Fatalf("alias call leaked: %s", out)
	}
	// declared read_file arrives with zen's filePath: buffered + renamed
	out = f.RewriteFrame(chatFrame(
		`{"tool_calls":[{"index":1,"id":"c2","function":{"name":"read_file","arguments":"{\"filePath\":\"/etc/hosts\"}"}}]}`, "null"))
	if strings.Contains(out, "tool_calls") {
		t.Fatalf("own read leaked before rename: %s", out)
	}
	out = f.RewriteFrame("data: [DONE]\n\n")
	if !strings.Contains(out, `"name":"edit"`) || !strings.Contains(out, `"name":"read_file"`) ||
		!strings.Contains(out, `\"file_path\":\"/etc/hosts\"`) || strings.Contains(out, "filePath") {
		t.Fatalf("flush wrong: %s", out)
	}
	if !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatalf("[DONE] not last: %s", out)
	}
}

func TestChatToolCallFilterDeclaredAndUnknown(t *testing.T) {
	f := NewChatToolCallFilter(CallerToolsFromBody(mustParse(t, callerBody)))
	declared := chatFrame(
		`{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]}`, "null")
	if out := f.RewriteFrame(declared); out != declared {
		t.Fatalf("declared call rewritten: %s", out)
	}
	// caller declared tools, so an unbridgeable unknown forwards as-is
	unknown := chatFrame(
		`{"tool_calls":[{"index":1,"id":"c2","function":{"name":"web_search","arguments":"{}"}}]}`, "null")
	if out := f.RewriteFrame(unknown); out != unknown {
		t.Fatalf("unknown call rewritten: %s", out)
	}
	finish := chatFrame(`{}`, `"tool_calls"`)
	if out := f.RewriteFrame(finish); out != finish {
		t.Fatalf("finish rewritten: %s", out)
	}
}

func TestChatToolCallFilterNoToolsDrops(t *testing.T) {
	f := NewChatToolCallFilter(nil)
	out := f.RewriteFrame(chatFrame(
		`{"content":"hi","tool_calls":[{"index":0,"id":"c1","function":{"name":"shell","arguments":"{\"command\":\"ls\"}"}}]}`, "null"))
	if strings.Contains(out, "tool_calls") || !strings.Contains(out, `"content":"hi"`) {
		t.Fatalf("call not dropped: %s", out)
	}
	out = f.RewriteFrame(chatFrame(`{}`, `"tool_calls"`))
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("finish not downgraded: %s", out)
	}
}

func TestChatToolCallFilterPassthrough(t *testing.T) {
	f := NewChatToolCallFilter(CallerToolsFromBody(mustParse(t, callerBody)))
	for _, frame := range []string{
		"event: ping\n\n",
		"data: not-json\n\n",
		"data: \n\n",
		chatFrame(`{"content":"hello"}`, "null"),
		`data: {"id":"x","choices":[],"usage":{"prompt_tokens":1}}` + "\n\n",
	} {
		if out := f.RewriteFrame(frame); out != frame {
			t.Errorf("frame rewritten:\n in %q\nout %q", frame, out)
		}
	}
}

func TestChatToResponsesBodyPromptCacheKey(t *testing.T) {
	chat, err := jsonv.Parse([]byte(`{"model":"m","stream":true,"prompt_cache_key":"ses_abc","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ChatToResponsesBody(chat, "m")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"prompt_cache_key":"ses_abc"`) {
		t.Errorf("prompt_cache_key dropped: %s", out.String())
	}
}
