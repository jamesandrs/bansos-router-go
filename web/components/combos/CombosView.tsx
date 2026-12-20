import { useEffect, useMemo, useState } from "preact/hooks";
import { ArrowDown, ArrowUp, Check, Layers, Plus, Save, Search, Trash2, X } from "lucide-preact";
import type { ModelCombo, ModelItem } from "../../types";
import { fetchConfig, saveConfig } from "../../services/api";
import { getProviderDotColor, groupModelsByProvider } from "../../utils/agent";
import { formatProviderLabel } from "../../utils/models";

interface CombosViewProps {
  models: ModelItem[];
  blockedSources: Set<string>;
  active: boolean;
  onApplied: () => void;
}

const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const MAX_MODELS = 20;

export function CombosView({ models, blockedSources, active, onApplied }: CombosViewProps) {
  const [saved, setSaved] = useState<ModelCombo[] | null>(null);
  const [draft, setDraft] = useState<ModelCombo[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [notice, setNotice] = useState<{ type: "success" | "error"; message: string } | null>(null);
  const [pickerFor, setPickerFor] = useState<number | null>(null);
  const [search, setSearch] = useState("");
  const [providerFilter, setProviderFilter] = useState("all");
  const [manualId, setManualId] = useState("");

  // combos themselves are not pickable members
  const catalog = useMemo(() => models.filter((m) => (m.source || m.owned_by) !== "combo"), [models]);
  const pickable = useMemo(
    () => catalog.filter((m) => !blockedSources.has((m.source || m.owned_by || "").toLowerCase())),
    [catalog, blockedSources],
  );
  const byId = useMemo(() => new Map(catalog.map((m) => [m.id, m])), [catalog]);
  const providers = useMemo(() => groupModelsByProvider(pickable).map((g) => g.provider), [pickable]);

  async function load() {
    setLoading(true);
    try {
      const config = await fetchConfig();
      const combos = config.saved.combos ?? [];
      setSaved(combos);
      setDraft(combos.map((c) => ({ name: c.name, models: [...c.models] })));
    } catch (err) {
      setNotice({ type: "error", message: err instanceof Error ? err.message : "Failed to load combos" });
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    if (active && saved === null) void load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active]);

  const dirty = saved !== null && JSON.stringify(draft) !== JSON.stringify(saved);
  const valid =
    draft.every((c) => NAME_RE.test(c.name.trim()) && c.models.length > 0 && c.models.length <= MAX_MODELS) &&
    new Set(draft.map((c) => c.name.trim().toLowerCase())).size === draft.length;

  const setCombo = (index: number, patch: Partial<ModelCombo>) =>
    setDraft(draft.map((c, i) => (i === index ? { ...c, ...patch } : c)));

  function toggleModel(index: number, id: string) {
    const combo = draft[index];
    if (!combo) return;
    if (combo.models.includes(id)) {
      setCombo(index, { models: combo.models.filter((m) => m !== id) });
    } else if (combo.models.length < MAX_MODELS) {
      setCombo(index, { models: [...combo.models, id] });
    }
  }

  function addMany(index: number, ids: string[]) {
    const combo = draft[index];
    if (!combo) return;
    const next = [...combo.models];
    for (const id of ids) {
      if (!next.includes(id) && next.length < MAX_MODELS) next.push(id);
    }
    setCombo(index, { models: next });
  }

  function move(index: number, at: number, delta: number) {
    const combo = draft[index];
    if (!combo) return;
    const to = at + delta;
    if (to < 0 || to >= combo.models.length) return;
    const next = [...combo.models];
    const [item] = next.splice(at, 1);
    next.splice(to, 0, item!);
    setCombo(index, { models: next });
  }

  async function handleSave() {
    setSaving(true);
    setNotice(null);
    try {
      const combos = draft.map((c) => ({ name: c.name.trim(), models: [...new Set(c.models)] }));
      const next = await saveConfig({ combos });
      const savedCombos = next.saved.combos ?? combos;
      setSaved(savedCombos);
      setDraft(savedCombos.map((c) => ({ name: c.name, models: [...c.models] })));
      setNotice({ type: "success", message: "Combos saved and active. Request them as combo/<name>." });
      onApplied();
    } catch (err) {
      setNotice({ type: "error", message: err instanceof Error ? err.message : "Failed to save combos" });
    } finally {
      setSaving(false);
    }
  }

  const query = search.trim().toLowerCase();
  const visible = pickable.filter((m) => {
    const provider = (m.source || m.owned_by || "other").toLowerCase();
    if (providerFilter !== "all" && provider !== providerFilter) return false;
    return !query || m.id.toLowerCase().includes(query) || m.name?.toLowerCase().includes(query);
  });
  const groups = groupModelsByProvider(visible);

  return (
    <div className="space-y-3 sm:space-y-4">
      <div className="rounded-xl border border-[#1c1f2b] bg-[#10121a] p-4 sm:p-5 shadow-xs space-y-4">
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-[#1c1f2b] pb-3">
          <div>
            <span className="text-xs font-bold text-white tracking-tight uppercase">Model combos</span>
            <p className="text-[11px] text-[#71717a] mt-0.5">
              Ordered fallback lists across providers, like 9router combos. Request <code className="font-mono">combo/&lt;name&gt;</code> (or the
              bare name) and bansos-go tries each model in order. Applies as soon as you save.
            </p>
          </div>
          <div className="flex gap-2">
            <button
              type="button"
              onClick={() => setDraft([...draft, { name: "", models: [] }])}
              className="inline-flex items-center gap-1.5 px-3 min-h-10 rounded-md bg-[#202026] border border-[#2e2e38] text-xs font-medium text-[#d4d4d8] hover:text-white cursor-pointer"
            >
              <Plus className="h-3.5 w-3.5" /> Add combo
            </button>
            <button
              type="button"
              disabled={!dirty || !valid || saving}
              onClick={() => void handleSave()}
              className="inline-flex items-center gap-1.5 px-3 min-h-10 rounded-md bg-[#2563eb] text-xs font-semibold text-white cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
            >
              <Save className="h-3.5 w-3.5" /> {saving ? "Saving…" : "Save combos"}
            </button>
          </div>
        </div>

        {notice && (
          <p className={`text-xs rounded-lg px-3 py-2 border ${notice.type === "success" ? "text-emerald-300 bg-emerald-950/40 border-emerald-800/40" : "text-rose-300 bg-rose-950/40 border-rose-800/40"}`} role="status">
            {notice.message}
          </p>
        )}
        {!valid && draft.length > 0 && (
          <p className="text-xs text-rose-300">Each combo needs a unique id-safe name (letters, digits, . _ -) and 1–{MAX_MODELS} models.</p>
        )}

        {loading && saved === null ? (
          <p className="text-xs text-[#9393a0] py-6 text-center">Loading combos…</p>
        ) : draft.length === 0 ? (
          <div className="py-10 text-center space-y-2">
            <Layers className="h-6 w-6 mx-auto text-[#71717a]" />
            <p className="text-xs text-[#9393a0]">No combos yet. Add one, then pick models from any provider — no typing ids.</p>
          </div>
        ) : (
          draft.map((combo, index) => (
            <div key={index} className="rounded-lg border border-[#1c1f2b] bg-[#0c0e14] p-3 space-y-3">
              <div className="flex flex-wrap gap-2 items-center">
                <input
                  type="text"
                  value={combo.name}
                  spellcheck={false}
                  placeholder="combo name, e.g. glm-first"
                  aria-label="Combo name"
                  onInput={(e) => setCombo(index, { name: (e.target as HTMLInputElement).value })}
                  className="flex-1 min-w-44 min-h-10 bg-[#10121a] border border-[#1c1f2b] rounded-lg px-3 text-xs font-mono text-white focus:outline-none focus:border-[#2563eb]"
                />
                <code className="text-[11px] font-mono text-[#9393a0]">combo/{combo.name.trim() || "…"}</code>
                <span className="text-[11px] font-mono text-[#71717a]">{combo.models.length}/{MAX_MODELS} models</span>
                <button
                  type="button"
                  onClick={() => {
                    setDraft(draft.filter((_, i) => i !== index));
                    if (pickerFor === index) setPickerFor(null);
                  }}
                  className="inline-flex items-center gap-1 px-3 min-h-10 rounded-md bg-[#202026] border border-[#2e2e38] text-xs text-[#d4d4d8] hover:text-white cursor-pointer"
                >
                  <Trash2 className="h-3.5 w-3.5" /> Remove
                </button>
              </div>

              {combo.models.length === 0 ? (
                <p className="text-[11px] text-[#71717a]">No models selected yet — pick from the catalog below. Order is fallback order.</p>
              ) : (
                <ol className="space-y-1">
                  {combo.models.map((id, at) => {
                    const model = byId.get(id);
                    const provider = model ? (model.source || model.owned_by || "other").toLowerCase() : null;
                    return (
                      <li key={id} className="flex items-center gap-2 rounded-lg bg-[#10121a] border border-[#1c1f2b] px-2.5 py-1.5">
                        <span className="font-mono text-[10px] text-[#71717a] w-5 text-right shrink-0">{at + 1}.</span>
                        {provider && <span className={`h-1.5 w-1.5 rounded-full shrink-0 ${getProviderDotColor(provider)}`} aria-hidden="true" />}
                        <span className="font-mono text-xs text-white truncate flex-1 min-w-0">{id}</span>
                        {provider ? (
                          <span className="text-[10px] text-[#9393a0] shrink-0">{formatProviderLabel(provider)}</span>
                        ) : (
                          <span className="text-[10px] px-1.5 rounded bg-amber-950/60 text-amber-400 shrink-0" title="Not in the current catalog; kept as-is and skipped until it returns">
                            not in catalog
                          </span>
                        )}
                        {model?.reasoning && <span className="text-[10px] px-1.5 rounded bg-emerald-950/60 text-emerald-400 shrink-0">Think</span>}
                        <button type="button" aria-label={`Move ${id} up`} disabled={at === 0} onClick={() => move(index, at, -1)} className="p-1.5 rounded text-[#9393a0] hover:text-white disabled:opacity-30 cursor-pointer">
                          <ArrowUp className="h-3.5 w-3.5" />
                        </button>
                        <button type="button" aria-label={`Move ${id} down`} disabled={at === combo.models.length - 1} onClick={() => move(index, at, 1)} className="p-1.5 rounded text-[#9393a0] hover:text-white disabled:opacity-30 cursor-pointer">
                          <ArrowDown className="h-3.5 w-3.5" />
                        </button>
                        <button type="button" aria-label={`Remove ${id}`} onClick={() => toggleModel(index, id)} className="p-1.5 rounded text-[#9393a0] hover:text-rose-300 cursor-pointer">
                          <X className="h-3.5 w-3.5" />
                        </button>
                      </li>
                    );
                  })}
                </ol>
              )}

              <button
                type="button"
                aria-expanded={pickerFor === index}
                onClick={() => setPickerFor(pickerFor === index ? null : index)}
                className="px-3 min-h-10 rounded-md bg-[#202026] border border-[#2e2e38] text-xs font-medium text-[#d4d4d8] hover:text-white cursor-pointer"
              >
                {pickerFor === index ? "Hide model picker" : "Pick models across providers"}
              </button>

              {pickerFor === index && (
                <div className="rounded-lg border border-[#1c1f2b] bg-[#10121a] p-2 space-y-2">
                  <div className="relative">
                    <Search className="absolute left-2.5 top-1/2 -translate-y-1/2 h-3.5 w-3.5 text-[#9393a0]" aria-hidden="true" />
                    <input
                      type="text"
                      value={search}
                      aria-label="Search models"
                      onInput={(e) => setSearch((e.target as HTMLInputElement).value)}
                      placeholder="Search models across providers…"
                      className="w-full pl-8 pr-3 py-2 bg-[#0c0e14] border border-[#1c1f2b] rounded-lg text-xs text-white placeholder-[#8b8b96] focus:outline-none focus:border-[#2563eb]"
                    />
                  </div>
                  <div className="flex flex-wrap gap-1.5" role="group" aria-label="Provider filter">
                    {["all", ...providers].map((provider) => (
                      <button
                        key={provider}
                        type="button"
                        aria-pressed={providerFilter === provider}
                        onClick={() => setProviderFilter(provider)}
                        className={`px-2.5 min-h-8 rounded-full border text-[11px] cursor-pointer ${providerFilter === provider ? "bg-[#2563eb] border-[#2563eb] text-white" : "bg-[#0c0e14] border-[#242838] text-[#d4d4d8] hover:text-white"}`}
                      >
                        {provider === "all" ? "All providers" : formatProviderLabel(provider)}
                      </button>
                    ))}
                  </div>

                  <div className="max-h-80 overflow-y-auto pr-1 space-y-2">
                    {groups.length === 0 ? (
                      <p className="px-2.5 py-6 text-center text-xs text-[#9393a0]">
                        {pickable.length === 0 ? "No models loaded yet — refresh the catalog on the Models tab." : "No models match."}
                      </p>
                    ) : (
                      groups.map((group) => (
                        <fieldset key={group.provider} className="min-w-0 space-y-0.5">
                          <legend className="sr-only">{group.label}</legend>
                          <div className="flex items-center gap-2 px-2.5 py-1">
                            <span className={`h-1.5 w-1.5 rounded-full shrink-0 ${getProviderDotColor(group.provider)}`} aria-hidden="true" />
                            <span className="flex-1 text-[10px] font-semibold tracking-wider uppercase text-[#8b8b96]">{group.label}</span>
                            <span className="font-mono text-[10px] text-[#9393a0]">
                              {group.models.filter((m) => combo.models.includes(m.id)).length}/{group.models.length}
                            </span>
                            <button
                              type="button"
                              onClick={() => addMany(index, group.models.map((m) => m.id))}
                              className="text-[11px] text-[#60a5fa] hover:text-white cursor-pointer px-1.5 py-1"
                            >
                              Add all shown
                            </button>
                          </div>
                          {group.models.map((m) => {
                            const selected = combo.models.includes(m.id);
                            const order = combo.models.indexOf(m.id);
                            return (
                              <label
                                key={m.id}
                                className={`flex items-center gap-2.5 px-2.5 min-h-10 rounded-lg text-xs cursor-pointer ${selected ? "bg-[#16233f] text-white" : "text-[#d4d4d8] hover:bg-[#202028] hover:text-white"}`}
                              >
                                <input
                                  type="checkbox"
                                  checked={selected}
                                  onChange={() => toggleModel(index, m.id)}
                                  className="h-4 w-4 shrink-0 accent-[#2563eb] cursor-pointer"
                                />
                                <span className="font-mono truncate flex-1 min-w-0">{m.id}</span>
                                {m.reasoning && <span className="text-[10px] px-1.5 rounded bg-emerald-950/60 text-emerald-400 shrink-0">Think</span>}
                                {selected && (
                                  <span className="inline-flex items-center gap-1 text-[10px] font-mono text-[#60a5fa] shrink-0">
                                    <Check className="h-3 w-3" /> #{order + 1}
                                  </span>
                                )}
                              </label>
                            );
                          })}
                        </fieldset>
                      ))
                    )}
                  </div>

                  <div className="flex gap-2 border-t border-[#1c1f2b] pt-2">
                    <input
                      type="text"
                      value={manualId}
                      spellcheck={false}
                      aria-label="Model id not in catalog"
                      onInput={(e) => setManualId((e.target as HTMLInputElement).value)}
                      placeholder="…or add an id not in the catalog (paid / dropped promo)"
                      className="flex-1 min-w-0 min-h-10 bg-[#0c0e14] border border-[#1c1f2b] rounded-lg px-3 text-xs font-mono text-white focus:outline-none focus:border-[#2563eb]"
                    />
                    <button
                      type="button"
                      disabled={!manualId.trim()}
                      onClick={() => {
                        toggleModel(index, manualId.trim());
                        setManualId("");
                      }}
                      className="px-3 min-h-10 rounded-md bg-[#202026] border border-[#2e2e38] text-xs text-[#d4d4d8] hover:text-white cursor-pointer disabled:opacity-40"
                    >
                      Add id
                    </button>
                  </div>
                </div>
              )}
            </div>
          ))
        )}
      </div>
    </div>
  );
}
