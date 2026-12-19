package server

import (
	"io"
	"strings"
	"testing"
	"time"
)

// Zen may send `data: [DONE]` with no trailing newline and keep the
// connection open; readFrames must still return promptly.
func TestReadFramesUnterminatedDone(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	go func() {
		_, _ = io.WriteString(pw, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(pw, "data: [DONE]") // no newline, pipe stays open
	}()
	var frames []string
	done := make(chan error, 1)
	go func() {
		done <- readFrames(pr, func(frame string) bool {
			frames = append(frames, frame)
			return true
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("readFrames error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readFrames did not return on unterminated [DONE]")
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %q, want 2 frames", frames)
	}
	if !strings.Contains(frames[0], "finish_reason") {
		t.Fatalf("first frame = %q, want finish_reason frame", frames[0])
	}
	if data, ok := frameData(frames[1]); !ok || data != "[DONE]" {
		t.Fatalf("second frame = %q, want [DONE] frame", frames[1])
	}
}

func TestReadFramesNormalStream(t *testing.T) {
	var frames []string
	err := readFrames(strings.NewReader(
		"data: {\"a\":1}\n\ndata: {\"b\":2}\r\n\r\ndata: [DONE]\n\n"),
		func(frame string) bool {
			frames = append(frames, frame)
			return true
		})
	if err != nil {
		t.Fatalf("readFrames error: %v", err)
	}
	if len(frames) != 3 {
		t.Fatalf("frames = %q, want 3 frames", frames)
	}
	if data, ok := frameData(frames[2]); !ok || data != "[DONE]" {
		t.Fatalf("last frame = %q, want [DONE] frame", frames[2])
	}
}

func TestReadFramesEOFPartialFrame(t *testing.T) {
	var frames []string
	err := readFrames(strings.NewReader("data: {\"a\":1}"),
		func(frame string) bool {
			frames = append(frames, frame)
			return true
		})
	if err != nil {
		t.Fatalf("readFrames error: %v", err)
	}
	if len(frames) != 1 || !strings.Contains(frames[0], `"a":1`) {
		t.Fatalf("frames = %q, want partial frame at EOF", frames)
	}
}
