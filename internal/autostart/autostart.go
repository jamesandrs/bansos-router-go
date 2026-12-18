// Package autostart manages "start the daemon at login" for the three
// desktop supervisors the TS build supports: systemd (Linux user unit),
// launchd (macOS LaunchAgent) and the Windows Startup folder. Android /
// Termux has no login supervisor, so it reports unsupported, exactly
// like src/cli/autostart.ts in jamesandrs/bansos-router.
//
// Ported by hand: go-anything refused src/cli/autostart.ts (the
// AutostartEnv interface carries a function member, and the module
// shape is env-object based). See docs/go-anything/gaps-admin-doctor.md.
//
// The admin endpoint (internal/server) uses this package; the CLI in
// cmd/bansos-go still has its own inline implementation and can adopt
// Status/Enable/Disable/RestartManaged later without behaviour change
// beyond the TS-exact unit/plist/cmd contents rendered here.
package autostart

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	unitName = "bansos-router.service"
	label    = "io.github.ihsan-ramadhan.bansos-router"
)

// Env is the injectable environment (TS AutostartEnv). Platform uses
// Node's process.platform spellings: "linux", "darwin", "win32",
// "android", ... Command is the argv that starts this binary, without
// the trailing "daemon" / "start --bg" the renderers append.
type Env struct {
	Platform string
	Home     string
	AppData  string
	UID      *int
	Command  []string
	Run      func(cmd string, args ...string) (ok bool, stdout string)
}

// Status is TS AutostartStatus. Manager is nil (JSON null) and Path
// empty (omitted) on unsupported platforms.
type Status struct {
	Manager   *string  `json:"manager"`
	Supported bool     `json:"supported"`
	Reason    string   `json:"reason,omitempty"`
	Enabled   bool     `json:"enabled"`
	Path      string   `json:"path,omitempty"`
	Command   []string `json:"command,omitempty"`
	Broken    bool     `json:"broken"`
}

