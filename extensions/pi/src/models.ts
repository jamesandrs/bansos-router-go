import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export interface ModelItem {
  id: string;
  name?: string;
  source?: string;
  context_window?: number;
  max_tokens?: number;
  reasoning?: boolean;
  input?: string[];
}

export const MODELS_CACHE_FILE = path.join(os.homedir(), ".bansos", "pi-models.json");
export const FETCH_TIMEOUT_MS = 5000;

// last resort when the daemon is unreachable and no catalog was ever cached
export const FALLBACK_MODELS: ModelItem[] = [
  { id: "big-pickle", name: "Big Pickle", source: "zen", context_window: 200000, max_tokens: 32768, reasoning: true },
  { id: "deepseek-v4.1-flash-free", name: "DeepSeek V4.1 Flash Free", source: "zen", context_window: 200000, max_tokens: 32768, reasoning: true, input: ["text", "image"] },
  { id: "beam-free", name: "Beam Free", source: "zen", context_window: 1048576, max_tokens: 131072, reasoning: true },
  { id: "iceman-free", name: "Iceman Free", source: "zen", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "hy4-flash-free", name: "Hy4 Flash Free", source: "zen", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "flint-40b-free", name: "Flint 40B Free", source: "zen", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "tidepool-alpha-free", name: "Tidepool Alpha Free", source: "zen", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "mimo-v2.6-flash-free", name: "MiMo-V2.6-Flash Free", source: "zen", context_window: 200000, max_tokens: 32000, reasoning: true, input: ["text", "image"] },
  { id: "nemotron-3.5-lightning-free", name: "Nemotron 3.5 Lightning Free", source: "zen", context_window: 262144, max_tokens: 262144, reasoning: true },
  { id: "nemotron-3.5-super-vl-free", name: "Nemotron 3.5 Super VL Free", source: "zen", context_window: 1048576, max_tokens: 131072, reasoning: true, input: ["text", "image"] },
  { id: "kilo-auto/free", name: "Kilo Auto Free", source: "kilo", context_window: 256000, max_tokens: 32768, reasoning: true },
  { id: "openrouter/free", name: "OpenRouter Free", source: "kilo", context_window: 200000, max_tokens: 65536, reasoning: true, input: ["text", "image"] },
  { id: "nvidia/nemotron-3.5-super-vl:free", name: "NVIDIA: Nemotron 3.5 Super VL (free)", source: "kilo", context_window: 1000000, max_tokens: 65536, reasoning: true, input: ["text", "image"] },
  { id: "nvidia/nemotron-3.5-lightning:free", name: "NVIDIA: Nemotron 3.5 Lightning (free)", source: "kilo", context_window: 1000000, max_tokens: 65536, reasoning: true },
  { id: "nvidia/nemotron-3-ultra-550b-a55b:free", name: "NVIDIA: Nemotron 3 Ultra (free)", source: "kilo", context_window: 1000000, max_tokens: 65536, reasoning: true },
  { id: "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free", name: "NVIDIA: Nemotron 3 Nano Omni (free)", source: "kilo", context_window: 256000, max_tokens: 65536, reasoning: true, input: ["text", "image"] },
  { id: "~recursive/flint-latest:free", name: "Flint Latest (free)", source: "kilo", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "stealth/glyph-cluster", name: "Glyph Cluster", source: "kilo", context_window: 262144, max_tokens: 65536, reasoning: true },
  { id: "gemma4:31b", name: "Gemma 4 31B", source: "llm7", context_window: 262144, max_tokens: 16384, reasoning: true },
  { id: "gpt-oss:20b", name: "gpt-oss:20b", source: "llm7", context_window: 128000, max_tokens: 16384, reasoning: false },
  { id: "mistral-Nemo-Instruct-2407", name: "Mistral Nemo Instruct", source: "llm7", context_window: 128000, max_tokens: 16384, reasoning: false },
  { id: "default", name: "LLM7 Default", source: "llm7", context_window: 128000, max_tokens: 8192, reasoning: false },
  { id: "fast", name: "LLM7 Fast", source: "llm7", context_window: 128000, max_tokens: 8192, reasoning: false },
  { id: "ovh/gpt-oss-120b", name: "GPT-OSS 120B (OVH)", source: "ovh", context_window: 131072, max_tokens: 32768, reasoning: true },
  { id: "ovh/Qwen3.5-397B-A17B", name: "Qwen3.5 397B A17B (OVH)", source: "ovh", context_window: 262144, max_tokens: 65536, reasoning: true, input: ["text", "image"] },
  { id: "ovh/Qwen3.8-27B", name: "Qwen3.8 27B (OVH)", source: "ovh", context_window: 262144, max_tokens: 32768, reasoning: true, input: ["text", "image"] },
  { id: "ovh/DeepSeek-V4.1-Flash-1017", name: "DeepSeek V4.1 Flash (OVH)", source: "ovh", context_window: 262144, max_tokens: 65536, reasoning: true },
];

