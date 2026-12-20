// Package update: Update check/notice logic.
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/update.md.
package update

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/tlsroots"
)

// version is VERSION in src/update.ts, from package.json "version".
const version = "0.1.0"

const (
	cacheTTLms = 24 * 60 * 60 * 1000
	retryMs    = 60 * 60 * 1000
)

// --- JS value semantics -----------------------------------------------------

func markerStr(v jsonv.Value, key string) (string, bool) {
	if v.Kind() != jsonv.KindObject || v.Len() != 1 {
		return "", false
	}
	inner, ok := v.Get(key)
	if !ok {
		return "", false
	}
	return inner.AsString()
}

func truthy(v jsonv.Value) bool {
	if v.IsUndefined() || v.IsNull() {
		return false
	}
	if s, ok := markerStr(v, "$num"); ok {
		return s != "NaN" && s != "-0"
	}
	if s, ok := markerStr(v, "$bigint"); ok {
		return strings.Trim(s, "-0") != ""
	}
	if units, ok := jsonv.StringUnits(v); ok && v.Kind() == jsonv.KindObject {
		return len(units) > 0
	}
	switch v.Kind() {
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return b
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return f != 0 && !math.IsNaN(f)
	case jsonv.KindString:
		s, _ := v.AsString()
		return s != ""
	}
	return true
}

func jsNumber(v jsonv.Value) float64 {
	if v.IsUndefined() {
		return math.NaN()
	}
	if s, ok := markerStr(v, "$num"); ok {
		switch s {
		case "NaN":
			return math.NaN()
		case "Infinity":
			return math.Inf(1)
		case "-Infinity":
			return math.Inf(-1)
		case "-0":
			return math.Copysign(0, -1)
		}
	}
	if s, ok := markerStr(v, "$bigint"); ok {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	}
	switch v.Kind() {
	case jsonv.KindNull:
		return 0
	case jsonv.KindBool:
		if b, _ := v.AsBool(); b {
			return 1
		}
		return 0
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return f
	case jsonv.KindString:
		s, _ := v.AsString()
		return parseJSNumberString(s)
	case jsonv.KindArray:
		return parseJSNumberString(jsString(v))
	}
	return math.NaN()
}