// DefaultEnv builds the Env for the running process. The Go binary is
// the daemon itself, so Command is just [exe] where TS needed
// [bun, script].
func DefaultEnv() Env {
	platform := runtime.GOOS
	if platform == "windows" {
		platform = "win32"
	}
	home, _ := os.UserHomeDir()
	if h := os.Getenv("HOME"); h != "" && runtime.GOOS != "windows" {
		home = h
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = os.Args[0]
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	env := Env{
		Platform: platform,
		Home:     home,
		AppData:  os.Getenv("APPDATA"),
		Command:  []string{exe},
		Run:      runCommand,
	}
	if uid := os.Getuid(); uid >= 0 {
		env.UID = &uid
	}
	return env
}

func runCommand(cmd string, args ...string) (bool, string) {
	out, err := exec.Command(cmd, args...).Output()
	if err != nil {
		return false, ""
	}
	return true, string(out)
}

func (e Env) run(cmd string, args ...string) (bool, string) {
	if e.Run == nil {
		return runCommand(cmd, args...)
	}
	return e.Run(cmd, args...)
}

func managerFor(platform string) string {
	switch platform {
	case "linux":
		return "systemd"
	case "darwin":
		return "launchd"
	case "win32":
		return "startup-folder"
	}
	return ""
}

// Path is TS autostartPath: "" on unsupported platforms.
func Path(env Env) string {
	switch managerFor(env.Platform) {
	case "systemd":
		return filepath.Join(env.Home, ".config", "systemd", "user", unitName)
	case "launchd":
		return filepath.Join(env.Home, "Library", "LaunchAgents", label+".plist")
	case "startup-folder":
		appData := env.AppData
		if appData == "" {
			appData = filepath.Join(env.Home, "AppData", "Roaming")
		}
		return filepath.Join(appData, "Microsoft", "Windows", "Start Menu",
			"Programs", "Startup", "bansos-router.cmd")
	}
	return ""
}

var systemdQuote = strings.NewReplacer(
	`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)

func quoteSystemd(a string) string { return `"` + systemdQuote.Replace(a) + `"` }

var (
	xmlEscaper   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	xmlUnescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
)

// Render is TS renderAutostart. The supervisor owns the daemon, so it
// runs in the foreground ("daemon"); the startup folder has no
// supervisor, so it detaches ("start --bg").
func Render(env Env) string {
	switch managerFor(env.Platform) {
	case "systemd":
		extraPaths := strings.Join([]string{
			filepath.Join(env.Home, ".bun", "bin"),
			filepath.Join(env.Home, ".npm-global", "bin"),
			filepath.Join(env.Home, ".local", "bin"),
			"/usr/local/bin",
			"/usr/bin",
		}, ":")
		quoted := make([]string, 0, len(env.Command)+1)
		for _, a := range append(append([]string{}, env.Command...), "daemon") {
			quoted = append(quoted, quoteSystemd(a))
		}
		return strings.Join([]string{
			"[Unit]",
			"Description=bansos-router daemon",
			"",
			"[Service]",
			`Environment="PATH=` + extraPaths + `"`,
			"ExecStart=" + strings.Join(quoted, " "),
			"Restart=on-failure",
			"RestartSec=5",
			"",
			"[Install]",
			"WantedBy=default.target",
			"",
		}, "\n")
	case "launchd":
		lines := []string{
			`<?xml version="1.0" encoding="UTF-8"?>`,
			`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`,
			`<plist version="1.0">`,
			"<dict>",
			"  <key>Label</key><string>" + label + "</string>",
			"  <key>ProgramArguments</key>",
			"  <array>",
		}
		for _, a := range append(append([]string{}, env.Command...), "daemon") {
			lines = append(lines, "    <string>"+xmlEscaper.Replace(a)+"</string>")
		}
		lines = append(lines,
			"  </array>",
			"  <key>RunAtLoad</key><true/>",
			"  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>",
			"</dict>",
			"</plist>",
			"",
		)
		return strings.Join(lines, "\n")
	case "startup-folder":
		quoted := make([]string, len(env.Command))
		for i, a := range env.Command {
			quoted[i] = `"` + strings.ReplaceAll(a, "%", "%%") + `"`
		}
		return strings.Join([]string{
			"@echo off",
			strings.Join(quoted, " ") + " start --bg",
			"",
		}, "\r\n")
	}
	return ""
}

var (
	systemdArgRE = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)
	launchdArrRE = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>(.*?)</array>`)
	plistStrRE   = regexp.MustCompile(`(?s)<string>(.*?)</string>`)
	quotedRE     = regexp.MustCompile(`"([^"]*)"`)
	systemdEscRE = regexp.MustCompile(`\\(.)`)
	winAbsRE     = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

func parseCommand(manager, text string) []string {
	out := []string{}
	switch manager {
	case "systemd":
		line := ""
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, "ExecStart=") {
				line = l
				break
			}
		}
		for _, m := range systemdArgRE.FindAllStringSubmatch(line, -1) {
			v := systemdEscRE.ReplaceAllString(m[1], "$1")
			v = strings.ReplaceAll(v, "%%", "%")
			v = strings.ReplaceAll(v, "$$", "$")
			out = append(out, v)
		}
	case "launchd":
		array := ""
		if m := launchdArrRE.FindStringSubmatch(text); m != nil {
			array = m[1]
		}
		for _, m := range plistStrRE.FindAllStringSubmatch(array, -1) {
			out = append(out, xmlUnescaper.Replace(m[1]))
		}
	default: // startup-folder
		for _, m := range quotedRE.FindAllStringSubmatch(text, -1) {
			out = append(out, strings.ReplaceAll(m[1], "%%", "%"))
		}
	}
	return out
}

func unsupportedReason(env Env) string {
	manager := managerFor(env.Platform)
	if manager == "" {
		return "starting at login is not supported on " + env.Platform
	}
	if manager == "systemd" {
		if ok, _ := env.run("systemctl", "--user", "show-environment"); !ok {
			return "systemd user services are not available here; add `bansos start --bg` to your desktop's startup applications instead"
		}
	}
	return ""
}

