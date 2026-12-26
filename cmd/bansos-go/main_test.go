package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/config"
)

func writeLogFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readLogFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCleanupLogAtStart(t *testing.T) {
	t.Run("stale generations pruned, small active untouched", func(t *testing.T) {
		t.Setenv("BANSOS_DIR", t.TempDir())
		logDir := config.LogDir()
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		active := config.LogFile()
		writeLogFile(t, active, []byte("active-log"))
		writeLogFile(t, active+".1", []byte("gen-1"))
		writeLogFile(t, active+".2", []byte("gen-2"))
		writeLogFile(t, active+".3", []byte("gen-3"))
		writeLogFile(t, active+".10", []byte("gen-10"))
		other := filepath.Join(logDir, "other.txt")
		writeLogFile(t, other, []byte("other"))

		cleanupLogAtStart()

		for _, removed := range []string{active + ".3", active + ".10"} {
			if _, err := os.Stat(removed); !os.IsNotExist(err) {
				t.Fatalf("%s still present (err=%v)", removed, err)
			}
		}
		for _, kept := range []string{active, active + ".1", active + ".2", other} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("%s missing: %v", kept, err)
			}
		}
		if got := string(readLogFile(t, active)); got != "active-log" {
			t.Fatalf("active log = %q, want unchanged", got)
		}
	})

	t.Run("rotate over threshold", func(t *testing.T) {
		t.Setenv("BANSOS_DIR", t.TempDir())
		logDir := config.LogDir()
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		active := config.LogFile()
		oldActive := bytes.Repeat([]byte("a"), logRotateMaxBytes+1)
		writeLogFile(t, active, oldActive)
		writeLogFile(t, active+".1", []byte("marker-A"))
		writeLogFile(t, active+".2", []byte("marker-B"))

		cleanupLogAtStart()

		if _, err := os.Stat(active); !os.IsNotExist(err) {
			t.Fatalf("active still present after rotation (err=%v)", err)
		}
		if got := readLogFile(t, active+".1"); !bytes.Equal(got, oldActive) {
			t.Fatalf(".1 does not contain old active log (len %d)", len(got))
		}
		if got := string(readLogFile(t, active+".2")); got != "marker-A" {
			t.Fatalf(".2 = %q, want marker-A", got)
		}
	})

	t.Run("exactly at threshold does not rotate", func(t *testing.T) {
		t.Setenv("BANSOS_DIR", t.TempDir())
		logDir := config.LogDir()
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		active := config.LogFile()
		data := bytes.Repeat([]byte("b"), logRotateMaxBytes)
		writeLogFile(t, active, data)

		cleanupLogAtStart()

		if got := readLogFile(t, active); !bytes.Equal(got, data) {
			t.Fatalf("active log changed at threshold")
		}
		if _, err := os.Stat(active + ".1"); !os.IsNotExist(err) {
			t.Fatalf(".1 created at threshold (err=%v)", err)
		}
	})

	t.Run("missing dir and missing active", func(t *testing.T) {
		t.Setenv("BANSOS_DIR", t.TempDir())
		cleanupLogAtStart()
		if _, err := os.Stat(config.LogDir()); !os.IsNotExist(err) {
			t.Fatalf("cleanup created log dir (err=%v)", err)
		}
		if _, err := os.Stat(config.LogFile()); !os.IsNotExist(err) {
			t.Fatalf("cleanup created active log (err=%v)", err)
		}
	})
}
