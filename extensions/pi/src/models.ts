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

// omp sub-sessions (Agents architect, sub-agents) run with extensions
// disabled, so a provider registered via pi.registerProvider does not
// exist there and they fail with "No API key found for bansosr".
// Persist the same provider into omp's models.yml (discovery pulls the
// live model list from the daemon) so every session resolves it.
// Managed block is marker-delimited and rewritten when the endpoint
// changes; user content outside it is preserved.
const OMP_BLOCK_START = "# >>> bansosr (managed by pi-bansos-router)";
const OMP_BLOCK_END = "# <<< bansosr";

export function ompAgentDir(): string {
  return process.env.PI_CODING_AGENT_DIR ?? path.join(os.homedir(), ".omp", "agent");
}

export function ensureOmpProviderConfig(baseUrl: string, agentDir = ompAgentDir()): void {
  try {
    const yamlPath = path.join(agentDir, "models.yaml");
    const file = fs.existsSync(yamlPath) ? yamlPath : path.join(agentDir, "models.yml");
    const entry = (indent: string) =>
      [
        `${indent}${OMP_BLOCK_START}`,
        `${indent}bansosr:`,
        `${indent}  baseUrl: ${baseUrl}`,
        `${indent}  apiKey: bansos`,
        `${indent}  api: openai-responses`,
        `${indent}  discovery:`,
        `${indent}    type: openai-models-list`,
        `${indent}${OMP_BLOCK_END}`,
      ].join("\n");
    let text = "";
    try {
      text = fs.readFileSync(file, "utf8");
    } catch {
      // missing file: create below
    }
    if (text.includes(OMP_BLOCK_START)) {
      const start = text.indexOf(OMP_BLOCK_START);
      const lineStart = text.lastIndexOf("\n", start) + 1;
      const indent = text.slice(lineStart, start);
      const end = text.indexOf(OMP_BLOCK_END, start);
      if (end === -1) return;
      const lineEnd = text.indexOf("\n", end);
      const next = text.slice(0, lineStart) + entry(indent) + (lineEnd === -1 ? "\n" : text.slice(lineEnd));
      if (next !== text) fs.writeFileSync(file, next);
      return;
    }
    if (/^\s*bansosr:/m.test(text)) return; // user-defined provider wins
    fs.mkdirSync(agentDir, { recursive: true });
    if (/^providers:\s*$/m.test(text)) {
      const next = text.replace(/^providers:\s*$/m, `providers:\n${entry("  ")}`);
      fs.writeFileSync(file, next);
    } else if (text.trim() === "") {
      fs.writeFileSync(file, `providers:\n${entry("  ")}\n`);
    } else {
      fs.writeFileSync(file, `${text.replace(/\n*$/, "\n")}providers:\n${entry("  ")}\n`);
    }
  } catch {
    // read-only home: main-session registration still works
  }
}
