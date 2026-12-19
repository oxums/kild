// Access: who can reach the bucket without a key, and which web origins may
// call it from a browser (D164). Both are bucket config, staged like every
// change: public access is reviewed and takes effect when deployed (anything
// that exposes more asks first, saying what becomes reachable), CORS rules
// apply at once where instant changes are on. CORS edits collect in a local
// draft with a raw JSON/XML view and a tester, then Save stages them in one go.
import { useQuery } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Copy, Ellipsis, Globe, Lock, Plus, ShieldAlert, Sparkles, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState, type KeyboardEvent } from "react";
import { envQuery, useResource } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { copyText } from "@/canvas/ops";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input, Textarea } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { accessOf, appOrigins, CORS_METHODS, corsPresets, corsProblem, matchCors, parseCors, prefixProblem, ruleProblems, toS3Json, toXml, type CorsRule } from "./access";
import { setAccess } from "./ops";
import { useBucket } from "./queries";

const card = "rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]";
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export function AccessTab({ envId, bucketId }: { envId: string; bucketId: string }) {
  return (
    <div className="flex flex-col gap-5">
      <PublicSection envId={envId} bucketId={bucketId} />
      <CorsSection envId={envId} bucketId={bucketId} />
    </div>
  );
}

// ---------------------------------------------------------------- public access

