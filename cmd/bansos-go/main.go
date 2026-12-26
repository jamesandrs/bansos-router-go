// Command bansos-go is the Go port of bansos-router: a local daemon
// routing chat requests across free model providers.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/autostart"
	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/logger"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/server"
	"github.com/jamesandrs/bansos-router-go/internal/setup"
	"github.com/jamesandrs/bansos-router-go/internal/state"
	"github.com/jamesandrs/bansos-router-go/internal/tlsroots"
)

// version is stamped by GoReleaser via -ldflags.
var version = "0.1.0"

const defaultPort = 17070
const maxPort = 17090

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	jsonOut := false
	filtered := args[:0:0]
	for _, a := range args {
		if a == "--json" {
			jsonOut = true
		} else {
			filtered = append(filtered, a)
		}
	}
	args = filtered
	if len(args) == 0 {
		usage()
		return 0
	}
	// CA bundle loading is the dominant cold-start cost on Termux;
	// version/help/config never dial, so skip it for them.
	switch args[0] {
	case "--version", "-v", "version", "--help", "-h", "help", "config":
	default:
		tlsroots.Install()
	}
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Println(version)
	case "--help", "-h", "help":
		if len(args) > 1 {
			fmt.Printf("bansos-go %s: see bansos-go --help\n", args[1])
		} else {
			usage()
		}
	case "config":
		cfg, invalid := config.Load(config.ConfigFile())
		if invalid {
			fmt.Fprintf(os.Stderr, "%s is not a valid JSON object; using defaults\n", config.ConfigFile())
		}
		out, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Println(string(out))
	case "daemon":
		return runDaemon(args[1:])
	case "start":
		return runStart(args[1:])
	case "stop":
		return runStop(args[1:])
	case "restart":
		return runRestart(args[1:])
	case "status":
		return runStatus(jsonOut)
	case "models":
		return runModels(jsonOut)
	case "refresh":
		return daemonPost("/bansos-go/refresh", jsonOut)
	case "usage":
		return runUsage(jsonOut)
	case "logs":
		return runLogs(args[1:])
	case "ping":
		return runPing(args[1:], jsonOut)
	case "doctor":
		return runDoctor(jsonOut)
	case "setup":
		return runSetup(args[1:])
	case "autostart":
		return runAutostart(args[1:], jsonOut)
	case "relay":
		return runRelay(args[1:])
	case "backup":
		return runBackup(args[1:])
	case "restore":
		return runRestore(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "bansos-go: unknown command %q\n", args[0])
		usage()
		return 1
	}
	return 0
}

func usage() {
	fmt.Print(`bansos-go - free, keyless coding models for every agent harness

Usage:
  bansos-go <command> [flags]

Commands:
  start       start the daemon (--bg = detached)
  stop        stop the daemon started here (--all for every daemon)
  restart     restart the daemon
  setup       write harness config files: setup <harness...> [--model M | --models a,b | --upstream u] [--dry-run] [--undo]
              harnesses: claude-code aider opencode codex hermes goose openclaw jcode 9router continue cline omp dsh
  status      daemon status
  models      list live catalog
  ping        probe health and latency of model(s)
  refresh     re-run catalog refresh
  logs        tail the daemon log live (--activity for events)
  usage       show request usage + token totals (--json)
  relay       manage relay egress
  autostart   start the daemon when you log in (on/off/status; not on Android/Termux)
  doctor      diagnose setup
  backup      export config, usage history, and relay state to json
  restore     restore config and usage history from a backup file
  config      print effective config

Global flags:
  --json      structured output on status / models / ping
  --version   print version
  --help      this help

Defaults: port 17070 (auto-bumps to 17090), bind 127.0.0.1,
state at ~/.bansos/, log at ~/.bansos/logs/bansosd.log
`)
}

// ------------------------------------------------------------ daemon

type startFlags struct {
	port    int
	hasPort bool
	bind    string
	hasBind bool
	bg      bool
	bgChild bool
	unsafe  bool
}

