// Package security implements strict-mode policy and the secret guard
// (DLP scan/redact).
//
// Ported from src/security/ in jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate, 1056/1056 cases); see
// docs/go-anything/security.md. assertBindAllowed stayed in the original
// at bridge time (void return) and is implemented here from the same
// source, verified by the policy tests.
package security

import (
	"encoding/json"
	"errors"
	"math"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// v helpers over decoded JSON (map[string]any / []any / string /
// float64 / bool / nil), mirroring the gated port.
type jvalue = any

func kindOf(v jvalue) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "invalid"
}

type member struct {
	key string
	val jvalue
}

func objectOf(members ...member) jvalue {
	out := map[string]any{}
	for _, m := range members {
		out[m.key] = m.val
	}
	return out
}

func arrayOf(items ...jvalue) jvalue {
	out := make([]any, len(items))
	copy(out, items)
	return out
}

func strOf(v jvalue) (string, bool) { s, ok := v.(string); return s, ok }
func boolOf(v jvalue) (bool, bool)  { b, ok := v.(bool); return b, ok }
func itemsOf(v jvalue) []jvalue {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return nil
}
func membersOf(v jvalue) []member {
	if obj, ok := v.(map[string]any); ok {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := []member{}
		for _, k := range keys {
			out = append(out, member{k, obj[k]})
		}
		return out
	}
	return nil
}
func isUndefined(v jvalue) bool { return v == undefinedSentinel }

type undefinedT struct{}

var undefinedSentinel = &undefinedT{}

func undefined() jvalue { return undefinedSentinel }
func null() jvalue      { return nil }

// ---------------------------------------------------------------- policy

func normalizedMode(v jvalue) (string, bool) {
	s, ok := strOf(v)
	if !ok {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(s)), true
}

func getField(v jvalue, key string) jvalue {
	if obj, ok := v.(map[string]any); ok {
		if f, ok := obj[key]; ok {
			return f
		}
	}
	return undefined()
}

func isTruthyBool(v jvalue) bool {
	b, ok := boolOf(v)
	return ok && b
}

// NormalizeSecurityConfig is the port of `normalizeSecurityConfig`.
func NormalizeSecurityConfig(raw jvalue) (jvalue, error) {
	mode := "normal"
	if m, ok := normalizedMode(getField(raw, "mode")); ok && m == "strict" {
		mode = "strict"
	}
	allowed := []jvalue{}
	if arr := getField(raw, "allowedUpstreams"); kindOf(arr) == "array" {
		seen := map[string]bool{}
		for _, item := range itemsOf(arr) {
			s, ok := strOf(item)
			if !ok {
				continue
			}
			s = strings.TrimSpace(s)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			allowed = append(allowed, s)
		}
	}
	failover := mode != "strict"
	if mode != "strict" {
		if v := getField(raw, "allowCrossProviderFailover"); kindOf(v) == "bool" && !isTruthyBool(v) {
			failover = false
		}
	}
	dlp := "redact"
	if d, ok := normalizedMode(getField(raw, "dlp")); ok && d == "block" {
		dlp = "block"
	}
	return objectOf(
		member{"mode", mode},
		member{"allowedUpstreams", arrayOf(allowed...)},
		member{"allowCrossProviderFailover", failover},
		member{"unsafeAllowNonLoopbackBind", isTruthyBool(getField(raw, "unsafeAllowNonLoopbackBind"))},
		member{"dlp", dlp},
	), nil
}

