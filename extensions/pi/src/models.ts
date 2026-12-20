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
// No predefined fallback list: when neither exists the provider registers
// empty and the extension's retry loop fills it once the daemon answers.
export function chooseModels(live: ModelItem[], cached: ModelItem[], catalogReady = true): ModelItem[] {
  if (catalogReady && live.length > 0) return live;
  if (live.length >= cached.length && live.length > 0) return live;
  if (cached.length > 0) return cached;
  return live;
}

// never let a partial startup list shrink the cached full catalog
export function shouldCacheModels(live: ModelItem[], cached: ModelItem[], catalogReady = true): boolean {
  return live.length > 0 && (catalogReady || live.length >= cached.length);
}