function PublicSection({ envId, bucketId }: { envId: string; bucketId: string }) {
  const r = useResource(envId, bucketId);
  const b = useBucket(envId, bucketId).data;
  const snappy = useSpring("snappy");
  const acc = accessOf(r?.config);
  const [prefix, setPrefix] = useState("");
  const problem = prefix.trim() ? prefixProblem(prefix.trim(), acc.publicPrefixes) : undefined;
  const pendingDeploy = !!b && (b.public !== acc.publicRead || !!b.publicList !== acc.publicList || !same(b.publicPrefixes ?? [], acc.publicPrefixes));
  const set = (change: Parameters<typeof setAccess>[2], what?: string) => setAccess(envId, bucketId, change, what);
  const addPrefix = async () => {
    const p = prefix.trim();
    if (!p || problem) return;
    if (await set({ publicPrefixes: [...acc.publicPrefixes, p] }, "public folder")) setPrefix("");
  };
  const menu = useContextMenu((): MenuEntry[] => [
    acc.publicRead
      ? { kind: "item", label: "Make private", icon: Lock, onSelect: () => void set({ publicRead: false }, "private bucket") }
      : { kind: "item", label: "Make public…", icon: Globe, onSelect: () => void set({ publicRead: true }, "public read") },
    { kind: "item", label: acc.publicList ? "Turn listing off" : "Allow listing…", disabled: acc.publicRead ? false : "Make the bucket public first", onSelect: () => void set({ publicList: !acc.publicList }, "public listing") },
    { kind: "separator" },
    ...(b?.publicUrls ?? []).map((u, i): MenuEntry => ({ kind: "item", label: i ? "Copy virtual-host URL" : "Copy public URL", icon: Copy, onSelect: () => copyText(u, "public URL") })),
  ]);

  return (
    <div className={cn(card, "flex flex-col gap-3")} onContextMenu={menu}>
      <div className="flex items-start gap-3">
        <span className={cn("mt-0.5 grid size-7 shrink-0 place-items-center rounded-full transition-colors", acc.publicRead ? "bg-warning/15 text-warning" : "bg-surface-3 text-fg-subtle")}>
          {acc.publicRead ? <Globe size={14} aria-hidden /> : <Lock size={14} aria-hidden />}
        </span>
        <div className="min-w-0 flex-1">
          <h3 id="k-bkt-public-title" className="text-[13px] font-medium text-fg">
            Public access
          </h3>
          <p className="text-2xs text-pretty text-fg-subtle">
            {acc.publicRead
              ? `Anyone with a URL can download ${acc.publicPrefixes.length ? "objects in the public folders" : "any object"} without a key. Writes always need a key.`
              : "Only requests signed with a bucket key, or presigned links, can read it."}
          </p>
        </div>
        <Segmented
          size="sm"
          aria-label="Public access"
          value={acc.publicRead ? "public" : "private"}
          onChange={(v) => void set({ publicRead: v === "public" }, v === "public" ? "public read" : "private bucket")}
          items={[
            { value: "private", label: "Private", icon: Lock },
            { value: "public", label: "Public read", icon: Globe },
          ]}
        />
      </div>

      <AnimatePresence initial={false}>
        {acc.publicRead && (
          <motion.div key="public" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
            <div className="flex flex-col gap-3 border-t border-line pt-3">
              <div className="flex items-start gap-3">
                <div className="min-w-0 flex-1">
                  <label htmlFor="k-bkt-list" className="text-[13px] text-fg">
                    Allow listing
                  </label>
                  <p className="text-2xs text-pretty text-fg-subtle">Anyone can list key names (ListObjects). Off: a file is only found by someone who knows its key.</p>
                </div>
                <Switch id="k-bkt-list" aria-label="Allow public listing" checked={acc.publicList} onCheckedChange={(v) => void set({ publicList: v }, "public listing")} />
              </div>

              <div className="flex flex-col gap-1.5">
                <span className="text-xs font-medium text-fg-muted">Public folders</span>
                <ul className="flex min-h-7 flex-wrap items-center gap-1.5" aria-label="Public folders">
                  <AnimatePresence initial={false} mode="popLayout">
                    {acc.publicPrefixes.length === 0 && (
                      <motion.li key="all" layout initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={snappy} className="text-2xs text-fg-subtle">
                        The whole bucket. Add a folder to limit it.
                      </motion.li>
                    )}
                    {acc.publicPrefixes.map((p) => (
                      <motion.li
                        key={p}
                        layout
                        initial={{ opacity: 0, scale: 0.9 }}
                        animate={{ opacity: 1, scale: 1 }}
                        exit={{ opacity: 0, scale: 0.9 }}
                        transition={snappy}
                        className="inline-flex h-7 items-center gap-1 rounded-full bg-surface-2 pr-1 pl-2.5 font-mono text-2xs text-fg shadow-[0_0_0_1px_var(--color-line)]"
                      >
                        {p}
                        <IconButton
                          label={`Stop making ${p} public`}
                          icon={X}
                          size="icon-sm"
                          className="size-5 rounded-full"
                          onClick={() => set({ publicPrefixes: acc.publicPrefixes.filter((x) => x !== p) }, "public folder")}
                        />
                      </motion.li>
                    ))}
                  </AnimatePresence>
                </ul>
                <div className="flex items-start gap-2">
                  <Field className="flex-1" error={problem}>
                    <Input
                      aria-label="Add a public folder"
                      mono
                      spellCheck={false}
                      autoComplete="off"
                      placeholder="assets/"
                      value={prefix}
                      aria-invalid={!!problem}
                      onChange={(e) => setPrefix(e.target.value)}
                      onKeyDown={(e) => e.key === "Enter" && void addPrefix()}
                    />
                  </Field>
                  <Button icon={Plus} disabled={!prefix.trim() || !!problem} onClick={addPrefix}>
                    Add
                  </Button>
                </div>
              </div>

              <div className="flex flex-col gap-1">
                <span className="text-xs font-medium text-fg-muted">Public URL</span>
                {b?.publicUrls?.length ? (
                  b.publicUrls.map((u, i) => (
                    <div key={u} className="flex h-8 items-center gap-3">
                      <span className="w-20 shrink-0 text-2xs text-fg-subtle">{i ? "Virtual host" : "Path style"}</span>
                      <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">
                        {u}
                        <span className="text-fg-subtle">{"<key>"}</span>
                      </span>
                      <CopyButton text={u} what="public URL" />
                    </div>
                  ))
                ) : (
                  <p className="text-2xs text-pretty text-fg-subtle">Shown once you deploy. Right-click an object in Objects to copy its public URL.</p>
                )}
              </div>

              {b?.publicBlocked && (
                <p role="alert" className="flex items-start gap-2 rounded-md bg-danger/10 p-2 text-2xs text-pretty text-danger">
                  <ShieldAlert size={14} className="mt-px shrink-0" aria-hidden />
                  Public buckets are turned off on this Kild (setting s3.gateway.public.allowed), so anonymous requests are refused. An admin can turn it on in Settings.
                </p>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <p className="h-4 text-2xs text-fg-subtle" aria-live="polite">
        {pendingDeploy ? "Staged: public access changes take effect when you deploy." : acc.publicRead ? "" : "One private file to share? Right-click it in Objects: Copy presigned link."}
      </p>
    </div>
  );
}

// ---------------------------------------------------------------- CORS

type Item = { k: number; rule: CorsRule };
type View = "rules" | "json" | "xml";
let seq = 0;
const items = (rules: CorsRule[]): Item[] => rules.map((rule) => ({ k: ++seq, rule }));
const blank = (): CorsRule => ({ allowedOrigins: [], allowedMethods: ["GET", "HEAD"] });

function CorsSection({ envId, bucketId }: { envId: string; bucketId: string }) {
  const r = useResource(envId, bucketId);
  const b = useBucket(envId, bucketId).data;
  const origins = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => appOrigins(v.resources) }).data ?? [];
  const saved = accessOf(r?.config).cors;
  const [savedKeys, setSavedKeys] = useState<number[]>([]); // the cards' keys at the last save, so saving doesn't remount them
  const savedItems = saved.map((rule, i): Item => ({ k: savedKeys[i] ?? -1 - i, rule })); // by position: a refetch keeps the cards
  const [draft, setDraft] = useState<Item[] | null>(null);
  const [view, setView] = useState<View>("rules");
  const [raw, setRaw] = useState<{ text: string; error?: string } | null>(null);
  const list = draft ?? savedItems;
  const rules = list.map((i) => i.rule);
  const dirty = draft !== null && !same(rules, saved);
  const problem = raw?.error ?? corsProblem(rules);
  const pendingApply = !!b && !same(b.cors ?? [], saved);

  const edit = (next: Item[]) => {
    setDraft(next);
    setRaw(null);
  };
  const update = (k: number, rule: CorsRule) => edit(list.map((i) => (i.k === k ? { k, rule } : i)));
  const move = (k: number, by: number) => {
    const at = list.findIndex((i) => i.k === k);
    const to = at + by;
    if (to < 0 || to >= list.length) return;
    const next = [...list];
    [next[at], next[to]] = [next[to]!, next[at]!];
    edit(next);
  };
  const ruleMenu = (k: number): MenuEntry[] => {
    const at = list.findIndex((i) => i.k === k);
    return [
      { kind: "item", label: "Move up", icon: ArrowUp, disabled: at > 0 ? false : "Already first", onSelect: () => move(k, -1) },
      { kind: "item", label: "Move down", icon: ArrowDown, disabled: at < list.length - 1 ? false : "Already last", onSelect: () => move(k, 1) },
      { kind: "item", label: "Duplicate", icon: Copy, onSelect: () => edit([...list.slice(0, at + 1), { k: ++seq, rule: structuredClone(list[at]!.rule) }, ...list.slice(at + 1)]) },
      { kind: "separator" },
      { kind: "item", label: "Delete rule", icon: Trash2, danger: true, onSelect: () => edit(list.filter((i) => i.k !== k)) },
    ];
  };
  const presetMenu: MenuEntry[] = corsPresets.map((p) => ({
    kind: "item",
    label: p.label,
    onSelect: () => edit([...list, ...items(p.rules({ origins }))]),
  }));
  const switchView = (v: View) => {
    setView(v);
    setRaw(v === "rules" ? null : { text: v === "json" ? toS3Json(rules) : toXml(rules) });
  };
  const typeRaw = (text: string) => {
    const parsed = parseCors(text);
    if ("error" in parsed) return setRaw({ text, error: parsed.error });
    setDraft(items(parsed.rules));
    setRaw({ text });
  };
  const save = async () => {
    if (problem || !dirty) return;
    if (await setAccess(envId, bucketId, { cors: rules }, "CORS rules")) {
      setSavedKeys(list.map((i) => i.k));
      setDraft(null);
      setRaw(view === "rules" ? null : { text: view === "json" ? toS3Json(rules) : toXml(rules) });
    }
  };
  const discard = () => {
    setDraft(null);
    setRaw(view === "rules" ? null : { text: view === "json" ? toS3Json(saved) : toXml(saved) });
  };

  return (
    <section className="flex flex-col gap-2" aria-labelledby="k-bkt-cors-title">
      <div className="flex items-center gap-2">
        <h3 id="k-bkt-cors-title" className="flex-1 text-xs font-medium text-fg-muted">
          CORS
        </h3>
        <Segmented
          size="sm"
          aria-label="CORS view"
          value={view}
          onChange={switchView}
          items={[
            { value: "rules", label: "Rules" },
            { value: "json", label: "JSON", title: "The aws CLI's put-bucket-cors form; R2 and Cloudflare JSON paste in too" },
            { value: "xml", label: "XML", title: "S3's CORSConfiguration" },
          ]}
        />
        <DropdownMenu
          align="end"
          entries={presetMenu}
          trigger={
            <Button size="sm" variant="ghost" icon={Sparkles}>
              Presets
            </Button>
          }
        />
      </div>
      <p className="text-2xs text-pretty text-fg-subtle">
        Which websites may call this bucket from a browser. The first rule that matches the origin, method and headers answers; no match and the browser is refused. No rules: the instance-wide setting s3.gateway.cors.origins applies. CORS grants nothing a request without a browser couldn't do, so it applies without a deploy.
      </p>

      {view === "rules" ? (
        <ol className="flex flex-col gap-2">
          <AnimatePresence initial={false} mode="popLayout">
            {list.map((i, n) => (
              <RuleCard key={i.k} n={n + 1} rule={i.rule} onChange={(rule) => update(i.k, rule)} menu={() => ruleMenu(i.k)} />
            ))}
          </AnimatePresence>
          <motion.li layout>
            <Button variant="outline" size="sm" icon={Plus} className="w-full" onClick={() => edit([...list, { k: ++seq, rule: blank() }])}>
              Add rule
            </Button>
          </motion.li>
        </ol>
      ) : (
        <Field error={raw?.error}>
          <Textarea
            aria-label={view === "json" ? "CORS rules as JSON" : "CORS rules as XML"}
            mono
            spellCheck={false}
            className="max-h-96 min-h-40"
            value={raw?.text ?? ""}
            aria-invalid={!!raw?.error}
            onChange={(e) => typeRaw(e.target.value)}
          />
        </Field>
      )}

      <div className="flex h-8 items-center gap-2">
        <span className={cn("min-w-0 flex-1 truncate text-2xs", problem ? "text-danger" : "text-fg-subtle")} title={problem}>
          {problem ?? (dirty ? `${rules.length} ${rules.length === 1 ? "rule" : "rules"}, not saved yet` : pendingApply ? "Staged: applies with the draft." : "")}
        </span>
        <AnimatePresence initial={false}>
          {dirty && (
            <motion.div key="actions" className="flex gap-2" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.96 }}>
              <Button size="sm" variant="ghost" onClick={discard}>
                Discard
              </Button>
              <Button size="sm" variant="primary" disabled={!!problem} onClick={save}>
                Save
              </Button>
            </motion.div>
          )}
        </AnimatePresence>
      </div>

      <Tester rules={rules} />
    </section>
  );
}

