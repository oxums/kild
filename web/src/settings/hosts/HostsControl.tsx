// The control of a list of hosts (widget "hosts", coding.egress.allow): a button
// with how many there are, which opens the list. One field finds and adds (as in
// Apple's Mail and Contacts pickers: what is not there yet is one Enter away); below
// it the known hosts by language with a switch each, and what was added by hand.
import { Ban, Check, ChevronRight, Copy, Globe, Plus, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { Reveal, SchemaIcon } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import type { SettingDef } from "@/settings/types";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import { Switch } from "@/ui/switch";
import { allowedBy, GROUPS, isShared, ownOf, readHosts, withGroup, type HostGroup } from "./hosts";

export function HostsControl({ def, value, onChange, id }: { def: SettingDef; value: unknown; onChange(v: string[], o?: { debounce?: boolean }): void; id: string }) {
  const [open, setOpen] = useState(false);
  const list = Array.isArray(value) ? value.map(String) : [];
  return (
    <>
      <Button id={id} size="sm" icon={Globe} aria-haspopup="dialog" className="min-w-26 tabular" onClick={() => setOpen(true)}>
        {list.length === 1 ? "1 host" : `${list.length} hosts`}
      </Button>
      <Dialog open={open} onOpenChange={setOpen} title={def.title} description="The repository's own host always works.">
        <Hosts list={list} save={(l) => onChange(l, { debounce: true })} />
      </Dialog>
    </>
  );
}

function Hosts({ list, save }: { list: string[]; save(l: string[]): void }) {
  const [text, setText] = useState("");
  const [tried, setTried] = useState(false);
  const [added, setAdded] = useState("");
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set());
  const field = useRef<HTMLInputElement>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const spring = useSpring("snappy");

  const { hosts, bad } = readHosts(text);
  const fresh = hosts.filter((h) => !allowedBy(list, h));
  const q = text.trim().toLowerCase();
  const find = hosts.length === 1 && !bad ? hosts[0]! : q;
  const own = ownOf(list).filter((h) => h.includes(find));
  // By a group's name all of it, else the hosts that match.
  const groups = GROUPS.map((g) => ({ g, hosts: !q || g.name.toLowerCase().includes(q) ? g.hosts : g.hosts.filter((h) => h.includes(find)) })).filter((x) => x.hosts.length);

  const note =
    tried && bad
      ? { tone: "text-danger", text: `"${bad}" is not a host. Write a name (repo.example.com), everything below one (*.example.com) or an address (203.0.113.0/24).` }
      : fresh.some(isShared)
        ? { tone: "text-warning", text: `Anybody can open storage at ${fresh.find(isShared)}, so code could leave there. Better add only your own address.` }
        : hosts.length && !bad && !fresh.length
          ? { tone: "text-fg-subtle", text: allowedBy(list, hosts[0]!) === hosts[0] ? "Already on the list." : `Already allowed by ${allowedBy(list, hosts[0]!)}.` }
          : !text && added
            ? { tone: "text-live", text: `${added} added.` }
            : { tone: "text-fg-subtle", text: "Links work too, and several at once." };

  const add = () => {
    setTried(true);
    if (bad || !fresh.length) return;
    save([...list, ...fresh]);
    setAdded(fresh.length === 1 ? fresh[0]! : `${fresh.length} hosts`);
    setText("");
    setTried(false);
    scroller.current?.scrollTo({ top: 0 });
  };
  const drop = (h: string) => {
    save(list.filter((x) => x !== h));
    setAdded("");
    field.current?.focus();
  };
  const toggle = (h: string, on: boolean) => save(on ? [...list, h] : list.filter((x) => x !== h));

  return (
    <div className="flex flex-col">
      <form
        className="flex gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          add();
        }}
      >
        <Input
          ref={field}
          mono
          autoFocus
          spellCheck={false}
          autoComplete="off"
          autoCapitalize="off"
          aria-label="Find or add a host"
          aria-describedby="hosts-note"
          aria-invalid={(tried && !!bad) || undefined}
          placeholder="Find or add: repo.example.com"
          value={text}
          onChange={(e) => {
            setText(e.target.value);
            setTried(false);
          }}
          // A one-line field joins pasted lines into one word.
          onPaste={(e) => {
            const t = e.clipboardData.getData("text");
            if (!/[\r\n]/.test(t)) return;
            e.preventDefault();
            setText(`${text} ${t}`.replace(/\s+/g, " ").trim());
          }}
        />
        <Button type="submit" icon={Plus} variant="primary" disabled={!text.trim() || (!bad && !fresh.length)}>
          Add
        </Button>
      </form>
      <p id="hosts-note" aria-live="polite" className={cn("mt-1.5 h-8 text-2xs leading-4 text-pretty transition-colors duration-150", note.tone)}>
        {note.text}
      </p>
      <div ref={scroller} className="h-[min(440px,46vh)] overflow-y-auto overscroll-contain rounded-md bg-surface-2/50 shadow-[0_0_0_1px_var(--color-line)]">
        <ul aria-label="Added by you">
          <AnimatePresence initial={false}>
            {own.map((h) => (
              <motion.li key={h} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <OwnRow host={h} onRemove={() => drop(h)} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
        {groups.map(({ g, hosts: shown }) => (
          <Group
            key={g.name}
            g={g}
            shown={shown}
            list={list}
            open={!!q || opened.has(g.name)}
            onOpen={() => setOpened((s) => new Set(s.has(g.name) ? [...s].filter((n) => n !== g.name) : [...s, g.name]))}
            onAll={(on) => save(withGroup(list, g, on))}
            onHost={toggle}
          />
        ))}
        {!groups.length && !own.length && <p className="grid h-full place-items-center px-6 text-center text-xs text-fg-subtle">{fresh.length && !bad ? "Not on the list yet. Press Enter to add it." : "Nothing here has that in its name."}</p>}
      </div>
    </div>
  );
}

function OwnRow({ host, onRemove }: { host: string; onRemove(): void }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy", icon: Copy, onSelect: () => void copy(host, "the host") },
    { kind: "separator" },
    { kind: "item", label: "Remove", icon: Trash2, danger: true, onSelect: onRemove },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; removing is a button too
    <div onContextMenu={menu} className="flex h-10 items-center gap-2.5 border-b border-line pr-2 pl-3">
      <Globe size={15} aria-hidden className="ml-[23px] shrink-0 text-fg-subtle" />
      <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={host}>
        {host}
      </span>
      <IconButton label={`Remove ${host}`} size="icon-sm" icon={X} onClick={onRemove} />
    </div>
  );
}