func jsStringify(v jvalue) string {
	switch kindOf(v) {
	case "number":
		f, err := strconv.ParseFloat(numberLiteral(v), 64)
		if err != nil {
			return numberLiteral(v)
		}
		return jsNumber(f)
	case "array":
		parts := []string{}
		for _, item := range itemsOf(v) {
			parts = append(parts, jsStringify(item))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case "object":
		if isUndefined(v) {
			return "undefined"
		}
		parts := []string{}
		for _, m := range membersOf(v) {
			parts = append(parts, jsStringify(m.key)+":"+jsStringify(m.val))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		return jsScalar(v)
	}
}

func jsNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatInt(int64(f), 10)
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	return s
}

// SecurityConfigWarnings is the port of `securityConfigWarnings`.
func SecurityConfigWarnings(raw jvalue) ([]string, error) {
	if isUndefined(raw) || kindOf(raw) == "null" {
		return []string{}, nil
	}
	if kindOf(raw) != "object" {
		return []string{`security must be an object such as {"mode": "strict"}, got ` + jsStringify(raw) + `; running in normal mode (secret guard and strict protections are OFF).`}, nil
	}
	warnings := []string{}
	rawMode := getField(raw, "mode")
	mode, _ := normalizedMode(rawMode)
	if !isUndefined(rawMode) && mode != "strict" && mode != "normal" {
		warnings = append(warnings, "security.mode "+jsStringify(rawMode)+` is not recognized; running in normal mode (secret guard and strict protections are OFF). Use "strict" or "normal".`)
	}
	rawDlp := getField(raw, "dlp")
	dlp, _ := normalizedMode(rawDlp)
	if mode == "strict" && !isUndefined(rawDlp) && dlp != "redact" && dlp != "block" {
		warnings = append(warnings, "security.dlp "+jsStringify(rawDlp)+` is not recognized; using "redact". Use "redact" or "block".`)
	}
	return warnings, nil
}

func configMode(config jvalue) string {
	s, _ := strOf(getField(config, "mode"))
	return s
}

// IsStrictSecurity is the port of `isStrictSecurity`.
func IsStrictSecurity(config jvalue) (bool, error) {
	if kindOf(config) == "null" || isUndefined(config) {
		return false, errors.New("TypeError: Cannot read properties of null (reading 'mode')")
	}
	return configMode(config) == "strict", nil
}

func unwrapBracket(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && len(s) >= 2 {
		return s[1 : len(s)-1]
	}
	return s
}

var mappedV4RE = regexp.MustCompile(`^::ffff:(\d{1,3}(?:\.\d{1,3}){3})$`)

// IsLoopbackBind is the port of `isLoopbackBind`.
func IsLoopbackBind(bind string) (bool, error) {
	normalized := strings.TrimSpace(strings.ToLower(bind))
	if normalized == "localhost" {
		return true, nil
	}
	address := unwrapBracket(bind)
	if m := mappedV4RE.FindStringSubmatch(address); m != nil {
		return IsLoopbackBind(m[1])
	}
	if ip := net.ParseIP(address); ip != nil && ip.To4() != nil && strings.Contains(address, ".") {
		return strings.Split(address, ".")[0] == "127", nil
	}
	ip := net.ParseIP(address)
	return ip != nil && strings.Contains(address, ":") && ip.Equal(net.ParseIP("::1")), nil
}

// IsUpstreamAllowed is the port of `isUpstreamAllowed`.
func IsUpstreamAllowed(security jvalue, upstreamID string) (bool, error) {
	strict, err := IsStrictSecurity(security)
	if err != nil {
		return false, err
	}
	if !strict {
		return true, nil
	}
	allowed := getField(security, "allowedUpstreams")
	if kindOf(allowed) == "array" {
		for _, item := range itemsOf(allowed) {
			if s, ok := strOf(item); ok && s == upstreamID {
				return true, nil
			}
		}
		return false, nil
	}
	return false, errors.New("TypeError: Cannot read properties of undefined (reading 'includes')")
}

// IsCrossProviderFailoverAllowed is the port of `isCrossProviderFailoverAllowed`.
func IsCrossProviderFailoverAllowed(security jvalue) (jvalue, error) {
	strict, err := IsStrictSecurity(security)
	if err != nil {
		return null(), err
	}
	if strict {
		return false, nil
	}
	// TS returns the field itself, undefined when absent
	return getField(security, "allowCrossProviderFailover"), nil
}

// IsRelayAllowed is the port of `isRelayAllowed`.
func IsRelayAllowed(security jvalue) (bool, error) {
	strict, err := IsStrictSecurity(security)
	if err != nil {
		return false, err
	}
	return !strict, nil
}

var sensitiveV4 = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
	"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
}

