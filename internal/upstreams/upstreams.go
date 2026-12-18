// Package upstreams holds provider catalog logic: Kilo/LLM7/Zen model
// classification and capacity-based default picking. The fetch/transform
// upstream clients land with the daemon unit.
//
// Ported from src/upstreams/ in jamesandrs/bansos-router with
// go-anything (bridge/record/diff/fuzz/gate, 722/722 cases); see
// docs/go-anything/upstreams.md.
package upstreams

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

// --- JS semantics helpers ---

func isNullish(v jsonv.Value) bool { return v.Kind() == jsonv.KindNull || v.IsUndefined() }

// prop is JS property access: null/undefined throw TypeError; primitives
// box (strings/arrays expose length and indices; other props undefined).
func prop(v jsonv.Value, key string) (jsonv.Value, error) {
	if isNullish(v) {
		return jsonv.Null(), errors.New("TypeError: Cannot read properties of null (reading '" + key + "')")
	}
	if v.Kind() == jsonv.KindObject {
		if got, ok := v.Get(key); ok {
			return got, nil
		}
		return jsonv.Undefined(), nil
	}
	if key == "length" {
		switch v.Kind() {
		case jsonv.KindString:
			s, _ := v.AsString()
			return jsonv.Int(int64(len([]rune(s)))), nil
		case jsonv.KindArray:
			return jsonv.Int(int64(len(v.Items()))), nil
		}
	}
	if v.Kind() == jsonv.KindArray {
		if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(v.Items()) {
			return v.Items()[i], nil
		}
	}
	return jsonv.Undefined(), nil
}

// optProp is JS optional chaining a?.b: nullish yields undefined.
func optProp(v jsonv.Value, key string) jsonv.Value {
	if isNullish(v) {
		return jsonv.Undefined()
	}
	return propOr(v, key)
}

// propOr is prop for a receiver already known non-nullish (prop only
// errors on null/undefined).
func propOr(v jsonv.Value, key string) jsonv.Value {
	if v.Kind() == jsonv.KindObject {
		if got, ok := v.Get(key); ok {
			return got
		}
		return jsonv.Undefined()
	}
	if key == "length" {
		switch v.Kind() {
		case jsonv.KindString:
			str, _ := v.AsString()
			return jsonv.Int(int64(len([]rune(str))))
		case jsonv.KindArray:
			return jsonv.Int(int64(len(v.Items())))
		}
	}
	if v.Kind() == jsonv.KindArray {
		if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(v.Items()) {
			return v.Items()[i]
		}
	}
	return jsonv.Undefined()
}

