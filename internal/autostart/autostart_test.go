package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeRun struct {
	calls   []string
	enabled bool
	active  bool
	noSysd  bool
	failEn  bool
}

func (f *fakeRun) run(cmd string, args ...string) (bool, string) {
	joined := cmd + " " + strings.Join(args, " ")
	f.calls = append(f.calls, joined)
	switch {
	case strings.Contains(joined, "show-environment"):
		return !f.noSysd, ""
	case strings.Contains(joined, "is-enabled"):
		if f.enabled {
			return true, "enabled\n"
		}
		return false, "disabled\n"
	case strings.Contains(joined, "is-active"):
		return f.active, ""
	case strings.Contains(joined, " enable"):
		if f.failEn {
			return false, ""
		}
		f.enabled = true
		return true, ""
	case strings.Contains(joined, " disable"):
		f.enabled = false
		return true, ""
	case strings.Contains(joined, "launchctl print"):
		if f.active {
			return true, "state = running\n"
		}
		return true, "state = waiting\n"
	}
	return true, ""
}

func (f *fakeRun) called(substr string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func TestAndroidUnsupported(t *testing.T) {
	env := Env{Platform: "android", Home: t.TempDir(), Command: []string{"/data/bansos-go"}}
	st := GetStatus(env)
	if st.Supported || st.Manager != nil || st.Enabled || st.Path != "" {
		t.Fatalf("android status: %+v", st)
	}
	if st.Reason != "starting at login is not supported on android" {
		t.Fatalf("reason: %q", st.Reason)
	}
	if _, err := Enable(false, env); err == nil || !strings.Contains(err.Error(), "android") {
		t.Fatalf("enable err: %v", err)
	}
	// disable never throws (TS): it just reports status
	if st := Disable(env); st.Supported {
		t.Fatalf("disable status: %+v", st)
	}
	if mgr, err := RestartManaged(env); mgr != "" || err != nil {
		t.Fatalf("restart managed: %q %v", mgr, err)
	}
}

func TestSystemdLifecycle(t *testing.T) {
	exe, _ := os.Executable()
	fr := &fakeRun{}
	home := t.TempDir()
	env := Env{Platform: "linux", Home: home, Command: []string{exe}, Run: fr.run}

	st := GetStatus(env)
	if !st.Supported || st.Enabled || st.Manager == nil || *st.Manager != "systemd" {
		t.Fatalf("initial: %+v", st)
	}
	wantPath := filepath.Join(home, ".config", "systemd", "user", "bansos-router.service")
	if st.Path != wantPath {
		t.Fatalf("path %q want %q", st.Path, wantPath)
	}

	st, err := Enable(false, env)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Broken {
		t.Fatalf("after enable: %+v", st)
	}
	if len(st.Command) != 2 || st.Command[0] != exe || st.Command[1] != "daemon" {
		t.Fatalf("command: %v", st.Command)
	}
	unit, _ := os.ReadFile(wantPath)
	for _, want := range []string{"[Service]", `ExecStart="` + exe + `" "daemon"`,
		"Restart=on-failure", "WantedBy=default.target"} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
	if !fr.called("daemon-reload") || !fr.called("--user enable bansos-router.service") {
		t.Fatalf("calls: %v", fr.calls)
	}
	if fr.called("--now") {
		t.Fatalf("startNow=false must not pass --now: %v", fr.calls)
	}

	st = Disable(env)
	if st.Enabled {
		t.Fatalf("after disable: %+v", st)
	}
	if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
		t.Fatalf("unit still exists: %v", err)
	}
	if !fr.called("--user disable") {
		t.Fatalf("calls: %v", fr.calls)
	}
}