export function readCachedModels(file = MODELS_CACHE_FILE): ModelItem[] {
  try {
    const cached = JSON.parse(fs.readFileSync(file, "utf8")) as { models?: ModelItem[] };
    return Array.isArray(cached.models) ? cached.models.filter((m) => typeof m?.id === "string") : [];
  } catch {
    return [];
  }
}

export function writeCachedModels(models: ModelItem[], file = MODELS_CACHE_FILE): void {
  try {
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, `${JSON.stringify({ savedAt: new Date().toISOString(), models })}\n`);
  } catch {
    // a read-only home only costs the cache
  }
}

export function toProviderModel(m: ModelItem) {
  return {
    id: m.id,
    name: displayName(m),
    reasoning: m.reasoning ?? false,
    // pi offers xhigh/max only when thinkingLevelMap maps them; omp ignores
    // that field and derives efforts from its own catalog (generic ladder
    // tops out at xhigh), taking an explicit thinking.efforts as
    // authoritative. Send both so combos and reasoning models reach max.
    ...(m.reasoning
      ? {
          thinkingLevelMap: { xhigh: "xhigh", max: "max" },
          thinking: {
            mode: "effort",
            efforts: ["minimal", "low", "medium", "high", "xhigh", "max"],
            effortMap: { max: "max" },
            defaultLevel: "max",
          },
        }
      : {}),
    input: (m.input?.includes("image") ? ["text", "image"] : ["text"]) as ("text" | "image")[],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: m.context_window ?? 256000,
    maxTokens: m.max_tokens ?? 32000,
  };
}

const SOURCE_LABELS: Record<string, string> = { zen: "Zen", kilo: "Kilo", llm7: "LLM7", ovh: "OVH", local: "Local", combo: "Combo" };

export function displayName(m: ModelItem): string {
  const base = m.name ?? m.id;
  if (!m.source) return base;
  const label = SOURCE_LABELS[m.source] ?? m.source;
  return base.toLowerCase().includes(label.toLowerCase()) ? base : `${base} (${label})`;
}

// A daemon that just started serves only its pinned seed until the first
// live refresh lands, so a short live list is partial, not authoritative:
// prefer whichever of live/cached is fuller until the catalog is ready.
export function chooseModels(live: ModelItem[], cached: ModelItem[], catalogReady = true): ModelItem[] {
  if (catalogReady && live.length > 0) return live;
  if (live.length >= cached.length && live.length > 0) return live;
  if (cached.length > 0) return cached;
  if (live.length > 0) return live;
  return FALLBACK_MODELS;
}

// never let a partial startup list shrink the cached full catalog
export function shouldCacheModels(live: ModelItem[], cached: ModelItem[], catalogReady = true): boolean {
  return live.length > 0 && (catalogReady || live.length >= cached.length);
}