var sensitiveV6 = []string{"fc00::/7", "fe80::/10", "2001:db8::/32"}

func inCIDRs(ip net.IP, cidrs []string) bool {
	for _, c := range cidrs {
		_, network, err := net.ParseCIDR(c)
		if err == nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

// IsSensitiveNetworkHost is the port of `isSensitiveNetworkHost`.
func IsSensitiveNetworkHost(hostname string) (bool, error) {
	address := unwrapBracket(hostname)
	ip := net.ParseIP(address)
	if ip == nil {
		return false, nil
	}
	if strings.Contains(address, ".") && !strings.Contains(address, ":") {
		return inCIDRs(ip.To4(), sensitiveV4), nil
	}
	if strings.Contains(address, ":") {
		if m := mappedV4RE.FindStringSubmatch(address); m != nil {
			if v4 := net.ParseIP(m[1]); v4 != nil {
				return inCIDRs(v4.To4(), sensitiveV4), nil
			}
			return false, nil
		}
		if ip.Equal(net.ParseIP("::")) || ip.Equal(net.ParseIP("::1")) {
			return true, nil
		}
		return inCIDRs(ip, sensitiveV6), nil
	}
	return false, nil
}

// ---------------------------------------------------------------- secret guard

type secretPattern struct {
	typ string
	re  *regexp.Regexp
}

var knownPatterns = []secretPattern{
	{"anthropic_api_key", regexp.MustCompile(`\bsk-ant-(?:api\d{2}-)?[A-Za-z0-9_-]{16,}\b`)},
	// openai: \bsk-(?!ant-)(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}\b — lookahead emulated in findOpenAI
	{"github_pat", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,})\b`)},
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA|AIDA|AROA|AIPA|ANPA|ANVA|ASCA)[A-Z0-9]{16}\b`)},
	{"ssh_private_key", regexp.MustCompile(`-----BEGIN (?:OPENSSH PRIVATE KEY|SSH2 ENCRYPTED PRIVATE KEY)-----`)},
	{"private_key", regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |PKCS8 |ENCRYPTED )?PRIVATE KEY-----`)},
}

var openAIRe = regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}\b`)

func findOpenAI(s string) [][2]int {
	out := [][2]int{}
	for _, loc := range openAIRe.FindAllStringIndex(s, -1) {
		if strings.HasPrefix(s[loc[0]:], "sk-ant-") {
			continue
		}
		out = append(out, [2]int{loc[0], loc[1]})
	}
	return out
}

var sensitiveKeys = map[string]bool{
	"password": true, "passwd": true, "pwd": true, "token": true,
	"accesstoken": true, "authtoken": true, "refreshtoken": true,
	"apikey": true, "secret": true, "clientsecret": true, "signingsecret": true,
}

var placeholderValues = map[string]bool{
	"example": true, "sample": true, "test": true, "dummy": true,
	"placeholder": true, "redacted": true, "masked": true, "changeme": true,
	"password": true, "secret": true, "token": true, "api_key": true,
	"api-key": true, "none": true, "null": true, "undefined": true, "bansos": true,
}

var (
	xStarRE      = regexp.MustCompile(`(?i)^[x*]+$`)
	redactedRE   = regexp.MustCompile(`^\[REDACTED:[a-z_]+\]$`)
	processEnvRE = regexp.MustCompile(`(?i)^process\.env\.\w+$`)
	nonAlnumRE   = regexp.MustCompile(`[^a-z0-9]`)
	spaceRE      = regexp.MustCompile(`\s`)
)