function RuleCard({ n, rule, onChange, menu }: { n: number; rule: CorsRule; onChange(r: CorsRule): void; menu(): MenuEntry[] }) {
  const snappy = useSpring("snappy");
  const ctx = useContextMenu(menu);
  const p = ruleProblems(rule);
  const age = rule.maxAgeSeconds;
  return (
    <motion.li layout initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.97 }} transition={snappy} className={cn(card, "flex flex-col gap-2.5")}>
      <div className="flex items-center gap-2" onContextMenu={ctx}>
        <span className="text-xs font-medium text-fg">Rule {n}</span>
        <input
          aria-label={`Rule ${n} name`}
          placeholder="name (optional)"
          maxLength={255}
          value={rule.id ?? ""}
          onChange={(e) => onChange({ ...rule, id: e.target.value || undefined })}
          className="h-6 min-w-0 flex-1 rounded-xs bg-transparent px-1 text-2xs text-fg-muted outline-none placeholder:text-fg-subtle focus:bg-surface-2"
        />
        <DropdownMenu align="end" entries={menu()} trigger={<IconButton label={`Rule ${n} actions`} icon={Ellipsis} size="icon-sm" />} />
      </div>
      <TagField label="Origins" values={rule.allowedOrigins} onChange={(v) => onChange({ ...rule, allowedOrigins: v })} placeholder="https://app.example.com, https://*.example.com or *" error={p.allowedOrigins} />
      <div className="flex flex-col gap-1">
        <span className="text-xs text-fg-muted">Methods</span>
        <fieldset className="flex flex-wrap gap-1.5" aria-label={`Rule ${n} methods`}>
          {CORS_METHODS.map((m) => {
            const on = rule.allowedMethods.includes(m);
            return (
              <button
                key={m}
                type="button"
                aria-pressed={on}
                onClick={() => onChange({ ...rule, allowedMethods: on ? rule.allowedMethods.filter((x) => x !== m) : CORS_METHODS.filter((x) => x === m || rule.allowedMethods.includes(x)) })}
                className={cn(
                  "k-ring h-6 rounded-full px-2.5 font-mono text-2xs transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.95]",
                  on ? "bg-accent/15 text-accent shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_45%,transparent)]" : "bg-surface-2 text-fg-subtle shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
                )}
              >
                {m}
              </button>
            );
          })}
        </fieldset>
        {p.allowedMethods && <span className="text-2xs text-danger">{p.allowedMethods}</span>}
      </div>
      <div className="grid grid-cols-2 gap-2">
        <TagField label="Allowed headers" values={rule.allowedHeaders ?? []} onChange={(v) => onChange({ ...rule, allowedHeaders: v })} placeholder="* or content-type" error={p.allowedHeaders} />
        <TagField label="Exposed headers" values={rule.exposeHeaders ?? []} onChange={(v) => onChange({ ...rule, exposeHeaders: v })} placeholder="ETag" error={p.exposeHeaders} />
      </div>
      <Field label="Preflight cache (seconds)" error={p.maxAgeSeconds} hint={age === undefined ? "Empty: the instance default (s3.gateway.cors.max_age)." : undefined}>
        <Input
          type="number"
          min={0}
          mono
          inputMode="numeric"
          placeholder="Default"
          value={age ?? ""}
          onChange={(e) => onChange({ ...rule, maxAgeSeconds: e.target.value === "" ? undefined : Number(e.target.value) })}
        />
      </Field>
    </motion.li>
  );
}