func isAbs(a string) bool {
	return filepath.IsAbs(a) || winAbsRE.MatchString(a)
}

// GetStatus is TS autostartStatus.
func GetStatus(env Env) Status {
	manager := managerFor(env.Platform)
	file := Path(env)
	reason := unsupportedReason(env)
	installed := false
	var command []string
	if file != "" {
		if data, err := os.ReadFile(file); err == nil {
			installed = true
			if manager != "" {
				command = parseCommand(manager, string(data))
			}
		}
	}
	enabled := installed
	if manager == "systemd" && reason == "" {
		_, stdout := env.run("systemctl", "--user", "is-enabled", unitName)
		enabled = strings.TrimSpace(stdout) == "enabled"
	}
	broken := false
	for _, a := range command {
		if isAbs(a) {
			if _, err := os.Stat(a); err != nil {
				broken = true
			}
		}
	}
	st := Status{
		Supported: reason == "",
		Reason:    reason,
		Enabled:   enabled,
		Path:      file,
		Command:   command,
		Broken:    broken,
	}
	if manager != "" {
		st.Manager = &manager
	}
	return st
}

// Enable is TS enableAutostart. startNow is false when a daemon already
// runs, so the service waits for the next login instead of racing it
// for the port.
func Enable(startNow bool, env Env) (Status, error) {
	if reason := unsupportedReason(env); reason != "" {
		return Status{}, errors.New(reason)
	}
	file := Path(env)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return Status{}, err
	}
	if err := os.WriteFile(file, []byte(Render(env)), 0o644); err != nil {
		return Status{}, err
	}
	switch managerFor(env.Platform) {
	case "systemd":
		env.run("systemctl", "--user", "daemon-reload")
		args := []string{"--user", "enable"}
		if startNow {
			args = append(args, "--now")
		}
		args = append(args, unitName)
		if ok, _ := env.run("systemctl", args...); !ok {
			_ = os.Remove(file)
			return Status{}, errors.New("systemctl --user enable " + unitName +
				" failed; check: systemctl --user status " + unitName)
		}
	case "launchd":
		if startNow && env.UID != nil {
			env.run("launchctl", "bootstrap", "gui/"+strconv.Itoa(*env.UID), file)
		}
	}
	return GetStatus(env), nil
}

// Disable is TS disableAutostart: it leaves a running daemon alone,
// turning this off only stops the next login from starting one.
func Disable(env Env) Status {
	file := Path(env)
	systemd := managerFor(env.Platform) == "systemd" && unsupportedReason(env) == ""
	if systemd {
		env.run("systemctl", "--user", "disable", unitName)
	}
	if file != "" {
		_ = os.Remove(file)
	}
	if systemd {
		env.run("systemctl", "--user", "daemon-reload")
	}
	return GetStatus(env)
}

// RestartManaged is TS restartManaged: restart through the manager
// that runs the daemon so it stays supervised; "" when no manager
// runs it.
func RestartManaged(env Env) (string, error) {
	switch managerFor(env.Platform) {
	case "systemd":
		if unsupportedReason(env) != "" {
			return "", nil
		}
		if ok, _ := env.run("systemctl", "--user", "is-active", unitName); !ok {
			return "", nil
		}
		if ok, _ := env.run("systemctl", "--user", "restart", unitName); !ok {
			return "", errors.New("systemctl --user restart " + unitName +
				" failed; check: systemctl --user status " + unitName)
		}
		return "systemd", nil
	case "launchd":
		if env.UID == nil {
			return "", nil
		}
		target := "gui/" + strconv.Itoa(*env.UID) + "/" + label
		ok, stdout := env.run("launchctl", "print", target)
		// loaded is not enough: after bansos stop the agent stays loaded
		// but idle, and a manual daemon may own the port
		if !ok || !regexp.MustCompile(`(?m)^\s*state = running$`).MatchString(stdout) {
			return "", nil
		}
		if ok, _ := env.run("launchctl", "kickstart", "-k", target); !ok {
			return "", errors.New("launchctl kickstart -k " + target + " failed")
		}
		return "launchd", nil
	}
	return "", nil
}