func isPlaceholderValue(v string) bool {
	lower := strings.ToLower(v)
	if placeholderValues[lower] {
		return true
	}
	if lower == "your" || strings.HasPrefix(lower, "your-") || strings.HasPrefix(lower, "your_") || strings.HasPrefix(lower, "your ") {
		return true
	}
	if xStarRE.MatchString(v) || redactedRE.MatchString(v) {
		return true
	}
	if strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">") {
		return true
	}
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return true
	}
	return processEnvRE.MatchString(v)
}

func isLikelyCredentialValue(v string) bool {
	clean := strings.TrimSpace(v)
	clean = strings.TrimRight(clean, `\`)
	clean = strings.TrimPrefix(clean, `"`)
	clean = strings.TrimPrefix(clean, `'`)
	clean = strings.TrimSuffix(clean, `"`)
	clean = strings.TrimSuffix(clean, `'`)
	if len([]rune(clean)) < 8 || isPlaceholderValue(clean) {
		return false
	}
	if spaceRE.MatchString(clean) && len([]rune(clean)) < 16 {
		return false
	}
	return true
}

func normalizeKey(key string) string {
	return nonAlnumRE.ReplaceAllString(strings.ToLower(key), "")
}

type assignment struct {
	start, end    int
	key, assigned string
	assignedStart int
}

var (
	assignDQ       = regexp.MustCompile(`\b([\w-]+)\s*[:=]\s*"([^"]+)"`)
	assignSQ       = regexp.MustCompile(`\b([\w-]+)\s*[:=]\s*'([^']+)'`)
	assignBareHead = regexp.MustCompile(`\b([\w-]+)\s*[:=]\s*`)
)

func findAssignments(s string) []assignment {
	out := []assignment{}
	for _, re := range []*regexp.Regexp{assignDQ, assignSQ} {
		for _, loc := range re.FindAllStringSubmatchIndex(s, -1) {
			out = append(out, assignment{
				start: loc[0], end: loc[1],
				key: s[loc[2]:loc[3]], assigned: s[loc[4]:loc[5]],
				assignedStart: loc[4],
			})
		}
	}
	// bare: ((?:(?!\\[nrt])[^\s,;'"\}])+) — scan manually for the lookahead
	for _, loc := range assignBareHead.FindAllStringSubmatchIndex(s, -1) {
		i := loc[1]
		start := i
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) && (s[i+1] == 'n' || s[i+1] == 'r' || s[i+1] == 't') {
				break
			}
			c := s[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' ||
				c == ',' || c == ';' || c == '\'' || c == '"' || c == '}' {
				break
			}
			i++
		}
		if i > start {
			out = append(out, assignment{
				start: loc[0], end: i,
				key: s[loc[2]:loc[3]], assigned: s[start:i],
				assignedStart: start,
			})
		}
	}
	return out
}

func inspectString(v string, found map[string]bool) {
	for _, p := range knownPatterns {
		if p.re.MatchString(v) {
			found[p.typ] = true
		}
	}
	if len(findOpenAI(v)) > 0 {
		found["openai_api_key"] = true
	}
	for _, a := range findAssignments(v) {
		if sensitiveKeys[normalizeKey(a.key)] && isLikelyCredentialValue(a.assigned) {
			found["credential_assignment"] = true
		}
	}
}

func inspectValue(v jvalue, found map[string]bool, key string, hasKey bool) {
	if s, ok := strOf(v); ok {
		inspectString(s, found)
		if hasKey && sensitiveKeys[normalizeKey(key)] && isLikelyCredentialValue(s) {
			found["credential_assignment"] = true
		}
		return
	}
	switch kindOf(v) {
	case "array":
		for _, item := range itemsOf(v) {
			inspectValue(item, found, "", false)
		}
	case "object":
		if isUndefined(v) {
			return
		}
		for _, m := range membersOf(v) {
			inspectValue(m.val, found, m.key, true)
		}
	}
}

