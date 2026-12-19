package upstreams

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Real SQLite files (page_size=512): session_v2 rows ses_old/100,
// ses_new/300, ses_mid/200 plus a legacy session row; and a
// session-only file ses_a/10, ses_b/20.
const zenDBBothB64 = "U1FMaXRlIGZvcm1hdCAzAAIAAQEAQCAgAAAAAgAAAAMAAAAAAAAAAAAAAAIAAAAEAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACAC52iQ0AAAACATMAAZUBMwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAGACBxcbGwGBF3RhYmxlc2Vzc2lvbnNlc3Npb24DQ1JFQVRFIFRBQkxFIHNlc3Npb24gKGlk" +
	"IHRleHQsIHByb2plY3RfaWQgdGV4dCwgdGltZV9jcmVhdGVkIGludGVnZXIpaQEHFyEhAYEddGFibGVzZXNzaW9uX3Yyc2Vz" +
	"c2lvbl92MgJDUkVBVEUgVEFCTEUgc2Vzc2lvbl92MiAoaWQgdGV4dCwgcHJvamVjdF9pZCB0ZXh0LCB0aW1lX3VwZGF0ZWQg" +
	"aW50ZWdlcikNAAAAAwG8AAHqAdMBvAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAVAwQbHQJzZXNfbWlkcHJval9taWQAyBUCBBsdAnNlc19uZXdwcm9qX25ldwEsFAEEGx0B" +
	"c2VzX29sZHByb2pfb2xkZA0AAAABAeMAAeMAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABsBBCEj" +
	"AnNlc19sZWdhY3lwcm9qX2xlZ2FjeQPn"

const zenDBLegacyB64 = "U1FMaXRlIGZvcm1hdCAzAAIAAQEAQCAgAAAAAgAAAAIAAAAAAAAAAAAAAAEAAAAEAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACAC52iQ0AAAABAZ4AAZ4AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAYAEHFxsbAYEXdGFibGVzZXNz" +
	"aW9uc2Vzc2lvbgJDUkVBVEUgVEFCTEUgc2Vzc2lvbiAoaWQgdGV4dCwgcHJvamVjdF9pZCB0ZXh0LCB0aW1lX2NyZWF0ZWQg" +
	"aW50ZWdlcikNAAAAAgHcAAHuAdwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABACBBcZAXNlc19icHJval9iFBAB" +
	"BBcZAXNlc19hcHJval9hCg=="

func writeZenDB(t *testing.T, b64 string) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "opencode.db")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestQueryOpenCodeDBPureGo(t *testing.T) {
	// session_v2 wins, newest time_updated first
	identity, ok := queryOpenCodeDB(writeZenDB(t, zenDBBothB64))
	if !ok || identity.Session != "ses_new" || identity.Project != "proj_new" {
		t.Fatalf("identity = %+v ok=%v", identity, ok)
	}
	// no session_v2 table: fall back to session by time_created
	identity, ok = queryOpenCodeDB(writeZenDB(t, zenDBLegacyB64))
	if !ok || identity.Session != "ses_b" || identity.Project != "proj_b" {
		t.Fatalf("legacy identity = %+v ok=%v", identity, ok)
	}
	if _, ok := queryOpenCodeDB(filepath.Join(t.TempDir(), "missing.db")); ok {
		t.Fatal("missing db should not yield identity")
	}
	junk := filepath.Join(t.TempDir(), "junk.db")
	_ = os.WriteFile(junk, []byte("not sqlite"), 0o644)
	if _, ok := queryOpenCodeDB(junk); ok {
		t.Fatal("junk db should not yield identity")
	}
}