func parseStart(args []string) (startFlags, error) {
	var f startFlags
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--bg":
			f.bg = true
		case "--bg-child":
			f.bgChild = true
		case "--unsafe-allow-non-loopback":
			f.unsafe = true
		case "--port", "-p":
			i++
			if i >= len(args) {
				return f, fmt.Errorf("--port needs a value")
			}
			n, err := strconv.Atoi(args[i])
			if err != nil {
				return f, fmt.Errorf("invalid port %q", args[i])
			}
			f.port, f.hasPort = n, true
		case "--bind":
			i++
			if i >= len(args) {
				return f, fmt.Errorf("--bind needs a value")
			}
			f.bind, f.hasBind = args[i], true
		default:
			return f, fmt.Errorf("unknown flag %q", args[i])
		}
	}
	return f, nil
}

func (f startFlags) args() []string {
	out := []string{}
	if f.hasPort {
		out = append(out, "--port", strconv.Itoa(f.port))
	}
	if f.hasBind {
		out = append(out, "--bind", f.bind)
	}
	if f.unsafe {
		out = append(out, "--unsafe-allow-non-loopback")
	}
	return out
}

func runStart(args []string) int {
	f, err := parseStart(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go start: %v\n", err)
		return 1
	}
	if !f.bg {
		return runDaemon(args)
	}
	if url := runningURL(f); url != "" {
		fmt.Printf("bansos-go daemon already running at %s\n", url)
		return 0
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = os.MkdirAll(config.LogDir(), 0o755)
	cmd := exec.Command(exe, append([]string{"daemon"}, append(f.args(), "--bg-child")...)...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = nil, nil, nil
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	cfg, _ := config.Load(config.ConfigFile())
	port, bind := cfg.Port, cfg.Bind
	if f.hasPort {
		port = f.port
	}
	if f.hasBind {
		bind = f.bind
	}
	for i := 0; i < 100; i++ {
		if st := readState(); st != nil && st.Pid == pid && st.Port != 0 {
			port, bind = st.Port, st.Bind
			break
		}
		if !alive(pid) {
			fmt.Fprintf(os.Stderr, "bansos-go start --bg: daemon exited before binding; check the log: %s\n", config.LogFile())
			return 1
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Printf("\n● bansos-go daemon started in background (pid %d)\n  ├── Web UI   : http://%s:%d\n  ├── API Base : http://%s:%d/v1\n  └── Log file : %s\n\nwatch logs live with: bansos-go logs\n", pid, bind, port, bind, port, config.LogFile())
	return 0
}

func runDaemon(args []string) int {
	f, err := parseStart(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go daemon: %v\n", err)
		return 1
	}
	cfg, _ := config.Load(config.ConfigFile())
	port, bind := cfg.Port, cfg.Bind
	if port == 0 {
		port = defaultPort
	}
	if f.hasPort {
		port = f.port
	}
	if f.hasBind {
		bind = f.bind
	}
	if !f.bgChild {
		if url := runningURL(f); url != "" {
			fmt.Printf("bansos-go daemon already running at %s\n", url)
			return 0
		}
	}
	_ = os.MkdirAll(config.LogDir(), 0o755)
	cleanupLogAtStart()
	logFile, err := os.OpenFile(config.LogFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go: cannot open log %s: %v\n", config.LogFile(), err)
	}
	out := io.Writer(os.Stdout)
	if logFile != nil {
		out = io.MultiWriter(os.Stdout, logFile)
		defer logFile.Close()
	}
	log := logger.New("bansos-go", out)
	if err := security.AssertBindAllowed(bind, cfg.Security, f.unsafe); err != nil {
		log.Error(err.Error(), nil)
		return 1
	}
	if warnings, err := state.LoadConfigWarnings(jsonv.Str(config.ConfigFile())); err == nil {
		for _, w := range warnings {
			log.Warn(w, nil)
		}
	}
	srv := server.New(server.Options{
		Config: cfg, Logger: log, Version: version,
		UnsafeAllowNonLoopback: f.unsafe,
	})
	var ln net.Listener
	for p := port; ; p++ {
		ln, err = net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(p)))
		if err == nil {
			port = p
			break
		}
		if p >= maxPort {
			log.Error(fmt.Sprintf("listen %s:%d: %v", bind, p, err), nil)
			return 1
		}
		log.Warn(fmt.Sprintf("port %d busy - trying %d", p, p+1), nil)
	}
	flags := map[string]any{}
	if f.hasPort {
		flags["port"] = f.port
	}
	if f.hasBind {
		flags["bind"] = f.bind
	}
	if f.unsafe {
		flags["unsafeAllowNonLoopback"] = true
	}
	_ = config.WriteJSONAtomic(config.StateFile(), map[string]any{
		"pid": os.Getpid(), "port": port, "bind": bind,
		"startedAt": time.Now().UnixMilli(), "flags": flags,
	})
	log.Info(fmt.Sprintf("bansos-go daemon listening on http://%s:%d", bind, port), nil)
	if os.Getenv("BANSOS_LOG") != "json" {
		fmt.Fprintf(out, "\n● bansos-go daemon online (port %d)\n  ├── Web UI   : http://%s:%d\n  └── API Base : http://%s:%d/v1\n\n", port, bind, port, bind, port)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		srv.RefreshCatalog(ctx)
		if cfg.RefreshIntervalMs > 0 {
			t := time.NewTicker(time.Duration(cfg.RefreshIntervalMs) * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					srv.RefreshCatalog(ctx)
				}
			}
		}
	}()
	// BANSOS_CPUPROFILE=<path>: capture a CPU profile for PGO
	// (default.pgo) or debugging; off unless set.
	if profPath := os.Getenv("BANSOS_CPUPROFILE"); profPath != "" {
		if pf, err := os.Create(profPath); err == nil {
			_ = pprof.StartCPUProfile(pf)
			defer func() { pprof.StopCPUProfile(); _ = pf.Close() }()
		}
	}
	httpSrv := &http.Server{Handler: srv.Handler()}
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Info("shutting down", nil)
		cancel()
		shutCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Error(err.Error(), nil)
		return 1
	}
	return 0
}

