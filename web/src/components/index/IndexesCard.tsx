// Settings › Component indexes: where components can be installed from
// (component.index.urls), one row per index with how its last check went.
// Adding takes an address and a key, also pasted in one go. The Browse page
// reads the same list.
//
// Research: VS Code's and Homebrew's lists of sources (add by address, remove
// in the row), apt's and Flatpak's rule that a source and its key belong
// together, NN/g on confirmation (name what is affected).
import { BadgeCheck, Copy, FolderOpen, Globe, KeyRound, PackageSearch, Plus, RotateCw, Trash2 } from "lucide-react";
import { useNavigate } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState } from "react";
import { useNow } from "@/backups/parts";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { copy, errorText } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { held } from "@/settings/held";
import { useResolvedSetting, useSettingDef, useValuePending } from "@/settings/store";
import { writeSetting } from "@/settings/screen-write";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";
import type { IndexList } from "./api";
import { checkEntry, entryName, INDEXES_KEY, joinIndexes, parseIndexes, readPaste, sourceOfEntry, withOfficial, type IndexEntry } from "./indexes";
import { plural, since, sourceLine, sourceName } from "./logic";
import { checkNow } from "./ops";
import { useIndexList, useIndexLive } from "./queries";

const TONES = { quiet: "text-fg-subtle", info: "text-fg-subtle", warning: "text-warning", danger: "text-danger" } as const;