/** Chips with a trailing input: Enter, comma or paste adds; Backspace on an empty input removes the last. */
function TagField({ label, values, onChange, placeholder, error }: { label: string; values: string[]; onChange(v: string[]): void; placeholder: string; error?: string }) {
  const id = useId();
  const snappy = useSpring("snappy");
  const [text, setText] = useState("");
  const add = (raw: string) => {
    const parts = raw
      .split(/[\s,]+/)
      .map((s) => s.trim())
      .filter((s) => s && !values.includes(s));
    if (parts.length) onChange([...values, ...new Set(parts)]);
    setText("");
  };
  const key = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "Enter" || e.key === ",") {
      e.preventDefault();
      add(text);
    } else if (e.key === "Backspace" && !text && values.length) onChange(values.slice(0, -1));
  };
  return (
    <Field label={label} htmlFor={id} error={error}>
      <div className="flex min-h-8 flex-wrap items-center gap-1 rounded-sm bg-surface-2 px-1 py-1 shadow-[0_0_0_1px_var(--color-line)] focus-within:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_18%,transparent)]">
        <AnimatePresence initial={false} mode="popLayout">
          {values.map((v) => (
            <motion.span
              key={v}
              layout
              initial={{ opacity: 0, scale: 0.9 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: 0.9 }}
              transition={snappy}
              className="inline-flex h-6 max-w-full items-center gap-0.5 rounded-xs bg-surface-3 pr-0.5 pl-1.5 font-mono text-2xs text-fg"
            >
              <span className="truncate">{v}</span>
              <button type="button" aria-label={`Remove ${v}`} onClick={() => onChange(values.filter((x) => x !== v))} className="k-ring grid size-5 place-items-center rounded-xs text-fg-subtle hover:text-fg">
                <X size={11} aria-hidden />
              </button>
            </motion.span>
          ))}
        </AnimatePresence>
        <input
          id={id}
          value={text}
          spellCheck={false}
          autoComplete="off"
          placeholder={values.length ? "" : placeholder}
          onChange={(e) => (/[,\n]/.test(e.target.value) ? add(e.target.value) : setText(e.target.value))}
          onKeyDown={key}
          onBlur={() => text.trim() && add(text)}
          className="h-6 min-w-24 flex-1 bg-transparent px-1 font-mono text-2xs text-fg outline-none placeholder:text-fg-subtle"
        />
      </div>
    </Field>
  );
}