func parseJSNumberString(s string) float64 {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	lower := strings.ToLower(t)
	for _, p := range []struct {
		prefix string
		base   int
	}{{"0x", 16}, {"0o", 8}, {"0b", 2}} {
		if strings.HasPrefix(lower, p.prefix) {
			n, err := strconv.ParseInt(t[2:], p.base, 64)
			if err != nil {
				return math.NaN()
			}
			return float64(n)
		}
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

func jsNumString(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		return "0"
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		parts := strings.Split(s, "e")
		exp := strings.TrimLeft(parts[1], "+-0")
		if exp == "" {
			exp = "0"
		}
		sign := "+"
		if strings.HasPrefix(parts[1], "-") {
			sign = "-"
		}
		return parts[0] + "e" + sign + exp
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func jsString(v jsonv.Value) string {
	if v.IsUndefined() {
		return "undefined"
	}
	if s, ok := markerStr(v, "$num"); ok {
		if s == "-0" {
			return "0"
		}
		return s
	}
	if s, ok := markerStr(v, "$bigint"); ok {
		return s
	}
	if units, ok := jsonv.StringUnits(v); ok && v.Kind() == jsonv.KindObject {
		return jsonv.SliceText(units, 0, len(units))
	}
	switch v.Kind() {
	case jsonv.KindNull:
		return "null"
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return strconv.FormatBool(b)
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return jsNumString(f)
	case jsonv.KindString:
		s, _ := v.AsString()
		return s
	case jsonv.KindArray:
		parts := []string{}
		for _, item := range v.Items() {
			if item.IsNull() || item.IsUndefined() {
				parts = append(parts, "")
			} else {
				parts = append(parts, jsString(item))
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// getProp is JS `v[key]` for the keys this unit reads: own properties only,
// undefined for anything absent or on a primitive. Callers handle null/undefined.
func getProp(v jsonv.Value, key string) jsonv.Value {
	if v.Kind() == jsonv.KindObject && !v.IsUndefined() {
		if f, ok := v.Get(key); ok {
			return f
		}
	}
	return jsonv.Undefined()
}

func typeError(msg string) error { return errors.New("TypeError: " + msg) }

// --- isNewerVersion ---------------------------------------------------------

func parseIntJS(s string) float64 {
	s = strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\ufeff'
	})
	neg := false
	if strings.HasPrefix(s, "+") {
		s = s[1:]
	} else if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	}
	n, digits := 0.0, 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		n = n*10 + float64(s[digits]-'0')
		digits++
	}
	if digits == 0 {
		return 0 // parseInt -> NaN, then `|| 0`
	}
	if neg {
		return -n
	}
	return n
}

func parseVersion(s string) [3]float64 {
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	var out [3]float64
	for i := 0; i < 3 && i < len(parts); i++ {
		out[i] = parseIntJS(parts[i])
	}
	return out
}

func isNewer(current, latest string) bool {
	c, l := parseVersion(current), parseVersion(latest)
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// isNewerValue is isNewerVersion(current, latest) where either may be a
// non-string at runtime: parse() calls v.replace, which throws.
func isNewerValue(current, latest jsonv.Value) (bool, error) {
	c, err := versionString(current)
	if err != nil {
		return false, err
	}
	l, err := versionString(latest)
	if err != nil {
		return false, err
	}
	return isNewer(c, l), nil
}

func versionString(v jsonv.Value) (string, error) {
	if v.IsUndefined() {
		return "", typeError("Cannot read properties of undefined (reading 'replace')")
	}
	if v.IsNull() {
		return "", typeError("Cannot read properties of null (reading 'replace')")
	}
	if s, ok := v.AsString(); ok {
		return s, nil
	}
	if units, ok := jsonv.StringUnits(v); ok && v.Kind() == jsonv.KindObject {
		return jsonv.SliceText(units, 0, len(units)), nil
	}
	return "", typeError("v.replace is not a function")
}

// IsNewerVersion is the port of `isNewerVersion` (src/update.ts:26).
func IsNewerVersion(current string, latest string) (bool, error) {
	return isNewer(current, latest), nil
}

// --- cache file -------------------------------------------------------------

func cacheFile() string {
	dir := os.Getenv("BANSOS_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = os.Getenv("HOME")
		}
		dir = filepath.Join(home, ".bansos")
	}
	return filepath.Join(dir, "update-check.json")
}

func notifierOff() bool { return os.Getenv("NO_UPDATE_NOTIFIER") != "" }

func readCache() jsonv.Value {
	data, err := os.ReadFile(cacheFile())
	if err != nil {
		return jsonv.Object()
	}
	v, err := jsonv.Parse(data)
	if err != nil {
		return jsonv.Object()
	}
	return v
}

var protoKeys = map[string]bool{
	"constructor": true, "__proto__": true, "hasOwnProperty": true,
	"isPrototypeOf": true, "propertyIsEnumerable": true, "toString": true,
	"valueOf": true, "toLocaleString": true, "__defineGetter__": true,
	"__defineSetter__": true, "__lookupGetter__": true, "__lookupSetter__": true,
}

// cacheLookup is `cache[pkgName]`: an absent key is undefined, except
// Object.prototype members, which are inherited functions (truthy, with
// undefined latest/checkedAt — an empty object behaves the same here).
func cacheLookup(cache jsonv.Value, pkg string) (jsonv.Value, error) {
	if cache.IsNull() {
		return jsonv.Null(), typeError("Cannot read properties of null (reading '" + pkg + "')")
	}
	switch cache.Kind() {
	case jsonv.KindObject:
		if v, ok := cache.Get(pkg); ok {
			return v, nil
		}
	case jsonv.KindArray:
		if pkg == "length" {
			return jsonv.Int(int64(len(cache.Items()))), nil
		}
		if i, err := strconv.Atoi(pkg); err == nil && strconv.Itoa(i) == pkg && i >= 0 && i < len(cache.Items()) {
			return cache.Items()[i], nil
		}
	case jsonv.KindString:
		s, _ := cache.AsString()
		if pkg == "length" {
			return jsonv.Int(int64(len(jsonv.Units(s)))), nil
		}
		if i, err := strconv.Atoi(pkg); err == nil && strconv.Itoa(i) == pkg && i >= 0 && i < len(jsonv.Units(s)) {
			return jsonv.Str(jsonv.SliceText(jsonv.Units(s), i, i+1)), nil
		}
	}
	if protoKeys[pkg] {
		return jsonv.Object(), nil
	}
	return jsonv.Undefined(), nil
}

func writeCache(cache jsonv.Value) {
	file := cacheFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		return
	}
	if err := os.WriteFile(file, []byte(prettyJSON(cache, "")), 0o666); err != nil {
		return // ignore cache write errors (e.g. read-only fs), as the original does
	}
}

// prettyJSON is JSON.stringify(v, null, 2) for values parsed from JSON.
func prettyJSON(v jsonv.Value, indent string) string {
	switch v.Kind() {
	case jsonv.KindArray:
		items := v.Items()
		if len(items) == 0 {
			return "[]"
		}
		parts := make([]string, len(items))
		for i, item := range items {
			parts[i] = indent + "  " + prettyJSON(item, indent+"  ")
		}
		return "[\n" + strings.Join(parts, ",\n") + "\n" + indent + "]"
	case jsonv.KindObject:
		members := v.Members()
		if len(members) == 0 {
			return "{}"
		}
		parts := make([]string, len(members))
		for i, m := range members {
			parts[i] = indent + "  " + jsonv.Str(m.Key).String() + ": " + prettyJSON(m.Value, indent+"  ")
		}
		return "{\n" + strings.Join(parts, ",\n") + "\n" + indent + "}"
	case jsonv.KindString:
		return v.String()
	case jsonv.KindNumber:
		return v.Literal()
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return strconv.FormatBool(b)
	}
	return "null"
}

// --- fetch ------------------------------------------------------------------

// fetchJSON is `fetch(url, {signal: AbortSignal.timeout(ms)})` followed by
// res.ok / res.json(): ok=false means !res.ok (body unread, as in the
// original); err covers network failure, timeout, invalid URL and bad JSON.
func fetchJSON(rawURL string, timeout time.Duration) (ok bool, body jsonv.Value, err error) {
	u, err := jsURL(rawURL)
	if err != nil {
		return false, jsonv.Undefined(), err
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil, DialContext: tlsroots.DialContext, TLSClientConfig: &tls.Config{RootCAs: tlsroots.RootCAs()}, ForceAttemptHTTP2: true}, // Node fetch ignores proxy env
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 20 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return false, jsonv.Undefined(), err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "node")
	resp, err := client.Do(req)
	if err != nil {
		return false, jsonv.Undefined(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false, jsonv.Undefined(), nil
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, jsonv.Undefined(), err
	}
	body, err = jsonv.Parse(data)
	if err != nil {
		return false, jsonv.Undefined(), err
	}
	return true, body, nil
}

// jsURL approximates the WHATWG URL parser fetch applies to the concatenated
// string: backslashes are slashes for http(s), dot segments resolve, and
// spaces/non-ASCII in the path are percent-encoded. Only http(s) with a host
// can be fetched.
func jsURL(raw string) (string, error) {
	raw = strings.ReplaceAll(raw, "\\", "/")
	if i := strings.Index(raw, "#"); i >= 0 {
		raw = raw[:i]
	}
	// Strip tab/newline as the URL parser does.
	raw = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(raw)
	scheme, rest, found := strings.Cut(raw, "://")
	if !found || (strings.ToLower(scheme) != "http" && strings.ToLower(scheme) != "https") {
		return "", errors.New("invalid URL")
	}
	authority, tail, _ := strings.Cut(rest, "/")
	if authority == "" {
		return "", errors.New("invalid URL")
	}
	pathPart, query, hasQuery := strings.Cut(tail, "?")
	segments := []string{}
	parts := strings.Split(pathPart, "/")
	for i, seg := range parts {
		switch seg {
		case ".":
			if i == len(parts)-1 {
				segments = append(segments, "")
			}
		case "..":
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
			if i == len(parts)-1 {
				segments = append(segments, "")
			}
		default:
			segments = append(segments, encodePathSegment(seg))
		}
	}
	out := strings.ToLower(scheme) + "://" + authority + "/" + strings.Join(segments, "/")
	if hasQuery {
		out += "?" + encodeQuery(query)
	}
	if _, err := url.Parse(out); err != nil {
		return "", err
	}
	return out, nil
}

func encodePathSegment(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c <= ' ' || c >= 0x7f || strings.ContainsRune(`"<>^`+"`"+`{|}`, rune(c)) {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func encodeQuery(q string) string {
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		c := q[i]
		if c <= ' ' || c >= 0x7f || c == '"' || c == '<' || c == '>' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// --- checkUpdate / peekUpdate ----------------------------------------------

func resolveArgs(pkgName *string, currentVersion jsonv.Value) (string, jsonv.Value) {
	pkg := "bansos-router-go"
	if pkgName != nil {
		pkg = *pkgName
	}
	current := currentVersion
	if current.IsUndefined() {
		current = jsonv.Str(version)
	}
	return pkg, current
}

func updateInfo(has bool, current, latest jsonv.Value) jsonv.Value {
	return jsonv.Object(
		jsonv.Member{Key: "hasUpdate", Value: jsonv.Bool(has)},
		jsonv.Member{Key: "current", Value: current},
		jsonv.Member{Key: "latest", Value: latest},
	)
}

// CheckUpdate is the port of `checkUpdate` (src/update.ts:56).
func CheckUpdate(pkgName *string, currentVersion jsonv.Value) (jsonv.Value, error) {
	pkg, current := resolveArgs(pkgName, currentVersion)
	if notifierOff() {
		return updateInfo(false, current, current), nil
	}
	cache := readCache()
	entry, err := cacheLookup(cache, pkg)
	if err != nil {
		return jsonv.Null(), err
	}
	latestVersion := jsonv.Undefined()
	if !entry.IsUndefined() && !entry.IsNull() {
		latestVersion = getProp(entry, "latest")
	}
	now := float64(time.Now().UnixMilli())
	stale := !truthy(latestVersion) || !truthy(entry) ||
		now-jsNumber(getProp(entry, "checkedAt")) > cacheTTLms
	if stale {
		if ok, data, ferr := fetchJSON("https://api.github.com/repos/jamesandrs/"+pkg+"/releases/latest", 3000*time.Millisecond); ferr == nil && ok {
			if !data.IsNull() && !data.IsUndefined() {
				if v := getProp(data, "tag_name"); truthy(v) {
					if tag, ok := v.AsString(); ok {
						v = jsonv.Str(strings.TrimPrefix(tag, "v"))
					}
					latestVersion = v
					if cache.Kind() == jsonv.KindObject {
						cache = cache.With(pkg, jsonv.Object(
							jsonv.Member{Key: "latest", Value: latestVersion},
							jsonv.Member{Key: "checkedAt", Value: jsonv.Int(int64(now))},
						))
						writeCache(cache)
					}
				}
			}
		}
	}
	latest := latestVersion
	if latest.IsUndefined() || latest.IsNull() {
		latest = current
	}
	has, err := isNewerValue(current, latest)
	if err != nil {
		return jsonv.Null(), err
	}
	return updateInfo(has, current, latest), nil
}

var (
	peekMu        sync.Mutex
	known         = map[string]jsonv.Value{}
	refreshing    bool
	lastAttemptMs float64
)

// PeekUpdate is the port of `peekUpdate` (src/update.ts:101).
func PeekUpdate(pkgName *string, currentVersion jsonv.Value) (jsonv.Value, error) {
	pkg, current := resolveArgs(pkgName, currentVersion)
	if notifierOff() {
		return jsonv.Null(), nil
	}
	peekMu.Lock()
	entry, seen := known[pkg]
	if !seen {
		looked, err := cacheLookup(readCache(), pkg)
		if err != nil {
			peekMu.Unlock()
			return jsonv.Null(), err
		}
		if looked.IsUndefined() {
			looked = jsonv.Null()
		}
		entry = looked
		known[pkg] = entry
	}
	now := float64(time.Now().UnixMilli())
	stale := !truthy(entry) || now-jsNumber(getProp(entry, "checkedAt")) > cacheTTLms
	if stale && !refreshing && now-lastAttemptMs > retryMs {
		lastAttemptMs = now
		refreshing = true
		go func() {
			// .then on success only; .finally always clears refreshing. A
			// rejection is unhandled in the original; here it just leaves
			// the known entry as it was.
			if _, err := CheckUpdate(pkgName, currentVersion); err == nil {
				peekMu.Lock()
				if looked, lerr := cacheLookup(readCache(), pkg); lerr == nil {
					if looked.IsUndefined() {
						looked = jsonv.Null()
					}
					known[pkg] = looked
				}
				peekMu.Unlock()
			}
			peekMu.Lock()
			refreshing = false
			peekMu.Unlock()
		}()
	}
	peekMu.Unlock()
	if !truthy(entry) {
		return jsonv.Null(), nil
	}
	latest := getProp(entry, "latest")
	has, err := isNewerValue(current, latest)
	if err != nil {
		return jsonv.Null(), err
	}
	return updateInfo(has, current, latest), nil
}

// --- staleDaemonNotice / updateNotice ---------------------------------------

// StaleDaemonNotice is the port of `staleDaemonNotice` (src/update.ts:123).
func StaleDaemonNotice(baseUrl string) (*string, error) {
	versionAt := func(path string) (string, bool, error) {
		ok, body, err := fetchJSON(baseUrl+path, 2000*time.Millisecond)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, nil
		}
		if body.IsNull() || body.IsUndefined() {
			return "", false, typeError("Cannot read properties of null (reading 'version')")
		}
		if s, isStr := getProp(body, "version").AsString(); isStr {
			return s, true, nil
		}
		return "", false, nil
	}
	running, found, err := versionAt("/bansos-go/status")
	if err != nil {
		return nil, nil
	}
	if !found {
		running, found, err = versionAt("/bansos-go/doctor")
		if err != nil {
			return nil, nil
		}
	}
	if found && running != "" && isNewer(running, version) {
		notice := "bansos-go daemon at " + baseUrl + " still runs " + running + ", but " + version + " is installed (run: bansos-go restart)"
		return &notice, nil
	}
	return nil, nil
}

// UpdateNotice is the port of `updateNotice` (src/update.ts:141).
func UpdateNotice(info jsonv.Value) (*string, error) {
	if info.IsUndefined() {
		return nil, typeError("Cannot read properties of undefined (reading 'hasUpdate')")
	}
	if info.IsNull() {
		return nil, typeError("Cannot read properties of null (reading 'hasUpdate')")
	}
	if !truthy(getProp(info, "hasUpdate")) {
		return nil, nil
	}
	notice := "Update available: " + jsString(getProp(info, "current")) + " -> " +
		jsString(getProp(info, "latest")) + " (run: curl -fsSL https://raw.githubusercontent.com/jamesandrs/bansos-router-go/main/install.sh | sh, then bansos-go restart)"
	return &notice, nil
}