const (
	logRotateMaxBytes  = 5 * 1024 * 1024
	logKeepGenerations = 2 // .1 and .2
)

func cleanupLogAtStart() { pruneAndRotateLogs(config.LogDir(), config.LogFile()) }

// pruneAndRotateLogs prunes stale rotated generations, then rotates the
// active log if it exceeds logRotateMaxBytes. Best-effort: failures are
// reported to stderr (the file logger does not exist yet) and never
// block startup.
func pruneAndRotateLogs(dir, active string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "bansos-go: cannot read log dir %s: %v\n", dir, err)
		}
	} else {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "bansosd.log.") {
				continue
			}
			suffix := strings.TrimPrefix(name, "bansosd.log.")
			if suffix == "1" || suffix == "2" {
				continue
			}
			// any other bansosd.log.* (e.g. .3, .1.tmp, orphans) is stale
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "bansos-go: cannot remove stale log %s: %v\n", name, err)
			}
		}
	}
	info, err := os.Stat(active)
	if err != nil || info.IsDir() || info.Size() <= logRotateMaxBytes {
		return
	}
	if err := os.Rename(active+".1", active+".2"); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "bansos-go: cannot rotate %s.1: %v\n", active, err)
	}
	if err := os.Rename(active, active+".1"); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "bansos-go: cannot rotate %s: %v\n", active, err)
	}
}

// ------------------------------------------------------------ state/probe

type daemonState struct {
	Pid  int    `json:"pid"`
	Port int    `json:"port"`
	Bind string `json:"bind"`
}

func readState() *daemonState {
	data, err := os.ReadFile(config.StateFile())
	if err != nil {
		return nil
	}
	var st daemonState
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	return &st
}

func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