function Group({ g, shown, list, open, onOpen, onAll, onHost }: { g: HostGroup; shown: string[]; list: string[]; open: boolean; onOpen(): void; onAll(on: boolean): void; onHost(h: string, on: boolean): void }) {
  const on = g.hosts.filter((h) => allowedBy(list, h)).length;
  const all = on === g.hosts.length;
  const menu = useContextMenu(() => [
    { kind: "item", label: "Allow all", icon: Check, disabled: all && "All of them are allowed", onSelect: () => onAll(true) },
    { kind: "item", label: "Allow none", icon: Ban, disabled: !on && "None of them is allowed", onSelect: () => onAll(false) },
    { kind: "separator" },
    { kind: "item", label: "Copy hosts", icon: Copy, onSelect: () => void copy(g.hosts.join("\n"), "the hosts") },
  ]);
  return (
    <section aria-label={g.name} className="border-b border-line last:border-b-0">
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; the switch does the same */}
      <div onContextMenu={menu} className="flex h-10 items-center gap-3 pr-3 transition-colors duration-150 hover:bg-tint/[0.03]">
        <button type="button" aria-expanded={open} onClick={onOpen} className="flex h-full min-w-0 flex-1 items-center gap-2.5 pl-3 text-left outline-none k-ring">
          <ChevronRight size={13} aria-hidden className={cn("shrink-0 text-fg-subtle transition-[rotate] duration-[calc(240ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)]", open && "rotate-90")} />
          <SchemaIcon name={g.icon} size={15} className="shrink-0" />
          <span className="min-w-0 flex-1 truncate text-[13px] text-fg">{g.name}</span>
          <span className={cn("shrink-0 text-2xs tabular text-fg-subtle transition-opacity duration-150", (all || !on) && "opacity-0")}>
            {on} of {g.hosts.length}
          </span>
        </button>
        <Switch aria-label={`Allow ${g.name}`} checked={all} onCheckedChange={onAll} />
      </div>
      <Reveal show={open}>
        <ul className="pb-1.5">
          {shown.map((h) => (
            <Host key={h} host={h} by={allowedBy(list, h)} onChange={(v) => onHost(h, v)} />
          ))}
        </ul>
      </Reveal>
    </section>
  );
}

function Host({ host, by, onChange }: { host: string; by?: string; onChange(on: boolean): void }) {
  const through = by !== undefined && by !== host;
  const menu = useContextMenu(() => [
    { kind: "item", label: by ? "Don't allow" : "Allow", icon: by ? Ban : Check, disabled: through && `Allowed by ${by}`, onSelect: () => onChange(!by) },
    { kind: "item", label: "Copy", icon: Copy, onSelect: () => void copy(host, "the host") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; the switch does the same
    <li onContextMenu={menu} className="flex h-7 items-center gap-3 pr-3 pl-[51px] transition-colors duration-150 hover:bg-tint/[0.03]">
      <span className={cn("min-w-0 flex-1 truncate font-mono text-xs transition-colors duration-150", by ? "text-fg-muted" : "text-fg-subtle")} title={through ? `Allowed by ${by}` : host}>
        {host}
      </span>
      <Switch aria-label={`Allow ${host}`} checked={!!by} disabled={through} onCheckedChange={onChange} />
    </li>
  );
}