/** Try an origin and method against the rules being edited: which rule answers, or why the browser is refused. */
function Tester({ rules }: { rules: CorsRule[] }) {
  const [origin, setOrigin] = useState("");
  const [method, setMethod] = useState<(typeof CORS_METHODS)[number]>("GET");
  const o = origin.trim();
  const at = o ? matchCors(rules, o, method) : -1;
  return (
    <div className="flex flex-col gap-1.5 rounded-md bg-canvas p-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2">
        <Input aria-label="Origin to test" mono spellCheck={false} placeholder="Test an origin: https://app.example.com" value={origin} onChange={(e) => setOrigin(e.target.value)} className="h-7 flex-1" />
        <Segmented size="sm" aria-label="Method to test" value={method} onChange={setMethod} items={CORS_METHODS.map((m) => ({ value: m, label: m }))} />
      </div>
      <p className="h-4 truncate text-2xs" aria-live="polite">
        {!o ? (
          <span className="text-fg-subtle">Checks the rules above, unsaved edits included. Preflights that ask for headers also need them in Allowed headers.</span>
        ) : rules.length === 0 ? (
          <span className="text-fg-subtle">No rules of its own: the instance setting s3.gateway.cors.origins decides.</span>
        ) : at >= 0 ? (
          <span className="text-live">
            Allowed by rule {at + 1}
            {rules[at]!.id ? ` (${rules[at]!.id})` : ""}.
          </span>
        ) : (
          <span className="text-danger">Refused: no rule allows {method} from this origin.</span>
        )}
      </p>
    </div>
  );
}
