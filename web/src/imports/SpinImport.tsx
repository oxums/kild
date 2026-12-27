// The two pages of a Spin import in ImportDialog: where spin.toml is, and what every part of it becomes: one list,
// grouped, each row with its reason and fix (as Render's Blueprints and Railway's staged changes show theirs).
import { AlertTriangle, Boxes, Check, CircleSlash, Copy, Database, FileUp, Info, KeyRound, Table2, Variable } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type DragEvent } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Disclosure } from "@/ui/disclosure";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { toast } from "@/ui/toast";
import { CopyButton } from "@/panel/CopyButton";
import type { ImportReport } from "./api";
import { failureItems, failuresText } from "./failures";
import { GROUPS, rowsOf, sentence, type SpinPreview, type SpinRow, type SpinSource } from "./spin";

/** The API's limit on the request's text; imports.spin.max_bytes is usually lower and says so itself. */
const MAX_FILE = 4 << 20;

export function SpinForm({ value, onChange }: { value: SpinSource; onChange(s: SpinSource): void }) {
  const [over, setOver] = useState(false);
  const file = useRef<HTMLInputElement>(null);
  const set = (k: keyof SpinSource) => (e: { target: { value: string } }) => onChange({ ...value, [k]: e.target.value });
  const take = async (f?: File) => {
    if (!f) return;
    if (f.size > MAX_FILE) {
      toast({ tone: "danger", title: "That is not a spin.toml", description: `${f.name} is over 4 MB. Drop the spin.toml of the application, not its .wasm or an archive.` });
      return;
    }
    onChange({ ...value, by: "manifest", manifest: await f.text() });
  };
  return (
    <div
      className="flex flex-col gap-3"
      onDragOver={(e: DragEvent) => {
        if (!e.dataTransfer.types.includes("Files")) return;
        e.preventDefault();
        setOver(true);
      }}
      onDragLeave={(e: DragEvent) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setOver(false)}
      onDrop={(e: DragEvent) => {
        if (!e.dataTransfer.files.length) return;
        e.preventDefault();
        setOver(false);
        void take(e.dataTransfer.files[0]);
      }}
    >
      <Segmented
        aria-label="Where the application is"
        className="self-start"
        value={value.by}
        onChange={(by) => onChange({ ...value, by })}
        items={[
          { value: "repository", label: "Repository" },
          { value: "manifest", label: "spin.toml" },
        ]}
      />
      {/* Both have the same height, so switching moves nothing. */}
      <div className="grid">
        <div className={cn("col-start-1 row-start-1 flex flex-col gap-3", value.by !== "repository" && "invisible")} aria-hidden={value.by !== "repository"}>
          <Field label="Repository" htmlFor="spin-url" hint="github.com/owner/name or a clone URL. A private one needs a source provider that reaches it.">
            <Input id="spin-url" mono spellCheck={false} autoComplete="off" placeholder="github.com/acme/shop" value={value.url} onChange={set("url")} />
          </Field>
          <div className="grid grid-cols-2 gap-3">
            <Field label="Branch" htmlFor="spin-branch" hint="Empty: the default branch.">
              <Input id="spin-branch" mono spellCheck={false} autoComplete="off" placeholder="main" value={value.branch} onChange={set("branch")} />
            </Field>
            <Field label="Path" htmlFor="spin-path" hint="The spin.toml or its folder. Empty: the root.">
              <Input id="spin-path" mono spellCheck={false} autoComplete="off" placeholder="apps/shop" value={value.path} onChange={set("path")} />
            </Field>
          </div>
        </div>
        <div className={cn("col-start-1 row-start-1 flex flex-col", value.by !== "manifest" && "invisible")} aria-hidden={value.by !== "manifest"}>
          <Field label="spin.toml" htmlFor="spin-toml" hint="Enough when the components come from a registry or an address. For .wasm files next to it, import the repository." className="h-full">
            <Textarea
              id="spin-toml"
              mono
              spellCheck={false}
              value={value.manifest}
              onChange={set("manifest")}
              placeholder={'Paste it, or drop the file here\n\nspin_manifest_version = 2'}
              className={cn("h-24 resize-none transition-shadow duration-150", over && "shadow-[0_0_0_2px_var(--color-accent)]")}
            />
          </Field>
        </div>
      </div>
      <input ref={file} type="file" accept=".toml" aria-label="Choose a spin.toml" className="sr-only" tabIndex={-1} onChange={(e) => (void take(e.target.files?.[0]), (e.target.value = ""))} />
      <Button size="sm" variant="ghost" icon={FileUp} className="self-start" onClick={() => file.current?.click()}>
        Choose a file…
      </Button>
    </div>
  );
}

