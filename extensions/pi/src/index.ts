import { spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import type { ExtensionAPI, ExtensionCommandContext } from "@earendil-works/pi-coding-agent";
import {
  chooseModels,
  ensureOmpProviderConfig,
  FETCH_TIMEOUT_MS,
  readCachedModels,
  shouldCacheModels,
  toProviderModel,
  writeCachedModels,
  type ModelItem,
} from "./models.js";

const DEFAULT_PORT = 17070;
const STATE_FILE = path.join(os.homedir(), ".bansos", "state.json");

interface DaemonEndpoint {
  host: string;
  port: number;
}

interface DaemonState {
  pid?: number;
  port?: number;
  bind?: string;
}

function readDaemonState(): DaemonState | null {
  try {
    return JSON.parse(fs.readFileSync(STATE_FILE, "utf8")) as DaemonState;
  } catch {
    return null;
  }
}

// live port comes from state.json (the daemon auto-bumps a taken port)
function readEndpoint(): DaemonEndpoint {
  const state = readDaemonState();
  if (typeof state?.port !== "number") return { host: "127.0.0.1", port: DEFAULT_PORT };
  const bind = state.bind ?? "127.0.0.1";
  // a wildcard bind is an accept address, not something to dial
  const host = bind === "0.0.0.0" || bind === "::" || bind === "" ? "127.0.0.1" : bind;
  return { host, port: state.port };
}

let endpoint: DaemonEndpoint = { host: "127.0.0.1", port: DEFAULT_PORT };

const baseUrl = (e: DaemonEndpoint = endpoint) => `http://${e.host}:${e.port}/v1`;
const healthUrl = (e: DaemonEndpoint = endpoint) => `http://${e.host}:${e.port}/health`;
const modelsUrl = (e: DaemonEndpoint = endpoint) => `http://${e.host}:${e.port}/v1/models`;
const EXTENSION_VERSION = "0.1.5";
// the Go daemon binary; the TypeScript original's `bansos` is a different program
const DAEMON_BIN = "bansos-go";

// model loading: never block omp startup on the daemon/catalog. Provider
// extensions load pre-TUI with no host timeout, so awaiting a cold daemon
// (spawn + upstream catalog refresh) froze startup for 16-30s. Register
// the cached catalog immediately and load live models in background
// rounds that re-register when they land. Only a cache-less first run
// waits, briefly, so the provider is not empty on first frame.
const NO_CACHE_BUDGET_MS = 1_500;
const BACKGROUND_BUDGET_MS = 10 * 60_000;

function sleep(ms: number, unref = false): Promise<void> {
  return new Promise((resolve) => {
    const timer = setTimeout(resolve, ms);
    if (unref) timer.unref?.();
  });
}

function isNewer(current: string, latest: string): boolean {
  const parse = (v: string) => v.replace(/^v/, "").split(".").map((n) => parseInt(n, 10) || 0);
  const [cMaj = 0, cMin = 0, cPat = 0] = parse(current);
  const [lMaj = 0, lMin = 0, lPat = 0] = parse(latest);
  if (lMaj !== cMaj) return lMaj > cMaj;
  if (lMin !== cMin) return lMin > cMin;
  return lPat > cPat;
}

async function checkExtensionUpdate(): Promise<{ hasUpdate: boolean; latest: string; current: string }> {
  try {
    const res = await fetch("https://api.github.com/repos/jamesandrs/bansos-router-go/releases/latest", {
      signal: AbortSignal.timeout(1000),
      headers: { accept: "application/vnd.github+json" },
    });
    if (res.ok) {
      const data = (await res.json()) as { tag_name?: string };
      const latest = data.tag_name?.replace(/^v/, "");
      if (latest && isNewer(EXTENSION_VERSION, latest)) {
        return { hasUpdate: true, latest, current: EXTENSION_VERSION };
      }
    }
  } catch {
    // ignore
  }
  return { hasUpdate: false, latest: EXTENSION_VERSION, current: EXTENSION_VERSION };
}

// pid of the daemon this extension started, so shutdown stops only that one
let spawnedDaemonPid: number | null = null;

async function isDaemonAlive(e: DaemonEndpoint = endpoint): Promise<boolean> {
  return new Promise((resolve) => {
    const req = http.get(healthUrl(e), { timeout: 1000 }, (res) => {
      res.resume();
      resolve(res.statusCode === 200);
    });
    req.on("error", () => resolve(false));
    req.on("timeout", () => {
      req.destroy();
      resolve(false);
    });
  });
}

type DaemonEnsureResult = "ready" | "missing" | "timeout";

// Spawn `bansos-go start --bg` if the daemon is offline and wait for
// /health. "missing" means the binary is not on PATH: retrying the spawn
// in this round cannot help, so callers stop blocking on it.
async function ensureDaemonRunning(waitMs = 10_000): Promise<DaemonEnsureResult> {
  endpoint = readEndpoint();
  if (await isDaemonAlive()) return "ready";

  let spawnFailed = false;
  try {
    const child =
      process.platform === "win32"
        ? spawn(process.env.ComSpec || "cmd.exe", ["/d", "/s", "/c", DAEMON_BIN, "start", "--bg"], {
            stdio: "ignore",
            detached: true,
            windowsHide: true,
          })
        : spawn(DAEMON_BIN, ["start", "--bg"], {
            stdio: "ignore",
            detached: true,
          });
    child.on("error", () => {
      spawnFailed = true;
    });
    child.unref();
  } catch {
    return "missing";
  }

  const deadline = Date.now() + waitMs;
  while (Date.now() < deadline) {
    if (spawnFailed) return "missing";
    await sleep(200);
    // re-read each tick: the spawned daemon may land on a bumped port, published in state.json
    endpoint = readEndpoint();
    if (await isDaemonAlive()) {
      spawnedDaemonPid = readDaemonState()?.pid ?? null;
      return "ready";
    }
  }
  return spawnFailed ? "missing" : "timeout";
}

interface ModelsResult {
  models: ModelItem[];
  catalogReady: boolean;
}

async function fetchModelsOnce(e: DaemonEndpoint = endpoint): Promise<ModelsResult> {
  try {
    const res = await fetch(modelsUrl(e), { signal: AbortSignal.timeout(FETCH_TIMEOUT_MS) });
    if (!res.ok) return { models: [], catalogReady: false };
    const json = (await res.json()) as { data?: ModelItem[]; catalog_ready?: boolean };
    // older daemons have no flag: their list is as ready as it gets
    return { models: json.data ?? [], catalogReady: json.catalog_ready !== false };
  } catch {
    return { models: [], catalogReady: false };
  }
}

// A daemon that just started serves only its pinned seed (some models,
// possibly outdated) until the first live refresh lands. Poll with backoff
// until the catalog is ready instead of registering that partial list,
// keeping the fullest list seen if the refresh outlasts the budget.
async function fetchModels(budgetMs: number, e: DaemonEndpoint = endpoint): Promise<ModelsResult> {
  const deadline = Date.now() + budgetMs;
  let best: ModelsResult = { models: [], catalogReady: false };
  let delay = 500;
  for (;;) {
    const result = await fetchModelsOnce(e);
    if (result.models.length > best.models.length) best = result;
    if (result.catalogReady && result.models.length > 0) return result;
    const remaining = deadline - Date.now();
    if (remaining <= 0) return best;
    await sleep(Math.min(delay, remaining));
    delay = Math.min(delay * 2, 2000);
  }
}

interface LiveModels extends ModelsResult {
  daemonMissing: boolean;
}

// Retry rounds of ensure-daemon + fetch-catalog until the live catalog is
// ready or the budget runs out. Each round re-reads state.json, so a
// daemon that died, restarted, or moved ports mid-load is picked up.
async function loadLiveModels(budgetMs: number): Promise<LiveModels> {
  const deadline = Date.now() + budgetMs;
  let best: ModelsResult = { models: [], catalogReady: false };
  let delay = 500;
  for (;;) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) return { ...best, daemonMissing: false };
    const state = await ensureDaemonRunning(Math.min(10_000, remaining));
    if (state === "missing") return { ...best, daemonMissing: true };
    if (state === "ready") {
      const slice = Math.min(deadline - Date.now(), 15_000);
      if (slice > 0) {
        const result = await fetchModels(slice);
        if (result.models.length > best.models.length) best = result;
        if (result.catalogReady && result.models.length > 0) return { ...result, daemonMissing: false };
      }
    }
    const left = deadline - Date.now();
    if (left <= 0) return { ...best, daemonMissing: false };
    await sleep(Math.min(delay, left));
    delay = Math.min(delay * 2, 5000);
  }
}

