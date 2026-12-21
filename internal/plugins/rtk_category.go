package plugins

import (
	"fmt"
	"regexp"
	"strings"
)

// Category-aware RTK compression, modelled on 9router-go's
// internal/tokensaver (itself a port of 9router open-sse/rtk, the
// RTK/Rust-Token-Killer filter idea): detect what kind of tool
// output this is and drop the noise that category is known for,
// keeping errors/failures/summaries verbatim. Runs only above the
// level threshold (CompressToolText gates), before the generic
// head/tail truncation, which still caps whatever remains.

var (
	reGitLogLine   = regexp.MustCompile(`^([a-f0-9]{7,40}\s|commit\s[a-f0-9]{7,})`)
	reTsError      = regexp.MustCompile(`error TS\d+:`)
	reEsLintError  = regexp.MustCompile(`\d+:\d+\s+error\s+`)
	reGoBuildError = regexp.MustCompile(`(?m)^.*\.go:\d+:\d+: `)
	reDockerPs     = regexp.MustCompile(`(?m)^CONTAINER ID\s+IMAGE`)
	reKubectlGet   = regexp.MustCompile(`(?m)^NAME\s+(?:READY\s+STATUS|TYPE\s+CLUSTER-IP)`)
	reLsLine       = regexp.MustCompile(`^[dcbsp-][rwx-]{9}\s+`)
	rePsAux        = regexp.MustCompile(`(?mi)^USER\s+PID\s+%(?:CPU|MEM)`)
	reReadGutter   = regexp.MustCompile(`^\s*\d+(?:→|\||\t) ?`)
	reBase64Line   = regexp.MustCompile(`^[A-Za-z0-9+/=_-]{120,}$`)
	reProgress     = regexp.MustCompile(`(?i)^\s*(compiling|downloading|fetching|resolving|installing|building|bundling|transforming|rendering chunks|progress[: ]|\[\d+/\d+\]|#\d+ \[|=> \[|layer |pulling|extracting|waiting)`)
	reKeepSignal   = regexp.MustCompile(`(?i)(error|fail|panic|warning|warn|exception|traceback|✗|×|not ok|--- FAIL|FAIL[: ]|passed|failed|tests?:|test suites?:|build (succeeded|failed)|finished|done in|added \d+ packages|removed \d+ packages|audited \d+)`)
)

// detectRTKCategory classifies tool output; "" means generic.
func detectRTKCategory(s string) string {
	trimmed := strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(trimmed, "diff --git") || strings.HasPrefix(trimmed, "--- a/"):
		return "git-diff"
	case strings.Contains(trimmed, "On branch ") ||
		strings.Contains(trimmed, "Changes to be committed:") ||
		strings.Contains(trimmed, "Changes not staged for commit:") ||
		strings.Contains(trimmed, "Untracked files:"):
		return "git-status"
	case reGitLogLine.MatchString(trimmed) && strings.Count(trimmed, "\ncommit ") > 2:
		return "git-log"
	case strings.Contains(trimmed, "=== FAILURES ===") ||
		strings.Contains(trimmed, "=== test session starts ===") ||
		strings.Contains(trimmed, "--- FAIL: ") || strings.Contains(trimmed, "--- PASS: ") ||
		strings.Contains(trimmed, "=== RUN ") ||
		(strings.Contains(trimmed, "Test Suites:") && strings.Contains(trimmed, "Tests:")) ||
		strings.Contains(trimmed, "expect(received).to"):
		return "test"
	case reTsError.MatchString(trimmed) || reEsLintError.MatchString(trimmed) ||
		reGoBuildError.MatchString(trimmed) ||
		strings.Contains(trimmed, "Module build failed") ||
		strings.Contains(trimmed, "Failed to compile") ||
		strings.Contains(trimmed, "[vite]") || strings.Contains(trimmed, "[webpack]") ||
		(strings.Contains(trimmed, "Compiling ") && strings.Contains(trimmed, "Finished")):
		return "build"
	case strings.Contains(trimmed, "npm WARN") || strings.Contains(trimmed, "npm ERR!") ||
		strings.Contains(trimmed, "packages are looking for funding") ||
		strings.Contains(trimmed, "Requirement already satisfied:") ||
		(strings.Contains(trimmed, "added ") && strings.Contains(trimmed, "packages in")):
		return "package"
	case reDockerPs.MatchString(trimmed) || reKubectlGet.MatchString(trimmed) ||
		rePsAux.MatchString(trimmed):
		return "container"
	case reLsLine.MatchString(trimmed) || strings.HasPrefix(trimmed, "total "):
		return "listing"
	}
	return ""
}