const ICONS = { function: Boxes, kv: Table2, database: Database, variable: Variable, other: CircleSlash };
const ACTIONS: Record<SpinRow["action"], string> = { create: "New", update: "Update", unchanged: "Unchanged", skip: "Left out", none: "" };

export function SpinPreviewView({ p, report, values, busy, onValue, onToggle }: { p: SpinPreview; report: ImportReport; values: Record<string, string>; busy: boolean; onValue(k: string, v: string): void; onToggle(key: string): void }) {
  const row = (r: SpinRow) => <Row key={r.key} r={r} report={report} value={r.value ? (values[r.value.variable] ?? "") : ""} busy={busy} onValue={onValue} onToggle={onToggle} />;
  return (
    <div className="flex flex-col gap-4" aria-busy={busy || undefined}>
      {GROUPS.map((g) => {
        const { rows, variables } = rowsOf(p, g.id);
        if (!rows.length && !variables.length) return null;
        return (
          <section key={g.id} aria-labelledby={`spin-${g.id}`}>
            <h3 id={`spin-${g.id}`} className={cn("mb-1.5 text-xs font-medium", g.id === "becomes" ? "text-fg-muted" : "text-warning", g.id === "lost" && "flex items-center gap-1")}>
              {g.title} <span className="tabular-nums text-fg-faint">{rows.length + variables.length}</span>
              {g.id === "lost" && <CopyButton text={failuresText(report)} what="the failures as text" className="-my-1 ml-auto" />}
            </h3>
            {rows.length > 0 && (
              <ul className="flex flex-col divide-y divide-line rounded-md shadow-[0_0_0_1px_var(--color-line)]">
                <AnimatePresence initial={false}>{rows.map(row)}</AnimatePresence>
              </ul>
            )}
            {variables.length > 0 && (
              <div className="mt-2">
                <Disclosure label={`${variables.length} ${variables.length === 1 ? "variable has its value" : "variables have their values"}`}>
                  <ul className="flex flex-col divide-y divide-line rounded-md shadow-[0_0_0_1px_var(--color-line)]">{variables.map(row)}</ul>
                </Disclosure>
              </div>
            )}
          </section>
        );
      })}
      {p.notes.length > 0 && (
        <Disclosure label={`${p.notes.length} ${p.notes.length === 1 ? "note" : "notes"} about the file`}>
          <ul className="list-disc pl-4 text-fg-muted">
            {p.notes.map((n) => (
              <li key={n}>{n}</li>
            ))}
          </ul>
        </Disclosure>
      )}
    </div>
  );
}