func truthy(v jsonv.Value) bool {
	switch v.Kind() {
	case jsonv.KindNull:
		return false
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
	if v.IsUndefined() {
		return false
	}
	return true
}

// jsNumber is JS Number(v).
func jsNumber(v jsonv.Value) float64 {
	switch v.Kind() {
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return f
	case jsonv.KindBool:
		if b, _ := v.AsBool(); b {
			return 1
		}
		return 0
	case jsonv.KindNull:
		return 0
	case jsonv.KindString:
		s, _ := v.AsString()
		s = strings.TrimSpace(s)
		if s == "" {
			return 0
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
		return math.NaN()
	case jsonv.KindArray:
		items := v.Items()
		if len(items) == 0 {
			return 0
		}
		if len(items) == 1 {
			return jsNumber(items[0])
		}
		return math.NaN()
	}
	return math.NaN()
}

func numValue(f float64) jsonv.Value {
	if f == math.Trunc(f) && !math.IsInf(f, 0) && math.Abs(f) < 9e15 {
		return jsonv.Int(int64(f))
	}
	return jsonv.Float(f)
}

func strOf(v jsonv.Value) (string, bool) { return v.AsString() }

func includesStr(v jsonv.Value, want string) (bool, error) {
	// JS .includes on arrays; on strings it is substring; else TypeError
	if v.Kind() == jsonv.KindArray {
		for _, item := range v.Items() {
			if s, ok := item.AsString(); ok && s == want {
				return true, nil
			}
		}
		return false, nil
	}
	if s, ok := v.AsString(); ok {
		return strings.Contains(s, want), nil
	}
	return false, errors.New("TypeError: includes is not a function")
}

func member(key string, v jsonv.Value) jsonv.Member { return jsonv.Member{Key: key, Value: v} }

func zeroCost() jsonv.Value {
	return jsonv.Object(
		member("input", jsonv.Int(0)), member("output", jsonv.Int(0)),
		member("cacheRead", jsonv.Int(0)), member("cacheWrite", jsonv.Int(0)),
	)
}

// ModelDef is the port of `modelDef` (src/upstreams/types.ts:47).
func MakeModelDef(partial jsonv.Value) (jsonv.Value, error) {
	if isNullish(partial) || partial.Kind() != jsonv.KindObject {
		// { cost: ZERO_COST, ...partial }: spreading null/undefined is a
		// no-op; spreading a primitive copies index/length props rarely
		// hit in recordings. Object case below is the real path.
		if partial.Kind() == jsonv.KindArray {
			members := []jsonv.Member{member("cost", zeroCost())}
			for i, item := range partial.Items() {
				members = append(members, member(strconv.Itoa(i), item))
			}
			return jsonv.Object(members...), nil
		}
		if s, ok := partial.AsString(); ok {
			members := []jsonv.Member{member("cost", zeroCost())}
			for i, r := range []rune(s) {
				members = append(members, member(strconv.Itoa(i), jsonv.Str(string(r))))
			}
			return jsonv.Object(members...), nil
		}
		return jsonv.Object(member("cost", zeroCost())), nil
	}
	out := jsonv.Object(member("cost", zeroCost()))
	for _, m := range partial.Members() {
		out = out.With(m.Key, m.Value)
	}
	return out, nil
}

// IsFreeKiloModel is the port of `isFreeKiloModel` (src/upstreams/kilo.ts:32).
func IsFreeKiloModel(m jsonv.Value) (bool, error) {
	pricing, err := prop(m, "pricing")
	if err != nil {
		return false, err
	}
	prompt := jsNumber(optProp(pricing, "prompt"))
	completion := jsNumber(optProp(pricing, "completion"))
	if math.IsNaN(prompt) || math.IsInf(prompt, 0) || math.IsNaN(completion) || math.IsInf(completion, 0) {
		id, err := prop(m, "id")
		if err != nil {
			return false, err
		}
		s, ok := id.AsString()
		if !ok {
			return false, errors.New("TypeError: m.id.endsWith is not a function")
		}
		return strings.HasSuffix(s, ":free"), nil
	}
	return prompt == 0 && completion == 0, nil
}

// IsChatKiloModel is the port of `isChatKiloModel` (src/upstreams/kilo.ts:39).
func IsChatKiloModel(m jsonv.Value) (bool, error) {
	arch, err := prop(m, "architecture")
	if err != nil {
		return false, err
	}
	out := optProp(arch, "output_modalities")
	if out.Kind() != jsonv.KindArray {
		return true, nil
	}
	items := out.Items()
	if len(items) != 1 {
		return false, nil
	}
	s, ok := items[0].AsString()
	return ok && s == "text", nil
}

// KiloModel is the port of `kiloModel` (src/upstreams/kilo.ts:44).
func KiloModel(m jsonv.Value, paid *bool) (jsonv.Value, error) {
	arch, err := prop(m, "architecture")
	if err != nil {
		return jsonv.Null(), err
	}
	modalities := optProp(arch, "input_modalities")
	if isNullish(modalities) {
		modalities = jsonv.Array()
	}
	hasImage, err := includesStr(modalities, "image")
	if err != nil {
		return jsonv.Null(), err
	}
	input := jsonv.Array(jsonv.Str("text"))
	if hasImage {
		input = jsonv.Array(jsonv.Str("text"), jsonv.Str("image"))
	}
	ctxVal, err := prop(m, "context_length")
	if err != nil {
		return jsonv.Null(), err
	}
	if isNullish(ctxVal) {
		top := propOr(m, "top_provider")
		ctxVal = optProp(top, "context_length")
	}
	if isNullish(ctxVal) {
		ctxVal = jsonv.Int(0)
	}
	context := jsNumber(ctxVal)
	top := propOr(m, "top_provider")
	outVal := optProp(top, "max_completion_tokens")
	if isNullish(outVal) {
		outVal = jsonv.Int(0)
	}
	output := jsNumber(outVal)
	params := propOr(m, "supported_parameters")
	id := propOr(m, "id")
	name := propOr(m, "name")
	if !truthy(name) {
		name = id
	}
	reasoning := false
	if !isNullish(params) {
		r, err := includesStr(params, "reasoning")
		if err != nil {
			return jsonv.Null(), err
		}
		reasoning = r
	}
	contextWindow := 200_000.0
	if context > 0 {
		contextWindow = context
	}
	maxTokens := 32_768.0
	if output > 0 {
		maxTokens = output
	}
	partial := jsonv.Object(
		member("id", id),
		member("name", name),
		member("source", jsonv.Str("kilo")),
		member("reasoning", jsonv.Bool(reasoning)),
		member("contextWindow", numValue(contextWindow)),
		member("maxTokens", numValue(maxTokens)),
		member("input", input),
		member("compat", jsonv.Object(
			member("supportsReasoningEffort", jsonv.Bool(false)),
			member("supportsDeveloperRole", jsonv.Bool(false)),
		)),
	)
	if paid != nil && *paid {
		partial = partial.With("paid", jsonv.Bool(true))
	}
	if truthy(params) {
		tools, err := includesStr(params, "tools")
		if err != nil {
			return jsonv.Null(), err
		}
		partial = partial.With("supportsTools", jsonv.Bool(tools))
	}
	return MakeModelDef(partial)
}

// IsFreeLlm7Model is the port of `isFreeLlm7Model` (src/upstreams/llm7.ts:74).
func IsFreeLlm7Model(m jsonv.Value) (bool, error) {
	tier, err := prop(m, "tier")
	if err != nil {
		return false, err
	}
	if s, ok := tier.AsString(); ok && s == "pro" {
		return false, nil
	}
	usage := propOr(m, "usage_based_only")
	if b, ok := usage.AsBool(); ok && !b {
		return true, nil
	}
	tierStr, _ := tier.AsString()
	usageTrue := false
	if b, ok := usage.AsBool(); ok && b {
		usageTrue = true
	}
	return tierStr == "turbo" && !usageTrue, nil
}

func capacityField(m jsonv.Value, key string) (float64, error) {
	v, err := prop(m, key)
	if err != nil {
		return 0, err
	}
	return jsNumber(v), nil
}

// CompareModelsByCapacity is the port of `compareModelsByCapacity` (src/upstreams/types.ts:51).
func CompareModelsByCapacity(a jsonv.Value, b jsonv.Value) (float64, error) {
	bCtx, err := capacityField(b, "contextWindow")
	if err != nil {
		return 0, err
	}
	aCtx, err := capacityField(a, "contextWindow")
	if err != nil {
		return 0, err
	}
	if bCtx != aCtx {
		return bCtx - aCtx, nil
	}
	bOut, err := capacityField(b, "maxTokens")
	if err != nil {
		return 0, err
	}
	aOut, err := capacityField(a, "maxTokens")
	if err != nil {
		return 0, err
	}
	return bOut - aOut, nil
}

var preferredDefaultModels = []string{"deepseek-v4.1-flash-free", "big-pickle"}

// PickSmartDefaultModel is the port of `pickSmartDefaultModel` (src/upstreams/types.ts:59).
func PickSmartDefaultModel(models []jsonv.Value, fallback *string) (string, error) {
	fb := "big-pickle"
	if fallback != nil {
		fb = *fallback
	}
	valid := []jsonv.Value{}
	for _, m := range models {
		paid, err := prop(m, "paid")
		if err != nil {
			return "", err
		}
		if truthy(paid) {
			continue
		}
		id, err := prop(m, "id")
		if err != nil {
			return "", err
		}
		s, ok := id.AsString()
		if !ok {
			return "", errors.New("TypeError: m.id.toLowerCase is not a function")
		}
		if strings.Contains(strings.ToLower(s), "safety") {
			continue
		}
		valid = append(valid, m)
	}
	for _, want := range preferredDefaultModels {
		for _, m := range valid {
			id := propOr(m, "id")
			if s, ok := id.AsString(); ok && s == want {
				return want, nil
			}
		}
	}
	byCapacity := func(list []jsonv.Value) []jsonv.Value {
		out := append([]jsonv.Value{}, list...)
		sort.SliceStable(out, func(i, j int) bool {
			c, err := CompareModelsByCapacity(out[i], out[j])
			if err != nil || math.IsNaN(c) {
				return false
			}
			return c < 0
		})
		return out
	}
	reasoning := []jsonv.Value{}
	for _, m := range valid {
		r := propOr(m, "reasoning")
		if truthy(r) {
			reasoning = append(reasoning, m)
		}
	}
	if len(reasoning) > 0 {
		id := propOr(byCapacity(reasoning)[0], "id")
		s, _ := id.AsString()
		return s, nil
	}
	if len(valid) > 0 {
		id := propOr(byCapacity(valid)[0], "id")
		s, _ := id.AsString()
		return s, nil
	}
	return fb, nil
}

// ZenEntryIsFree is the port of `zenEntryIsFree` (src/upstreams/zen.ts:622).
func ZenEntryIsFree(entry jsonv.Value, indexed jsonv.Value) (bool, error) {
	cost, err := prop(entry, "cost")
	if err != nil {
		return false, err
	}
	text := optProp(cost, "text")
	inputVal := optProp(optProp(text, "input"), "price")
	if isNullish(inputVal) {
		inputVal = optProp(optProp(indexed, "cost"), "input")
	}
	outputVal := optProp(optProp(text, "output"), "price")
	if isNullish(inputVal) && isNullish(outputVal) {
		id := propOr(entry, "id")
		s, _ := id.AsString()
		return strings.HasSuffix(s, "-free"), nil
	}
	inputZero := inputVal.Kind() == jsonv.KindNumber && jsNumber(inputVal) == 0
	outputOK := isNullish(outputVal) || (outputVal.Kind() == jsonv.KindNumber && jsNumber(outputVal) == 0)
	return inputZero && outputOK, nil
}

type zenSeed struct {
	id, name      string
	reasoning     bool
	contextWindow float64
	maxTokens     float64
	input         []string
}

var zenSeeds = []zenSeed{
	{id: "iceman-free", name: "Iceman Free", reasoning: true, contextWindow: 262144, maxTokens: 131072, input: []string{"text"}},
	{id: "hy4-flash-free", name: "Hy4 flash Free", reasoning: true, contextWindow: 1048576, maxTokens: 65536, input: []string{"text", "image"}},
	{id: "tidepool-alpha-free", name: "Tidepool Alpha Free", reasoning: true, contextWindow: 1048576, maxTokens: 131072, input: []string{"text"}},
	{id: "flint-40b-free", name: "Flint 40B Free", reasoning: true, contextWindow: 262144, maxTokens: 65536, input: []string{"text"}},
	{id: "big-pickle", name: "Big Pickle", reasoning: true, contextWindow: 200000, maxTokens: 32000, input: []string{"text"}},
	{id: "nemotron-3.5-lightning-free", name: "Nemotron 3.5 Lightning Free", reasoning: true, contextWindow: 262144, maxTokens: 262144, input: []string{"text"}},
	{id: "nemotron-3.5-super-vl-free", name: "Nemotron 3.5 Super VL Free", reasoning: true, contextWindow: 1048576, maxTokens: 131072, input: []string{"text", "image"}},
	{id: "deepseek-v4.1-flash-free", name: "DeepSeek V4.1 Flash Free", reasoning: true, contextWindow: 200000, maxTokens: 32000, input: []string{"text", "image"}},
	{id: "mimo-v2.6-flash-free", name: "MiMo-V2.6-Flash Free", reasoning: true, contextWindow: 200000, maxTokens: 32000, input: []string{"text", "image"}},
	{id: "beam-free", name: "Beam Free", reasoning: true, contextWindow: 1048576, maxTokens: 131072, input: []string{"text"}},
}

// ZenModelFromIndex is the port of `zenModelFromIndex` (src/upstreams/zen.ts:650).
func ZenModelFromIndex(id string, m jsonv.Value) (jsonv.Value, error) {
	var seed *zenSeed
	for i := range zenSeeds {
		if zenSeeds[i].id == id {
			seed = &zenSeeds[i]
			break
		}
	}
	// no seed carries wireApi today, so deliverable is the chat set
	deliverable := map[string]bool{"text": true, "image": true}
	modalitiesVal, err := prop(m, "modalities")
	if err != nil {
		return jsonv.Null(), err
	}
	inputs := optProp(modalitiesVal, "input")
	var rawInputs []jsonv.Value
	if isNullish(inputs) {
		if seed != nil {
			for _, s := range seed.input {
				rawInputs = append(rawInputs, jsonv.Str(s))
			}
		} else {
			rawInputs = []jsonv.Value{jsonv.Str("text")}
		}
	} else if inputs.Kind() == jsonv.KindArray {
		rawInputs = inputs.Items()
	} else if s, ok := inputs.AsString(); ok {
		// JS string .filter does not exist
		_ = s
		return jsonv.Null(), errors.New("TypeError: (m.modalities?.input ?? seed?.input ?? [\"text\"]).filter is not a function")
	} else {
		return jsonv.Null(), errors.New("TypeError: (m.modalities?.input ?? seed?.input ?? [\"text\"]).filter is not a function")
	}
	modalities := []jsonv.Value{}
	for _, item := range rawInputs {
		if s, ok := item.AsString(); ok && deliverable[s] {
			modalities = append(modalities, item)
		}
	}
	nameVal := propOr(m, "name")
	if isNullish(nameVal) {
		if seed != nil {
			nameVal = jsonv.Str(seed.name)
		} else {
			nameVal = jsonv.Str(id)
		}
	}
	reasoningVal := propOr(m, "reasoning")
	reasoning := false
	if isNullish(reasoningVal) {
		if seed != nil {
			reasoning = seed.reasoning
		}
	} else {
		reasoning = truthy(reasoningVal)
		if reasoningVal.Kind() == jsonv.KindBool {
			reasoning, _ = reasoningVal.AsBool()
		}
	}
	limitVal := propOr(m, "limit")
	ctxVal := optProp(limitVal, "context")
	contextWindow := 128_000.0
	if isNullish(ctxVal) {
		if seed != nil {
			contextWindow = seed.contextWindow
		}
	} else {
		contextWindow = jsNumber(ctxVal)
	}
	outVal := optProp(limitVal, "output")
	maxTokens := 16_384.0
	if isNullish(outVal) {
		if seed != nil {
			maxTokens = seed.maxTokens
		}
	} else {
		maxTokens = jsNumber(outVal)
	}
	input := modalities
	if len(input) == 0 {
		input = []jsonv.Value{jsonv.Str("text")}
	}
	reasoningOut := jsonv.Bool(reasoning)
	if !isNullish(reasoningVal) && reasoningVal.Kind() != jsonv.KindBool {
		reasoningOut = reasoningVal
	}
	nameOut := nameVal
	ctxOut := numValue(contextWindow)
	if !isNullish(ctxVal) && ctxVal.Kind() != jsonv.KindNumber {
		ctxOut = ctxVal
	}
	maxOut := numValue(maxTokens)
	if !isNullish(outVal) && outVal.Kind() != jsonv.KindNumber {
		maxOut = outVal
	}
	partial := jsonv.Object(
		member("id", jsonv.Str(id)),
		member("name", nameOut),
		member("source", jsonv.Str("zen")),
		member("reasoning", reasoningOut),
		member("contextWindow", ctxOut),
		member("maxTokens", maxOut),
		member("input", jsonv.Array(input...)),
		member("compat", jsonv.Object(
			member("supportsReasoningEffort", jsonv.Bool(false)),
			member("supportsDeveloperRole", jsonv.Bool(false)),
		)),
	)
	return MakeModelDef(partial)
}