export default async function (pi: ExtensionAPI) {
  let registeredEndpoint = endpoint;
  let registeredCount = 0;
  let stopped = false;

  const register = (models: ModelItem[]) => {
    registeredEndpoint = endpoint;
    registeredCount = models.length;
    ensureOmpProviderConfig(baseUrl(registeredEndpoint));
    pi.registerProvider("bansosr", {
      baseUrl: baseUrl(registeredEndpoint),
      apiKey: "bansos",
      api: "openai-responses",
      models: models.map(toProviderModel),
    });
  };

  const applyLive = (live: ModelsResult) => {
    const cached = readCachedModels();
    if (shouldCacheModels(live.models, cached, live.catalogReady)) writeCachedModels(live.models);
    register(chooseModels(live.models, cached, live.catalogReady));
  };

  endpoint = readEndpoint();
  const cached = readCachedModels();
  let liveReady = false;
  if (cached.length > 0) {
    register(cached);
  } else {
    const live = await loadLiveModels(NO_CACHE_BUDGET_MS);
    liveReady = live.catalogReady && live.models.length > 0;
    applyLive(live);
  }

  // Live catalog loads in the background (cold daemon spawn, upstream
  // refresh, daemon installed/started after omp, network still coming
  // up): retry rounds re-register when the live list lands.
  // registerProvider takes effect immediately after the initial load.
  if (!liveReady) {
    void (async () => {
      const deadline = Date.now() + BACKGROUND_BUDGET_MS;
      let delay = 0;
      while (!stopped && Date.now() < deadline) {
        if (delay > 0) await sleep(delay, true);
        if (stopped) return;
        const retry = await loadLiveModels(20_000);
        if (stopped) return;
        if (retry.catalogReady && retry.models.length > 0) {
          applyLive(retry);
          return;
        }
        // partial progress beats a thinner provider while retries continue
        if (retry.models.length > registeredCount) applyLive(retry);
        delay = delay === 0 ? 2000 : Math.min(delay * 2, 30_000);
      }
    })();
  }

  pi.registerCommand("bansosr", {
    description: "Check bansos-go router daemon status and models",
    handler: async (_args: string, ctx: ExtensionCommandContext) => {
      // manual retry: start the daemon / wait for the catalog, then
      // re-register so this session picks up the live list and port
      const live = await loadLiveModels(15_000);
      if (live.models.length > 0) applyLive(live);
      if (!(await isDaemonAlive(registeredEndpoint))) {
        ctx.ui.notify(
          live.daemonMissing
            ? "bansos-go binary not found on PATH. Install bansos-router-go, then run /bansosr again."
            : "bansos-go daemon is NOT running. Try: bansos-go start --bg",
          "error",
        );
        return;
      }
      let relayInfo = "";
      try {
        const res = await fetch(healthUrl(registeredEndpoint), { signal: AbortSignal.timeout(1000) });
        if (res.ok) {
          const body = (await res.json()) as { relay?: { enabled: boolean; url: string } };
          if (body.relay?.enabled && body.relay.url) {
            relayInfo = `, relay: ${body.relay.url}`;
          } else {
            relayInfo = ", relay: off";
          }
        }
      } catch {
        // ignore
      }
      const catalogNote = live.catalogReady ? "" : ", catalog still refreshing";
      ctx.ui.notify(
        `pi-bansos-router v${EXTENSION_VERSION} · daemon online (${registeredCount} models${relayInfo}${catalogNote})`,
        "info",
      );

      const update = await checkExtensionUpdate();
      if (update.hasUpdate) {
        ctx.ui.notify(
          `Update available for pi-bansos-router: ${update.current} -> ${update.latest} (run: omp plugin marketplace update bansos && omp plugin upgrade pi-bansos-router@bansos)`,
          "info",
        );
      }
    },
  });

  // auto kill daemon only when omp completely quits, not on session switch (/resume /new)
  pi.on("session_shutdown", async (event) => {
    stopped = true;
    if (spawnedDaemonPid === null || event.reason !== "quit") return;
    // signal only our pid (not `bansos-go stop`, which scans all); re-check state.json for recycling
    if (readDaemonState()?.pid !== spawnedDaemonPid) return;
    try {
      process.kill(spawnedDaemonPid, "SIGTERM");
    } catch {
      // already gone
    }
  });
}
