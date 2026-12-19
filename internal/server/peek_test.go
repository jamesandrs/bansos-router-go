package server

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestPeekReadFrames(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < 60; i++ {
			fmt.Fprintf(pw, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"x\"},\"finish_reason\":null}]}\n\n")
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprintf(pw, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]")
	}()
	res := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}
	peeked, msg := peekStreamError(res)
	if msg != "" {
		t.Fatal(msg)
	}
	n := 0
	done := make(chan error, 1)
	go func() { done <- readFrames(peeked.Body, func(f string) bool { n++; return true }) }()
	select {
	case err := <-done:
		t.Logf("frames=%d err=%v", n, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("hang frames=%d", n)
	}
}