function Row({ r, report, value, busy, onValue, onToggle }: { r: SpinRow; report: ImportReport; value: string; busy: boolean; onValue(k: string, v: string): void; onToggle(key: string): void }) {
  const spring = useSpring("snappy");
  const Icon = r.value?.secret ? KeyRound : ICONS[r.kind];
  const out = r.action === "skip";
  const login = r.check?.state === "login"; // its text has the registry, the reason and the fix
  const toggle = out ? "Include" : "Leave out";
  const copy = (text: string) => void navigator.clipboard?.writeText(text).then(() => toast({ tone: "success", title: "Copied" }));
  const menu = useContextMenu(() => [
    ...(r.optional ? [{ kind: "item" as const, label: toggle, icon: out ? Check : CircleSlash, disabled: busy ? ("Reading the application" as const) : (false as const), onSelect: () => onToggle(r.key) }, { kind: "separator" as const }] : []),
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => copy(r.title) },
    { kind: "item", label: "Copy how to fix it", icon: Copy, disabled: r.fix ? false : "Nothing to fix", onSelect: () => copy(r.fix ?? "") },
    ...(r.group === "lost" ? [{ kind: "separator" as const }, ...failureItems(report)] : []),
  ]);
  const id = `spin-value-${r.value?.variable}`;
  return (
    <motion.li layout="position" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring}>
      <div onContextMenu={menu} className="flex items-start gap-2.5 px-3 py-2">
        <Icon size={14} className={cn("mt-1 shrink-0", r.group === "becomes" ? "text-fg-subtle" : "text-warning")} aria-hidden />
        <div className={cn("flex min-w-0 flex-1 flex-col gap-0.5 text-xs text-fg-muted transition-opacity duration-150", out && "opacity-50")}>
          <div className="flex min-h-6 items-baseline gap-2 text-[13px] leading-6">
            {r.value ? (
              <label htmlFor={id} className="truncate font-mono text-fg">
                {r.title}
              </label>
            ) : (
              <span className={cn("min-w-0 leading-5 break-words text-fg", out && "line-through")}>{r.title}</span>
            )}
            <span className={cn("shrink-0 text-[11px]", r.action === "update" ? "text-accent" : r.action === "create" ? "text-fg-muted" : "text-fg-subtle")}>{ACTIONS[r.action]}</span>
          </div>
          {r.detail && r.detail !== ACTIONS[r.action] && <p className="break-words">{r.detail}</p>}
          {r.reason && !login && <p className="break-words text-fg">{sentence(r.reason)}</p>}
          {r.fix && !login && (
            <p className="break-words">
              <b className="font-medium">Fix:</b> {r.fix}
            </p>
          )}
          {r.check && r.group === "becomes" && !out && (
            <p className={cn("flex items-start gap-1.5", r.check.state === "login" && "text-warning")}>
              {r.check.state === "runs" ? <Check size={12} className="mt-0.5 shrink-0 text-success" aria-hidden /> : r.check.state === "login" ? <AlertTriangle size={12} className="mt-0.5 shrink-0" aria-hidden /> : <Info size={12} className="mt-0.5 shrink-0" aria-hidden />}
              <span className="min-w-0 break-words">{r.check.text}</span>
            </p>
          )}
          {!!r.check?.missing.length && (
            <ul className="list-disc pl-4 text-fg-subtle">
              {r.check.missing.map((m) => (
                <li key={m.name} className="break-words">
                  <span className="font-mono text-[11px]">{m.name}</span>
                  {[m.cause, m.fix].filter(Boolean).map((t) => ` · ${t}`)}
                </li>
              ))}
            </ul>
          )}
          {r.notes.map((n) => (
            <p key={n} className="break-words text-fg-subtle">
              {n}
            </p>
          ))}
          {r.value && (
            <Input
              id={id}
              className="mt-1"
              type={r.value.secret ? "password" : "text"}
              autoComplete={r.value.secret ? "new-password" : "off"}
              aria-required={r.value.required || undefined}
              value={value}
              onChange={(e) => onValue(r.value!.variable, e.target.value)}
              placeholder={r.value.filled ? (r.value.secret ? "Has a value. Type to replace it" : r.value.default || "Has a value. Type to replace it") : r.value.required ? "Required" : r.value.secret ? "Empty for now" : r.value.default || "Empty"}
            />
          )}
        </div>
        {r.optional && (
          <Button size="xs" variant="ghost" disabled={busy} aria-label={`${toggle}: ${r.title}`} onClick={() => onToggle(r.key)}>
            {toggle}
          </Button>
        )}
      </div>
    </motion.li>
  );
}