func sortedTypes(found map[string]bool) []string {
	out := []string{}
	for t := range found {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ScanRequestBody is the port of `scanRequestBody`.
func ScanRequestBody(body jvalue) (jvalue, error) {
	parsed := body
	if s, ok := strOf(body); ok {
		if v, err := parseJSON(s); err == nil {
			parsed = v
		}
	}
	found := map[string]bool{}
	inspectValue(parsed, found, "", false)
	types := sortedTypes(found)
	typeVals := []jvalue{}
	for _, t := range types {
		typeVals = append(typeVals, t)
	}
	return objectOf(
		member{"blocked", len(types) > 0},
		member{"secretTypes", arrayOf(typeVals...)},
	), nil
}

var privateKeyHeadRE = regexp.MustCompile(`-----BEGIN ((?:[A-Z0-9]+ )*)PRIVATE KEY-----`)

func redactPrivateKeyBlocks(s string, found map[string]bool, tally *int) string {
	out := strings.Builder{}
	rest := s
	for {
		loc := privateKeyHeadRE.FindStringSubmatchIndex(rest)
		if loc == nil {
			out.WriteString(rest)
			break
		}
		kind := rest[loc[2]:loc[3]]
		typ := "private_key"
		if strings.Contains(kind, "OPENSSH") || strings.Contains(kind, "SSH2") {
			typ = "ssh_private_key"
		}
		endMarker := "-----END " + kind + "PRIVATE KEY-----"
		after := rest[loc[1]:]
		end := loc[1]
		if idx := strings.Index(after, endMarker); idx >= 0 {
			end = loc[1] + idx + len(endMarker)
		} else {
			// headerless block: consume following base64/header lines
			lines := after
			consumed := 0
			for {
				nl := strings.Index(lines, "\n")
				var line string
				var adv int
				if nl < 0 {
					line, adv = lines, len(lines)
				} else {
					line, adv = lines[:nl], nl+1
				}
				trimmed := strings.TrimRight(line, "\r")
				if regexp.MustCompile(`^[A-Za-z0-9+/=]+$`).MatchString(trimmed) ||
					regexp.MustCompile(`^[A-Za-z0-9-]+: [^\r\\]*$`).MatchString(trimmed) {
					consumed += adv
					lines = lines[adv:]
					if nl < 0 {
						break
					}
					continue
				}
				break
			}
			end = loc[1] + consumed
			// the JS regex requires at least the line breaks structure;
			// a bare header with nothing after still matches the head
			_ = end
		}
		out.WriteString(rest[:loc[0]])
		out.WriteString("[REDACTED:" + typ + "]")
		found[typ] = true
		*tally++
		rest = rest[end:]
	}
	return out.String()
}

func redactString(v string, found map[string]bool, tally *int) string {
	out := redactPrivateKeyBlocks(v, found, tally)
	for _, p := range knownPatterns {
		if p.typ == "private_key" || p.typ == "ssh_private_key" {
			continue
		}
		out = p.re.ReplaceAllStringFunc(out, func(string) string {
			found[p.typ] = true
			*tally++
			return "[REDACTED:" + p.typ + "]"
		})
	}
	// openai with lookahead emulation, right to left
	if locs := findOpenAI(out); len(locs) > 0 {
		for i := len(locs) - 1; i >= 0; i-- {
			out = out[:locs[i][0]] + "[REDACTED:openai_api_key]" + out[locs[i][1]:]
			found["openai_api_key"] = true
			*tally++
		}
	}
	// assignments: three passes in TS order (dq, sq, bare), each on the
	// output of the previous
	for pass := 0; pass < 3; pass++ {
		var assigns []assignment
		switch pass {
		case 0:
			for _, loc := range assignDQ.FindAllStringSubmatchIndex(out, -1) {
				assigns = append(assigns, assignment{loc[0], loc[1], out[loc[2]:loc[3]], out[loc[4]:loc[5]], loc[4]})
			}
		case 1:
			for _, loc := range assignSQ.FindAllStringSubmatchIndex(out, -1) {
				assigns = append(assigns, assignment{loc[0], loc[1], out[loc[2]:loc[3]], out[loc[4]:loc[5]], loc[4]})
			}
		case 2:
			assigns = findAssignments(out)
			// keep only bare ones: those not quoted — findAssignments
			// returns all; filter by char at assignedStart-1
			filtered := []assignment{}
			for _, a := range assigns {
				if a.assignedStart > 0 && (out[a.assignedStart-1] == '"' || out[a.assignedStart-1] == '\'') {
					continue
				}
				filtered = append(filtered, a)
			}
			assigns = filtered
		}
		for i := len(assigns) - 1; i >= 0; i-- {
			a := assigns[i]
			val := strings.TrimRight(a.assigned, `\`)
			if !sensitiveKeys[normalizeKey(a.key)] || !isLikelyCredentialValue(val) {
				continue
			}
			found["credential_assignment"] = true
			*tally++
			match := out[a.start:a.end]
			at := strings.LastIndex(match, a.assigned)
			replaced := match[:at] + "[REDACTED:credential_assignment]" + match[at+len(val):]
			out = out[:a.start] + replaced + out[a.end:]
		}
	}
	return out
}

func parseJSONContainer(v string) (jvalue, bool) {
	trimmed := strings.TrimSpace(v)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return null(), false
	}
	parsed, err := parseJSON(trimmed)
	if err != nil {
		return null(), false
	}
	if kindOf(parsed) == "object" || kindOf(parsed) == "array" {
		return parsed, true
	}
	return null(), false
}

func redactValue(v jvalue, found map[string]bool, tally *int, key string, hasKey bool) jvalue {
	if s, ok := strOf(v); ok {
		if hasKey && sensitiveKeys[normalizeKey(key)] && isLikelyCredentialValue(s) {
			found["credential_assignment"] = true
			*tally++
			return "[REDACTED:credential_assignment]"
		}
		if nested, isContainer := parseJSONContainer(s); isContainer {
			before := *tally
			redacted := redactValue(nested, found, tally, "", false)
			if *tally == before {
				return v
			}
			return jsStringify(redacted)
		}
		return redactString(s, found, tally)
	}
	switch kindOf(v) {
	case "array":
		items := []jvalue{}
		for _, item := range itemsOf(v) {
			items = append(items, redactValue(item, found, tally, "", false))
		}
		return arrayOf(items...)
	case "object":
		if isUndefined(v) {
			return v
		}
		members := []member{}
		for _, m := range membersOf(v) {
			members = append(members, member{m.key, redactValue(m.val, found, tally, m.key, true)})
		}
		return objectOf(members...)
	}
	return v
}

// RedactRequestBody is the port of `redactRequestBody`.
func RedactRequestBody(body string) (jvalue, error) {
	parsed, err := parseJSON(body)
	if err != nil {
		// also reject trailing content like JSON.parse does
		var raw json.RawMessage
		if json.Unmarshal([]byte(body), &raw) != nil {
			return null(), nil
		}
		return null(), nil
	}
	found := map[string]bool{}
	tally := 0
	redacted := jsStringify(redactValue(parsed, found, &tally, "", false))
	scan, _ := ScanRequestBody(redacted)
	if blocked := getField(scan, "blocked"); isTruthyBool(blocked) {
		return null(), nil
	}
	typeVals := []jvalue{}
	for _, t := range sortedTypes(found) {
		typeVals = append(typeVals, t)
	}
	return objectOf(
		member{"body", redacted},
		member{"secretTypes", arrayOf(typeVals...)},
		member{"count", float64(tally)},
	), nil
}

func numberLiteral(v jvalue) string {
	switch n := v.(type) {
	case json.Number:
		return n.String()
	case float64:
		return jsNumber(n)
	}
	return "0"
}

func jsScalar(v jvalue) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case string:
		b, _ := json.Marshal(t)
		return string(b)
	}
	return jsStringify(v)
}

func parseJSON(s string) (jvalue, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return v, nil
}

// Config is the typed security configuration (TS SecurityConfig).
type Config struct {
	Mode                       string   `json:"mode"`
	AllowedUpstreams           []string `json:"allowedUpstreams"`
	AllowCrossProviderFailover bool     `json:"allowCrossProviderFailover"`
	UnsafeAllowNonLoopbackBind bool     `json:"unsafeAllowNonLoopbackBind"`
	DLP                        string   `json:"dlp"`
}

func DefaultConfig() Config {
	return Config{Mode: "normal", AllowedUpstreams: []string{}, AllowCrossProviderFailover: true, DLP: "redact"}
}

// NormalizeConfig normalizes raw config JSON (TS normalizeSecurityConfig).
func NormalizeConfig(raw json.RawMessage) Config {
	var v any
	_ = json.Unmarshal(raw, &v)
	normalized, _ := NormalizeSecurityConfig(v)
	out := DefaultConfig()
	if obj, ok := normalized.(map[string]any); ok {
		out.Mode, _ = obj["mode"].(string)
		out.DLP, _ = obj["dlp"].(string)
		out.AllowCrossProviderFailover, _ = obj["allowCrossProviderFailover"].(bool)
		out.UnsafeAllowNonLoopbackBind, _ = obj["unsafeAllowNonLoopbackBind"].(bool)
		out.AllowedUpstreams = []string{}
		for _, item := range itemsOf(obj["allowedUpstreams"]) {
			if s, ok := item.(string); ok {
				out.AllowedUpstreams = append(out.AllowedUpstreams, s)
			}
		}
	}
	return out
}

func (c Config) Strict() bool { return c.Mode == "strict" }

func (c Config) UpstreamAllowed(id string) bool {
	if !c.Strict() {
		return true
	}
	for _, a := range c.AllowedUpstreams {
		if a == id {
			return true
		}
	}
	return false
}

func (c Config) CrossProviderFailoverAllowed() bool {
	return !c.Strict() && c.AllowCrossProviderFailover
}

func (c Config) RelayAllowed() bool { return !c.Strict() }

// AssertBindAllowed mirrors TS assertBindAllowed.
func AssertBindAllowed(bind string, c Config, cliUnsafeOverride bool) error {
	loopback, _ := IsLoopbackBind(bind)
	if !c.Strict() || loopback || c.UnsafeAllowNonLoopbackBind || cliUnsafeOverride {
		return nil
	}
	return errors.New("strict security mode refuses non-loopback bind \"" + bind + "\"; use 127.0.0.1 or pass --unsafe-allow-non-loopback explicitly")
}

// ScanResult / RedactResult are typed views of the gated functions.
type ScanResult struct {
	Blocked     bool
	SecretTypes []string
}

func Scan(body any) ScanResult {
	v, _ := ScanRequestBody(body)
	out := ScanResult{SecretTypes: []string{}}
	if obj, ok := v.(map[string]any); ok {
		out.Blocked, _ = obj["blocked"].(bool)
		for _, t := range itemsOf(obj["secretTypes"]) {
			if s, ok := t.(string); ok {
				out.SecretTypes = append(out.SecretTypes, s)
			}
		}
	}
	return out
}

type RedactResult struct {
	Body        string
	SecretTypes []string
	Count       int
}

func Redact(body string) *RedactResult {
	v, _ := RedactRequestBody(body)
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := &RedactResult{SecretTypes: []string{}}
	out.Body, _ = obj["body"].(string)
	if n, ok := obj["count"].(float64); ok {
		out.Count = int(n)
	}
	for _, t := range itemsOf(obj["secretTypes"]) {
		if s, ok := t.(string); ok {
			out.SecretTypes = append(out.SecretTypes, s)
		}
	}
	return out
}