// compressByCategory returns the category-compressed text, or ""
// when no category matched / nothing was saved.
func compressByCategory(original string) string {
	// Read-gutter strip applies to any category: numbered file
	// reads (N→content) waste tokens on every line.
	text := stripReadGutter(original)
	cat := detectRTKCategory(text)
	var out string
	switch cat {
	case "git-diff":
		out = compressGitDiff(text)
	case "git-status":
		out = compressGitStatus(text)
	case "git-log":
		out = compressGitLog(text)
	case "test", "build", "package":
		out = compressSignalLines(text, cat)
	case "container", "listing":
		out = capLines(text, 120, cat)
	default:
		out = text
	}
	out = collapseBase64(out)
	if out == original {
		return ""
	}
	return out
}

func stripReadGutter(text string) string {
	lines := strings.Split(text, "\n")
	guttered := 0
	for _, l := range lines {
		if reReadGutter.MatchString(l) {
			guttered++
		}
	}
	if guttered < 10 || guttered*2 < len(lines) {
		return text
	}
	for i, l := range lines {
		lines[i] = reReadGutter.ReplaceAllString(l, "")
	}
	return strings.Join(lines, "\n")
}

func collapseBase64(text string) string {
	lines := strings.Split(text, "\n")
	changed := false
	for i, l := range lines {
		if reBase64Line.MatchString(strings.TrimSpace(l)) {
			lines[i] = fmt.Sprintf("[... base64 blob, %d chars omitted by RTK ...]", len(strings.TrimSpace(l)))
			changed = true
		}
	}
	if !changed {
		return text
	}
	return strings.Join(lines, "\n")
}

func compressGitStatus(text string) string {
	out := []string{}
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "(use \"git ") || strings.HasPrefix(t, "(commit or discard") {
			continue
		}
		out = append(out, l)
	}
	return capLines(strings.Join(out, "\n"), 200, "git-status")
}

func compressGitLog(text string) string {
	out := []string{}
	for _, l := range strings.Split(text, "\n") {
		// Keep commit line + subject; drop author/date/blank/body.
		if strings.HasPrefix(l, "commit ") || reGitLogLine.MatchString(l) {
			out = append(out, l)
			continue
		}
		if strings.HasPrefix(l, "    ") && len(out) > 0 &&
			!strings.HasPrefix(out[len(out)-1], "    ") {
			out = append(out, strings.TrimSpace(l))
		}
	}
	if len(out) == 0 {
		return text
	}
	return capLines(strings.Join(out, "\n"), 200, "git-log")
}

func compressGitDiff(text string) string {
	out := []string{}
	contextRun := 0
	flush := func() {
		if contextRun > 3 {
			out = append(out, fmt.Sprintf("[... %d context lines omitted by RTK ...]", contextRun-3))
		}
		contextRun = 0
	}
	for _, l := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git"), strings.HasPrefix(l, "--- "),
			strings.HasPrefix(l, "+++ "), strings.HasPrefix(l, "@@"),
			strings.HasPrefix(l, "+"), strings.HasPrefix(l, "-"),
			strings.HasPrefix(l, "index "), strings.HasPrefix(l, "new file"),
			strings.HasPrefix(l, "deleted file"), strings.HasPrefix(l, "rename "),
			strings.HasPrefix(l, "Binary files"):
			flush()
			out = append(out, l)
		default:
			contextRun++
			if contextRun <= 3 {
				out = append(out, l)
			}
		}
	}
	flush()
	return strings.Join(out, "\n")
}

// compressSignalLines keeps error/failure/summary lines verbatim and
// collapses progress noise; non-signal lines are kept only around
// signal lines (2 lines of context) so failure context survives.
func compressSignalLines(text, cat string) string {
	lines := strings.Split(text, "\n")
	keep := make([]bool, len(lines))
	for i, l := range lines {
		if reKeepSignal.MatchString(l) {
			for j := max(0, i-2); j <= min(len(lines)-1, i+2); j++ {
				keep[j] = true
			}
		}
	}
	// Always keep head and tail (command echo + final summary).
	for i := 0; i < min(5, len(lines)); i++ {
		keep[i] = true
	}
	for i := max(0, len(lines)-10); i < len(lines); i++ {
		keep[i] = true
	}
	out := []string{}
	omitted := 0
	flush := func() {
		if omitted > 0 {
			out = append(out, fmt.Sprintf("[... %d %s lines omitted by RTK ...]", omitted, cat))
			omitted = 0
		}
	}
	for i, l := range lines {
		if keep[i] && !reProgress.MatchString(l) {
			flush()
			out = append(out, l)
		} else if keep[i] && reKeepSignal.MatchString(l) {
			flush()
			out = append(out, l)
		} else {
			omitted++
		}
	}
	flush()
	return strings.Join(out, "\n")
}

func capLines(text string, maxLines int, cat string) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	head := maxLines * 2 / 3
	tail := maxLines - head
	out := append([]string{}, lines[:head]...)
	out = append(out, fmt.Sprintf("[... %d %s lines omitted by RTK ...]", len(lines)-maxLines, cat))
	out = append(out, lines[len(lines)-tail:]...)
	return strings.Join(out, "\n")
}