export function IndexesCard() {
  const admin = useIsAdmin() === true;
  useIndexLive(admin);
  const q = useIndexList(admin);
  const r = useResolvedSetting(INDEXES_KEY);
  const def = useSettingDef(INDEXES_KEY);
  const pending = useValuePending(INDEXES_KEY);
  const spring = useSpring("snappy");
  const [adding, setAdding] = useState(false);
  const entries = parseIndexes(String(r?.value ?? def?.default ?? ""));
  const denied = !admin ? "Only admins of this Kild can change the indexes" : r?.locked ? `Locked: ${r.locked}` : pending && "Not loaded yet";
  const save = (l: readonly IndexEntry[]) => writeSetting(INDEXES_KEY, joinIndexes(l), r);

  const add = async (e: IndexEntry) => {
    if (!(await save([...entries, e]))) return;
    setAdding(false);
    await checkNow();
  };
  const remove = async (e: IndexEntry) => {
    const name = nameOf(e, q.data);
    const mine = q.data?.items.filter((i) => i.installed && i.installed.index === sourceOfEntry(e, q.data.sources)?.name).length ?? 0;
    const body = mine
      ? `${plural(mine, "installed component")} came from it. ${mine === 1 ? "It keeps" : "They keep"} running, but without updates or warnings about unsafe versions.`
      : "Its components can't be installed from Browse any more. Nothing that runs changes.";
    if (!(await confirm({ title: `Remove ${name}?`, body, confirmLabel: "Remove index", danger: true }))) return;
    if (await save(entries.filter((x) => x !== e))) toast({ tone: "success", title: `${name} is removed` });
  };

  return (
    <div data-setting={INDEXES_KEY} tabIndex={-1} className="flex flex-col outline-none">
      {entries.length > 0 ? (
        <ul aria-label="Component indexes" inert={pending} aria-busy={pending || undefined} className={cn("flex flex-col py-1", pending && held)}>
          <AnimatePresence initial={false}>
            {entries.map((e) => (
              <motion.li key={e.official ? "official" : e.location} layout="position" initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
                <Row e={e} list={q.data} denied={denied} onRemove={() => remove(e)} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        <p className="px-4 py-3 text-xs text-fg-subtle">No index is set up, so there is nothing to browse. Package files (.kpkg) still work.</p>
      )}
      {(q.data?.error || q.error) && (
        <p role="alert" className="px-4 pb-2 text-2xs leading-4 text-pretty text-danger">
          <SettingText text={q.data?.error ?? errorText(q.error)} />
        </p>
      )}
      <div className="border-t border-line">
        <Reveal show={adding}>
          <AddForm entries={entries} onAdd={add} onClose={() => setAdding(false)} />
        </Reveal>
        <Reveal show={!adding}>
          <div className="flex min-h-11 items-center gap-1.5 px-4 py-2">
            <Button size="xs" icon={Plus} disabled={!!denied} title={denied || undefined} onClick={() => setAdding(true)}>
              Add an index
            </Button>
            {!entries.some((e) => e.official) && (
              <Button size="xs" variant="ghost" icon={BadgeCheck} disabled={!!denied} title={denied || undefined} onClick={async () => void ((await save(withOfficial(entries))) && (await checkNow()))}>
                Add Kild's index
              </Button>
            )}
            <span className="flex-1" />
            <Button size="xs" variant="ghost" icon={RotateCw} disabled={!admin || !entries.length} onClick={checkNow}>
              Check now
            </Button>
          </div>
        </Reveal>
      </div>
    </div>
  );
}

function nameOf(e: IndexEntry, list: IndexList | undefined) {
  const s = list && sourceOfEntry(e, list.sources);
  return s && (s.official || s.name) ? sourceName(s) : entryName(e);
}

function Row({ e, list, denied, onRemove }: { e: IndexEntry; list: IndexList | undefined; denied: string | false; onRemove(): Promise<void> }) {
  const navigate = useNavigate();
  const now = useNow();
  const s = list && sourceOfEntry(e, list.sources);
  const line = s && sourceLine(s, now);
  const name = nameOf(e, list);
  const Icon = e.official ? BadgeCheck : e.location.startsWith("https:") ? Globe : FolderOpen;
  const state = !s || !line ? "" : s.state === "notReady" ? "Not published yet" : s.refused ? "Refused" : s.state === "empty" ? (s.error ? "Couldn't be read" : "Not read yet") : s.state === "frozen" ? "Out of date" : s.error ? "Last check failed" : `${plural(s.components, "component")}${s.checkedAt ? ` · ${since(s.checkedAt, now)}` : ""}`;
  const browse = () => void navigate({ to: "/components/browse" });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Browse components", icon: PackageSearch, onSelect: browse },
    { kind: "item", label: "Check now", icon: RotateCw, onSelect: () => void checkNow() },
    { kind: "separator" },
    { kind: "item", label: "Copy the address", icon: Copy, disabled: !(e.location || s?.location) && "It has no address yet", onSelect: () => void copy(e.location || s!.location, "the address") },
    { kind: "item", label: "Copy the public key", icon: KeyRound, disabled: !e.key && "Kild's own key is built in", onSelect: () => void copy(e.key, "the public key") },
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: denied, onSelect: () => void onRemove() },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; checking and removing are buttons too
    <div className="group px-4 py-2 transition-colors duration-150 hover:bg-tint/[0.03]" onContextMenu={menu}>
      <div className="flex min-h-9 items-center gap-3">
        <span className={cn("grid size-7 shrink-0 place-items-center rounded-md bg-surface-3", e.official ? "text-accent" : "text-fg-muted")}>
          <Icon size={15} strokeWidth={1.9} aria-hidden />
        </span>
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="truncate text-[13px] leading-4.5 text-fg">{name}</span>
          <span className="truncate font-mono text-2xs text-fg-subtle" title={e.location || undefined}>{e.official ? "official" : e.location}</span>
        </span>
        {/* One slot: the state and the hover actions swap in place, nothing moves. */}
        <span className="relative grid h-8 w-52 shrink-0 items-center justify-items-end">
          <span className={cn("tabular col-start-1 row-start-1 text-2xs transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:-translate-y-0.5 group-focus-within:opacity-0 group-hover:-translate-y-0.5 group-hover:opacity-0", TONES[line?.tone ?? "quiet"])}>{state}</span>
          <span className="col-start-1 row-start-1 flex translate-y-0.5 gap-0.5 opacity-0 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:translate-y-0 group-focus-within:opacity-100 group-hover:translate-y-0 group-hover:opacity-100 [@media(hover:none)]:opacity-100">
            <IconButton label={`Browse ${name}`} size="icon-sm" icon={PackageSearch} onClick={browse} />
            <IconButton label={denied || `Remove ${name}`} size="icon-sm" icon={Trash2} disabled={!!denied} onClick={onRemove} />
          </span>
        </span>
      </div>
      {line?.text && line.tone !== "info" && (
        <p className={cn("mt-0.5 pl-10 text-2xs leading-4 text-pretty break-words", TONES[line.tone])}>
          <SettingText text={line.text} />
        </p>
      )}
    </div>
  );
}

function AddForm({ entries, onAdd, onClose }: { entries: IndexEntry[]; onAdd(e: IndexEntry): Promise<void>; onClose(): void }) {
  const id = useId();
  const [location, setLocation] = useState("");
  const [key, setKey] = useState("");
  const [tried, setTried] = useState(false);
  const keyRef = useRef<HTMLInputElement>(null);
  const bad = checkEntry(location.trim(), key.trim(), entries);
  // Both parts at once, or a .pub file with its comment: each lands in its field.
  const paste = (e: React.ClipboardEvent<HTMLInputElement>) => {
    const p = readPaste(e.clipboardData.getData("text"));
    if (!p.key) return;
    e.preventDefault();
    if (p.location) setLocation(p.location);
    setKey(p.key);
    keyRef.current?.focus();
  };
  const submit = async () => {
    setTried(true);
    if (!bad.location && !bad.key) await onAdd({ official: false, location: location.trim(), key: key.trim() });
  };
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Escape is a shortcut for Cancel
    <div className="flex flex-col gap-3 px-4 py-3" onKeyDown={(e) => (e.key === "Escape" ? (e.stopPropagation(), onClose()) : e.key === "Enter" && e.target instanceof HTMLInputElement && void submit())}>
      <div className="grid grid-cols-2 items-start gap-3">
        <Field label="Address" htmlFor={`${id}-a`} error={tried && bad.location} hint="Its index.json, or a folder on this server">
          <Input id={`${id}-a`} mono autoFocus spellCheck={false} autoComplete="off" placeholder="https://example.com/index.json" value={location} aria-invalid={(tried && !!bad.location) || undefined} onChange={(e) => setLocation(e.target.value)} onPaste={paste} />
        </Field>
        <Field label="Public key" htmlFor={`${id}-k`} error={tried && bad.key} hint="From its owner, not from the same address">
          <Input id={`${id}-k`} ref={keyRef} mono spellCheck={false} autoComplete="off" placeholder="RWQ…" value={key} aria-invalid={(tried && !!bad.key) || undefined} onChange={(e) => setKey(e.target.value)} onPaste={paste} />
        </Field>
      </div>
      <div className="flex items-center gap-1.5">
        <p className="min-w-0 flex-1 text-2xs leading-4 text-pretty text-fg-subtle">What it lists runs on this server. Only add an index whose owner you trust.</p>
        <Button size="xs" variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button size="xs" variant="primary" onClick={submit}>
          Add index
        </Button>
      </div>
    </div>
  );
}