// resetZenRotationState isolates BANSOS_DIR/HOME and clears all cached
// rotation state; cleanup clears it again so later tests start clean.
func resetZenRotationState(t *testing.T) {
	t.Helper()
	for _, key := range []string{"BANSOS_DIR", "HOME", "BANSOS_ZEN_ROTATION", "BANSOS_OPENCODE_UA"} {
		orig, had := os.LookupEnv(key)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(key, orig)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
	_ = os.Setenv("BANSOS_DIR", t.TempDir())
	_ = os.Setenv("HOME", t.TempDir())
	_ = os.Unsetenv("BANSOS_ZEN_ROTATION")
	_ = os.Unsetenv("BANSOS_OPENCODE_UA")
	clearZenRotationState()
	t.Cleanup(clearZenRotationState)
}

func clearZenRotationState() {
	zenIdentityMu.Lock()
	defer zenIdentityMu.Unlock()
	cachedZenIdentity = nil
	lastIdentityCheck = time.Time{}
	zenRotationCount = 0
	burnedZenSession = ""
}

func lowerGet(h http.Header, name string) string {
	if vs := h[strings.ToLower(name)]; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

func TestRotateZenFingerprintChangesIdentity(t *testing.T) {
	resetZenRotationState(t)
	prev := http.Header{
		"authorization":      {"Bearer public"},
		"content-type":       {"application/json"},
		"accept":             {"*/*"},
		"x-opencode-session": {"ses_old"},
		"x-opencode-project": {"proj_old"},
		"user-agent":         {"opencode/latest/2.1.3/cli"},
		"traceparent":        {"00-old"},
		"b3":                 {"old"},
		"x-opencode-request": {"msg_old"},
	}
	out1, v1 := RotateZenFingerprint(prev)
	if v1 != 1 {
		t.Fatalf("variant1 = %d, want 1", v1)
	}
	s1 := lowerGet(out1, "x-opencode-session")
	p1 := lowerGet(out1, "x-opencode-parent-session-id")
	if s1 == "" || s1 == "ses_old" {
		t.Fatalf("session1 = %q, want fresh", s1)
	}
	if p1 == "" || p1 == s1 {
		t.Fatalf("parent1 = %q session1 = %q, want distinct non-empty parent", p1, s1)
	}
	if got := lowerGet(out1, "x-session-affinity"); got != p1 {
		t.Fatalf("affinity = %q, want parent %q", got, p1)
	}
	if got := lowerGet(out1, "x-session-id"); got != s1 {
		t.Fatalf("x-session-id = %q, want session %q", got, s1)
	}
	if got := lowerGet(out1, "x-opencode-session-id"); got != s1 {
		t.Fatalf("x-opencode-session-id = %q, want session %q", got, s1)
	}
	if proj := lowerGet(out1, "x-opencode-project"); proj == "" || proj == "proj_old" {
		t.Fatalf("project = %q, want fresh", proj)
	}
	if got := lowerGet(out1, "user-agent"); got != "opencode/latest/2.6.4/cli" {
		t.Fatalf("UA1 = %q, want pool[1]", got)
	}
	tp := lowerGet(out1, "traceparent")
	b3 := lowerGet(out1, "b3")
	tpParts := strings.Split(tp, "-")
	b3Parts := strings.Split(b3, "-")
	if len(tpParts) != 4 || len(b3Parts) != 4 || tpParts[0] != "00" ||
		tpParts[1] != b3Parts[0] || tpParts[2] != b3Parts[1] {
		t.Fatalf("traceparent/b3 mismatch: %q %q", tp, b3)
	}
	if got := lowerGet(out1, "x-opencode-request"); got == "" || got == "msg_old" {
		t.Fatalf("request id = %q, want fresh", got)
	}
	if got := lowerGet(out1, "authorization"); got != "Bearer public" {
		t.Fatalf("authorization = %q, want preserved", got)
	}
	if got := lowerGet(out1, "content-type"); got != "application/json" {
		t.Fatalf("content-type = %q, want preserved", got)
	}
	if got := lowerGet(out1, "x-opencode-client"); got != "cli" {
		t.Fatalf("x-opencode-client = %q, want cli", got)
	}

	out2, v2 := RotateZenFingerprint(out1)
	if v2 != 2 {
		t.Fatalf("variant2 = %d, want 2", v2)
	}
	if s2 := lowerGet(out2, "x-opencode-session"); s2 == "" || s2 == s1 {
		t.Fatalf("session2 = %q, want fresh distinct from %q", s2, s1)
	}
	if got := lowerGet(out2, "user-agent"); got != "opencode/local/2.6.4/cli" {
		t.Fatalf("UA2 = %q, want pool[2]", got)
	}
	if lowerGet(out2, "x-opencode-project") == lowerGet(out1, "x-opencode-project") {
		t.Fatal("project unchanged across rotations")
	}
}

func TestRotateZenFingerprintVariantSequence(t *testing.T) {
	resetZenRotationState(t)
	h := http.Header{"authorization": {"Bearer public"}}
	for i, want := range []int{1, 2, 3, 0} {
		var v int
		h, v = RotateZenFingerprint(h)
		if v != want {
			t.Fatalf("rotation %d variant = %d, want %d", i+1, v, want)
		}
	}
	if got := ZenFingerprintVariant(); got != 0 {
		t.Fatalf("ZenFingerprintVariant = %d, want 0 after 4 rotations", got)
	}
}

func TestRotateZenFingerprintPinnedUA(t *testing.T) {
	resetZenRotationState(t)
	t.Setenv("BANSOS_OPENCODE_UA", "opencode/latest/9.9.9/cli")
	h := http.Header{"authorization": {"Bearer public"}}
	for i := range 2 {
		h, _ = RotateZenFingerprint(h)
		if got := lowerGet(h, "user-agent"); got != "opencode/latest/9.9.9/cli" {
			t.Fatalf("rotation %d UA = %q, want pinned env UA", i+1, got)
		}
	}
}

func TestRotateZenFingerprintDisabled(t *testing.T) {
	resetZenRotationState(t)
	t.Setenv("BANSOS_ZEN_ROTATION", " OFF ")
	prev := http.Header{
		"Authorization":      {"Bearer custom-key"},
		"X-Opencode-Session": {"ses_keep"},
		"User-Agent":         {"opencode/latest/2.1.3/cli"},
	}
	out, v := RotateZenFingerprint(prev)
	if v != 0 || ZenFingerprintVariant() != 0 || zenRotationCountValue() != 0 {
		t.Fatalf("disabled variant/count = %d/%d/%d, want 0", v, ZenFingerprintVariant(), zenRotationCountValue())
	}
	if got := lowerGet(out, "x-opencode-session"); got != "ses_keep" {
		t.Fatalf("session = %q, want unchanged ses_keep", got)
	}
	if got := lowerGet(out, "authorization"); got != "Bearer custom-key" {
		t.Fatalf("authorization = %q, want preserved", got)
	}
	if got := lowerGet(out, "user-agent"); got != "opencode/latest/2.1.3/cli" {
		t.Fatalf("UA = %q, want unchanged", got)
	}
	if _, ok := out["X-Opencode-Session"]; ok {
		t.Fatal("disabled clone should lowercase keys")
	}
}

func TestZenRotationDisabledOnlyOff(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"off", true}, {"OFF", true}, {" Off ", true},
		{"", false}, {"false", false}, {"disabled", false}, {"on", false},
	} {
		t.Run(tc.val, func(t *testing.T) {
			t.Setenv("BANSOS_ZEN_ROTATION", tc.val)
			if got := ZenRotationDisabled(); got != tc.want {
				t.Fatalf("ZenRotationDisabled(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestZenBurnedPassthroughDiscarded(t *testing.T) {
	resetZenRotationState(t)
	id0 := loadZenIdentity()
	rotated, _ := RotateZenFingerprint(http.Header{"authorization": {"Bearer public"}})
	rotatedSession := lowerGet(rotated, "x-opencode-session")
	rotatedParent := lowerGet(rotated, "x-opencode-parent-session-id")
	zenIdentityMu.Lock()
	burned := burnedZenSession
	zenIdentityMu.Unlock()
	if burned != id0.Session {
		t.Fatalf("burned = %q, want superseded %q", burned, id0.Session)
	}

	caller := http.Header{}
	caller.Set("x-opencode-session", id0.Session)
	caller.Set("x-opencode-project", "proj_burned")
	caller.Set("x-opencode-parent-session-id", "ses_parent_burned")
	caller.Set("User-Agent", "opencode/latest/9.9.9/cli")
	headers := opencodeHeaders(caller, false)
	if headers["x-opencode-session"] == id0.Session || headers["x-opencode-session"] != rotatedSession {
		t.Fatalf("session = %q, want rotated %q (not burned %q)", headers["x-opencode-session"], rotatedSession, id0.Session)
	}
	if headers["x-opencode-project"] == "proj_burned" {
		t.Fatal("burned caller project passed through")
	}
	if headers["x-opencode-parent-session-id"] != rotatedParent {
		t.Fatalf("parent = %q, want rotated parent %q", headers["x-opencode-parent-session-id"], rotatedParent)
	}
	if headers["x-session-affinity"] != rotatedParent {
		t.Fatalf("affinity = %q, want parent %q", headers["x-session-affinity"], rotatedParent)
	}
	if headers["User-Agent"] != "opencode/latest/2.6.4/cli" {
		t.Fatalf("UA = %q, want rotated pool UA over caller UA", headers["User-Agent"])
	}
}

func installZenDBAtHome(t *testing.T, b64 string) {
	t.Helper()
	src := writeZenDB(t, b64)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(os.Getenv("HOME"), ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func saveRotatedAndClearCache(session, supersedes string) {
	saveZenIdentity(zenIdentity{
		Session:    session,
		Project:    "proj_rotated",
		Parent:     "ses_parent_rotated",
		Rotated:    true,
		Supersedes: supersedes,
	})
	zenIdentityMu.Lock()
	cachedZenIdentity = nil
	lastIdentityCheck = time.Time{}
	burnedZenSession = ""
	zenIdentityMu.Unlock()
}

func TestZenRotatedIdentityNotResurrectedByDB(t *testing.T) {
	resetZenRotationState(t)
	installZenDBAtHome(t, zenDBBothB64) // latest DB session: ses_new
	saveRotatedAndClearCache("ses_rotated", "ses_new")
	got := loadZenIdentity()
	if got.Session != "ses_rotated" || !got.Rotated {
		t.Fatalf("load = %+v, want rotated identity preserved over DB ses_new", got)
	}
	zenIdentityMu.Lock()
	burned := burnedZenSession
	zenIdentityMu.Unlock()
	if burned != "ses_new" {
		t.Fatalf("burned = %q, want hydrated ses_new", burned)
	}
}

func TestZenRotatedIdentityAdoptsNewDBSession(t *testing.T) {
	resetZenRotationState(t)
	installZenDBAtHome(t, zenDBBothB64) // latest DB session: ses_new
	saveRotatedAndClearCache("ses_rotated", "ses_something_else")
	got := loadZenIdentity()
	if got.Session != "ses_new" || got.Project != "proj_new" || got.Rotated || got.Supersedes != "" {
		t.Fatalf("load = %+v, want DB identity ses_new adopted unrotated", got)
	}
}