func baseURL() string {
	if st := readState(); st != nil && st.Port != 0 {
		bind := st.Bind
		if bind == "" || bind == "0.0.0.0" || bind == "::" {
			bind = "127.0.0.1"
		}
		return fmt.Sprintf("http://%s:%d", bind, st.Port)
	}
	cfg, _ := config.Load(config.ConfigFile())
	port := cfg.Port
	if port == 0 {
		port = defaultPort
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func runningURL(f startFlags) string {
	port := (*float64)(nil)
	if f.hasPort {
		p := float64(f.port)
		port = &p
	}
	url, err := state.RunningDaemonUrl(port)
	if err == nil && url != nil {
		return *url
	}
	return ""
}

func daemonGet(path string) ([]byte, int, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(baseURL() + path)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}

func daemonPost(path string, jsonOut bool) int {
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Post(baseURL()+path, "application/json", strings.NewReader("{}"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go: daemon not reachable at %s. Start it with \"bansos-go start\"\n", baseURL())
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println(string(body))
	if resp.StatusCode >= 400 {
		return 1
	}
	return 0
}

// ------------------------------------------------------------ commands

func runStop(args []string) int {
	all := false
	for _, a := range args {
		if a == "--all" {
			all = true
		} else {
			fmt.Fprintf(os.Stderr, "bansos-go stop: unknown flag %q\n", a)
			return 1
		}
	}
	var pids []int
	st := readState()
	if all {
		pids = findDaemonPids()
		if st != nil && alive(st.Pid) && !contains(pids, st.Pid) {
			pids = append(pids, st.Pid)
		}
	} else if st != nil && alive(st.Pid) {
		pids = []int{st.Pid}
	} else if others := findDaemonPids(); len(others) > 0 {
		fmt.Printf("no daemon recorded in state.json, but %d other daemon(s) are running\n  stop them with: bansos-go stop --all\n", len(others))
		return 0
	}
	if len(pids) == 0 {
		fmt.Println("no daemon running")
		return 0
	}
	for _, pid := range pids {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
	}
	survivors := waitExit(pids, 5*time.Second)
	for _, pid := range survivors {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
	survivors = waitExit(survivors, 2*time.Second)
	_ = os.Remove(config.StateFile())
	fmt.Printf("stopped %d daemon(s)\n", len(pids)-len(survivors))
	if len(survivors) > 0 {
		fmt.Fprintf(os.Stderr, "bansos-go stop: pid %v did not exit\n", survivors)
		return 1
	}
	return 0
}

func contains(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func waitExit(pids []int, timeout time.Duration) []int {
	deadline := time.Now().Add(timeout)
	for {
		var alivePids []int
		for _, pid := range pids {
			if alive(pid) {
				alivePids = append(alivePids, pid)
			}
		}
		if len(alivePids) == 0 || time.Now().After(deadline) {
			return alivePids
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func findDaemonPids() []int {
	var pids []int
	self := os.Getpid()
	if runtime.GOOS == "linux" {
		entries, _ := os.ReadDir("/proc")
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == self {
				continue
			}
			data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			if err != nil {
				continue
			}
			parts := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
			if len(parts) == 0 {
				continue
			}
			base := filepath.Base(parts[0])
			if (base == "bansos-go" || base == "bansos" || base == "bansosd") &&
				(len(parts) == 1 || parts[1] == "daemon" || parts[1] == "start" || strings.HasPrefix(parts[1], "--")) {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == self {
			continue
		}
		base := filepath.Base(fields[1])
		if base == "bansos-go" || base == "bansos" || base == "bansosd" {
			if len(fields) == 2 || fields[2] == "daemon" || fields[2] == "start" || strings.HasPrefix(fields[2], "--") {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

func runRestart(args []string) int {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, "bansos-go restart: takes no flags (got %q)\n", args[0])
		return 1
	}
	if code := runStop(nil); code != 0 {
		return code
	}
	return runStart([]string{"--bg"})
}

func runStatus(jsonOut bool) int {
	body, code, err := daemonGet("/bansos-go/status")
	if err != nil || code != 200 {
		if jsonOut {
			fmt.Println(`{"ok":false,"daemons":[]}`)
		} else {
			fmt.Fprintf(os.Stderr, "bansos-go: no daemon reachable at %s, start one with \"bansos-go start\"\n", baseURL())
		}
		return 1
	}
	if jsonOut {
		fmt.Println(string(body))
		return 0
	}
	var st struct {
		Version    string   `json:"version"`
		Port       int      `json:"port"`
		ModelCount int      `json:"modelCount"`
		Models     []string `json:"models"`
		Relay      *struct {
			Enabled bool   `json:"enabled"`
			URL     string `json:"url"`
		} `json:"relay"`
	}
	_ = json.Unmarshal(body, &st)
	fmt.Printf("daemon:   ok (port %d)\n", st.Port)
	if st.Version != "" {
		fmt.Printf("version:  %s\n", st.Version)
	}
	fmt.Printf("models:   %d\n", st.ModelCount)
	if st.Relay != nil && st.Relay.Enabled && st.Relay.URL != "" {
		fmt.Printf("relay:    on (%s)\n", st.Relay.URL)
	} else {
		fmt.Println("relay:    off (direct)")
	}
	fmt.Printf("alive:    %s\n", strings.Join(st.Models, ", "))
	return 0
}

func runModels(jsonOut bool) int {
	body, code, err := daemonGet("/v1/models")
	if err != nil || code != 200 {
		fmt.Fprintf(os.Stderr, "bansos-go: daemon not reachable at %s. Start it with \"bansos-go start\"\n", baseURL())
		return 1
	}
	if jsonOut {
		fmt.Println(string(body))
		return 0
	}
	var doc struct {
		Data []struct {
			ID     string `json:"id"`
			Source string `json:"source"`
		} `json:"data"`
		CatalogReady bool `json:"catalog_ready"`
	}
	_ = json.Unmarshal(body, &doc)
	for _, m := range doc.Data {
		fmt.Printf("%s\t%s\n", m.ID, m.Source)
	}
	fmt.Printf("%d model(s), catalog_ready=%v\n", len(doc.Data), doc.CatalogReady)
	return 0
}

func runUsage(jsonOut bool) int {
	body, code, err := daemonGet("/bansos-go/usage")
	if err != nil || code != 200 {
		fmt.Fprintf(os.Stderr, "bansos-go usage: daemon not reachable at %s. Start it with \"bansos-go start\"\n", baseURL())
		return 1
	}
	if jsonOut {
		fmt.Println(string(body))
		return 0
	}
	var pretty json.RawMessage = body
	out, err := json.MarshalIndent(pretty, "", "  ")
	if err == nil {
		fmt.Println(string(out))
	} else {
		fmt.Println(string(body))
	}
	return 0
}

func runLogs(args []string) int {
	for _, a := range args {
		if a == "--activity" {
			body, code, err := daemonGet("/bansos-go/events?limit=100")
			if err != nil || code != 200 {
				fmt.Fprintf(os.Stderr, "bansos-go logs: daemon not reachable at %s\n", baseURL())
				return 1
			}
			fmt.Println(string(body))
			return 0
		}
	}
	f, err := os.Open(config.LogFile())
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go logs: no log file at %s\n", config.LogFile())
		return 1
	}
	defer f.Close()
	info, _ := f.Stat()
	start := info.Size() - 64*1024
	if start < 0 {
		start = 0
	}
	_, _ = f.Seek(start, io.SeekStart)
	data, _ := io.ReadAll(f)
	lines := strings.Split(string(data), "\n")
	if len(lines) > 50 {
		lines = lines[len(lines)-50:]
	}
	fmt.Println(strings.Join(lines, "\n"))
	fmt.Println("(watching the daemon log, Ctrl+C to stop)")
	offset := info.Size()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	for {
		select {
		case <-sig:
			return 0
		case <-time.After(500 * time.Millisecond):
			info, err := os.Stat(config.LogFile())
			if err != nil {
				fmt.Println("\nbansos-go logs: log file removed, stopping")
				return 0
			}
			if info.Size() < offset {
				offset = 0
			}
			if info.Size() > offset {
				_, _ = f.Seek(offset, io.SeekStart)
				_, _ = io.Copy(os.Stdout, f)
				offset = info.Size()
			}
		}
	}
}

func runPing(args []string, jsonOut bool) int {
	model := "big-pickle"
	if len(args) > 0 {
		model = args[0]
	}
	payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":1}`, model)
	start := time.Now()
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Post(baseURL()+"/v1/chat/completions", "application/json", strings.NewReader(payload))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go ping: daemon not reachable at %s\n", baseURL())
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	ms := time.Since(start).Milliseconds()
	if jsonOut {
		fmt.Printf(`{"model":%q,"status":%d,"durationMs":%d}`+"\n", model, resp.StatusCode, ms)
	} else if resp.StatusCode == 200 {
		fmt.Printf("✓ %s %dms\n", model, ms)
	} else {
		fmt.Printf("✗ %s HTTP %d %dms %s\n", model, resp.StatusCode, ms, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != 200 {
		return 1
	}
	return 0
}

func runDoctor(jsonOut bool) int {
	body, code, err := daemonGet("/bansos-go/doctor")
	if err == nil && code == 200 {
		fmt.Println(string(body))
		return 0
	}
	cfg, invalid := config.Load(config.ConfigFile())
	fmt.Printf("config: %s (invalid=%v, port=%d bind=%s)\n", config.ConfigFile(), invalid, cfg.Port, cfg.Bind)
	fmt.Printf("daemon: not reachable at %s\n", baseURL())
	fmt.Printf("binary: bansos-go %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	return 1
}

func runSetup(args []string) int {
	var harnesses []string
	opts := setup.Options{BaseURL: baseURL() + "/v1"}
	splitList := func(v string) []string {
		var out []string
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out
	}
	undo := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, value, hasValue := a, "", false
		if j := strings.Index(a, "="); strings.HasPrefix(a, "--") && j > 0 {
			name, value, hasValue = a[:j], a[j+1:], true
		}
		next := func() (string, bool) {
			if hasValue {
				return value, true
			}
			i++
			if i >= len(args) {
				fmt.Fprintf(os.Stderr, "bansos-go setup: %s needs a value\n", name)
				return "", false
			}
			return args[i], true
		}
		switch name {
		case "--model":
			v, ok := next()
			if !ok {
				return 1
			}
			opts.Model = v
		case "--models":
			v, ok := next()
			if !ok {
				return 1
			}
			opts.Models = append(opts.Models, splitList(v)...)
		case "--upstream", "--upstreams":
			v, ok := next()
			if !ok {
				return 1
			}
			opts.Upstreams = append(opts.Upstreams, splitList(v)...)
		case "--dry-run":
			opts.DryRun = true
		case "--undo":
			undo = true
		case "--help", "-h":
			fmt.Printf("usage: bansos-go setup <harness...> [--model M | --models a,b | --upstream u] [--dry-run] [--undo]\nharnesses: %s\n", strings.Join(setup.IDs(), " "))
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "bansos-go setup: unknown flag %q\n", a)
				return 1
			}
			harnesses = append(harnesses, a)
		}
	}
	if len(harnesses) == 0 {
		fmt.Fprintf(os.Stderr, "bansos-go setup: specify at least one harness (%s)\n", strings.Join(setup.IDs(), ", "))
		return 1
	}
	symbols := map[string]string{"ok": "✓", "removed": "✗", "skip": "·", "error": "✗"}
	failed := 0
	for _, id := range harnesses {
		info, ok := setup.Lookup(id)
		if !ok {
			fmt.Fprintf(os.Stderr, "bansos-go setup: unknown harness %q (supported: %s)\n", id, strings.Join(setup.IDs(), ", "))
			failed++
			continue
		}
		fmt.Printf("\n%s (%s):\n", info.Name, info.Wire)
		var result setup.Result
		var err error
		if undo {
			result, err = setup.Undo(id, opts)
		} else {
			result, err = setup.Apply(id, opts)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "bansos-go setup: %v\n", err)
			failed++
			continue
		}
		for _, line := range result.Lines {
			if line.Kind == "info" {
				fmt.Println(line.Text)
			} else if line.Kind == "error" {
				fmt.Fprintf(os.Stderr, "  %s %s\n", symbols[line.Kind], line.Text)
			} else {
				fmt.Printf("  %s %s\n", symbols[line.Kind], line.Text)
			}
		}
		failed += result.Failures
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// ------------------------------------------------------------ autostart

// runAutostart mirrors TS runAutostart (src/cli/autostart.ts) on top of
// internal/autostart, which renders the TS-exact unit/plist/cmd.
func runAutostart(args []string, jsonOut bool) int {
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	if runtime.GOOS == "android" {
		fmt.Println("autostart is not supported on Android/Termux; start manually with: bansos-go start --bg")
		if action == "status" {
			return 0
		}
		return 1
	}
	env := autostart.DefaultEnv()
	print := func(st autostart.Status) {
		if jsonOut {
			data, _ := json.MarshalIndent(st, "", "  ")
			fmt.Println(string(data))
			return
		}
		printAutostartStatus(st)
	}
	switch action {
	case "status":
		print(autostart.GetStatus(env))
		return 0
	case "on":
		running := false
		if url, err := state.RunningDaemonUrl(nil); err == nil && url != nil {
			running = true
		}
		st, err := autostart.Enable(!running, env)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bansos-go autostart: %v\n", err)
			return 1
		}
		print(st)
		if jsonOut {
			return 0
		}
		manager := ""
		if st.Manager != nil {
			manager = *st.Manager
		}
		switch {
		case manager == "startup-folder" && running:
			fmt.Println("bansos-go will start at your next login.")
		case manager == "startup-folder":
			fmt.Println(`bansos-go will start at your next login; run "bansos-go start --bg" to start it now.`)
		case running:
			fmt.Println("the daemon you are running now keeps going; the service takes over at your next login.")
		default:
			fmt.Println("started now, and at every login.")
		}
		if manager == "systemd" {
			fmt.Println("to start before you log in: loginctl enable-linger $USER")
		}
		return 0
	case "off":
		print(autostart.Disable(env))
		if !jsonOut {
			fmt.Println(`a daemon that is running now keeps going; stop it with "bansos-go stop".`)
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "bansos-go autostart: unknown subcommand %q (use on, off or status)\n", action)
	return 1
}

func printAutostartStatus(st autostart.Status) {
	if !st.Supported {
		fmt.Printf("autostart: unsupported (%s)\n", st.Reason)
		return
	}
	manager := ""
	if st.Manager != nil {
		manager = *st.Manager
	}
	stateWord := "off"
	if st.Enabled {
		stateWord = "on"
	}
	fmt.Printf("autostart: %s (%s)\n", stateWord, manager)
	if st.Path != "" {
		suffix := ""
		if !st.Enabled && len(st.Command) == 0 {
			suffix = " (not installed)"
		}
		fmt.Printf("file:      %s%s\n", st.Path, suffix)
	}
	if len(st.Command) > 0 {
		fmt.Printf("command:   %s\n", strings.Join(st.Command, " "))
	}
	if st.Broken {
		fmt.Println(`warning:   the command points at a path that no longer exists; run "bansos-go autostart on" again`)
	}
}

// ------------------------------------------------------------ relay/backup

func runRelay(args []string) int {
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	switch action {
	case "status", "list":
		body, code, err := daemonGet("/bansos-go/relay")
		if err != nil || code != 200 {
			fmt.Fprintf(os.Stderr, "bansos-go relay: daemon not reachable at %s\n", baseURL())
			return 1
		}
		fmt.Println(string(body))
		return 0
	case "on", "use":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: bansos-go relay on <url>")
			return 1
		}
		return daemonPostJSON("/bansos-go/relay", map[string]any{"url": args[1], "enabled": true})
	case "off":
		return daemonPostJSON("/bansos-go/relay", map[string]any{"enabled": false})
	case "remove":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: bansos-go relay remove <url>")
			return 1
		}
		return daemonPostJSON("/bansos-go/relay", map[string]any{"remove": args[1]})
	default:
		fmt.Fprintf(os.Stderr, "bansos-go relay: unknown action %q (status|list|on|off|use|remove)\n", action)
		return 1
	}
}

func daemonPostJSON(path string, payload map[string]any) int {
	data, _ := json.Marshal(payload)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(baseURL()+path, "application/json", strings.NewReader(string(data)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go: daemon not reachable at %s\n", baseURL())
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println(string(body))
	if resp.StatusCode >= 400 {
		return 1
	}
	return 0
}

func runBackup(args []string) int {
	body, code, err := daemonGet("/bansos-go/backup")
	if err != nil || code != 200 {
		fmt.Fprintf(os.Stderr, "bansos-go backup: daemon not reachable at %s\n", baseURL())
		return 1
	}
	if len(args) > 0 {
		if err := os.WriteFile(args[0], body, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("backup written to %s\n", args[0])
		return 0
	}
	fmt.Println(string(body))
	return 0
}

func runRestore(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: bansos-go restore <backup-file.json>")
		return 1
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(baseURL()+"/bansos-go/restore", "application/json", strings.NewReader(string(data)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bansos-go restore: daemon not reachable at %s\n", baseURL())
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println(string(body))
	if resp.StatusCode >= 400 {
		return 1
	}
	return 0
}

var _ = bufio.NewReader
var _ = sort.Strings