func TestSystemdUnavailableAndEnableFailure(t *testing.T) {
	home := t.TempDir()
	env := Env{Platform: "linux", Home: home, Command: []string{"/bin/true"},
		Run: (&fakeRun{noSysd: true}).run}
	st := GetStatus(env)
	if st.Supported || !strings.Contains(st.Reason, "systemd user services are not available") {
		t.Fatalf("status: %+v", st)
	}
	if _, err := Enable(true, env); err == nil {
		t.Fatal("enable should fail without systemd")
	}

	fr := &fakeRun{failEn: true}
	env.Run = fr.run
	if _, err := Enable(false, env); err == nil ||
		!strings.Contains(err.Error(), "systemctl --user enable") {
		t.Fatalf("enable err: %v", err)
	}
	if _, err := os.Stat(Path(env)); !os.IsNotExist(err) {
		t.Fatalf("failed enable must remove unit: %v", err)
	}
}

func TestLaunchdAndStartupFolder(t *testing.T) {
	uid := 501
	fr := &fakeRun{}
	home := t.TempDir()
	env := Env{Platform: "darwin", Home: home, UID: &uid,
		Command: []string{"/opt/bansos & co/bansos-go"}, Run: fr.run}
	st, err := Enable(true, env)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Manager == nil || *st.Manager != "launchd" {
		t.Fatalf("launchd status: %+v", st)
	}
	if len(st.Command) != 2 || st.Command[0] != "/opt/bansos & co/bansos-go" {
		t.Fatalf("plist command round-trip: %v", st.Command)
	}
	plist, _ := os.ReadFile(st.Path)
	if !strings.Contains(string(plist), "bansos &amp; co") ||
		!strings.Contains(string(plist), "<key>RunAtLoad</key><true/>") {
		t.Fatalf("plist:\n%s", plist)
	}
	if !fr.called("launchctl bootstrap gui/501") {
		t.Fatalf("calls: %v", fr.calls)
	}

	win := Env{Platform: "win32", Home: home, AppData: filepath.Join(home, "AppData", "Roaming"),
		Command: []string{`C:\bansos\bansos-go.exe`}}
	st, err = Enable(false, win)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || !st.Broken { // C:\ path does not exist here
		t.Fatalf("win status: %+v", st)
	}
	cmd, _ := os.ReadFile(st.Path)
	if !strings.Contains(string(cmd), `"C:\bansos\bansos-go.exe" start --bg`) ||
		!strings.Contains(string(cmd), "\r\n") {
		t.Fatalf("cmd file: %q", cmd)
	}
	if st = Disable(win); st.Enabled {
		t.Fatalf("win disable: %+v", st)
	}
}

func TestRestartManaged(t *testing.T) {
	fr := &fakeRun{active: true}
	env := Env{Platform: "linux", Home: t.TempDir(), Command: []string{"/bin/true"}, Run: fr.run}
	if mgr, err := RestartManaged(env); mgr != "systemd" || err != nil {
		t.Fatalf("systemd restart: %q %v", mgr, err)
	}
	if !fr.called("--user restart bansos-router.service") {
		t.Fatalf("calls: %v", fr.calls)
	}
	fr.active = false
	if mgr, _ := RestartManaged(env); mgr != "" {
		t.Fatalf("inactive unit must not restart, got %q", mgr)
	}

	uid := 501
	fr2 := &fakeRun{active: true}
	mac := Env{Platform: "darwin", Home: t.TempDir(), UID: &uid,
		Command: []string{"/bin/true"}, Run: fr2.run}
	if mgr, err := RestartManaged(mac); mgr != "launchd" || err != nil {
		t.Fatalf("launchd restart: %q %v", mgr, err)
	}
	if !fr2.called("launchctl kickstart -k gui/501/" + label) {
		t.Fatalf("calls: %v", fr2.calls)
	}
	fr2.active = false // loaded but idle: not ours to kick
	if mgr, _ := RestartManaged(mac); mgr != "" {
		t.Fatalf("idle agent must not restart, got %q", mgr)
	}
}

func TestSystemdQuotingRoundTrip(t *testing.T) {
	env := Env{Platform: "linux", Home: "/home/u",
		Command: []string{`/tmp/a b/100%$x"bansos`}}
	unit := Render(env)
	got := parseCommand("systemd", unit)
	want := []string{`/tmp/a b/100%$x"bansos`, "daemon"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("round trip: %q want %q\nunit:\n%s", got, want, unit)
	}
}
