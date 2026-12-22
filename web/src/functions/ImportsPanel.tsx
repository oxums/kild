// What it uses (D363): what a component asks its runner for, in plain words, one
// row each; what the runner does not have comes first, with the cause and the
// fix, because it stops a deploy. A row opens to the interfaces behind it.
import { ChevronRight, CircleAlert, CircleSlash, Copy, Plug } from "lucide-react";
import { useState } from "react";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { copy, errorText } from "@/panel/ops";
import { settingNode } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { exportKeys, groupImports, type ImportGroup } from "./compile-logic";
import type { Component } from "./compile-stream";
import { Exports } from "./Exports";

export interface Uses {
  component?: Component;
  /** Which component it is about: "last compile", "what runs now". */
  of?: string;
  isPending?: boolean;
  error?: unknown;
  refetch?(): unknown;
}

/** chips: also what it answers, where the Code tab's header does not say it. card: with its own frame. */
export function ImportsPanel({ uses, empty, chips, card }: { uses: Uses; /** Said when nothing is known yet. */ empty: string; chips?: boolean; card?: boolean }) {
  const { component: c, error } = uses;
  const groups = c ? groupImports(c) : [];
  const missing = groups.filter((g) => g.state === "missing");
  const [picked, setPicked] = useState<boolean>();
  const open = !!c && (picked ?? missing.length > 0); // what stops a deploy is open by itself
  const unused = c?.exports.filter((e) => e.state === "unused") ?? [];
  const summary = missing.length
    ? `This runner doesn't have: ${missing.map((g) => g.label).join(", ")}`
    : groups.filter((g) => g.state === "ok").map((g) => g.label).join(", ") || "Nothing from outside";
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Close" : "Show everything", icon: Plug, disabled: !c && "Nothing is known yet", onSelect: () => setPicked(!open) },
    { kind: "item", label: "Copy the interfaces", icon: Copy, disabled: !c?.imports.length && "It uses none", onSelect: () => void copy(c!.imports.map((i) => i.name).join("\n"), "interfaces") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu repeats what the rows do
    <section aria-label="What it uses" onContextMenu={menu} className={card ? "overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" : "border-t border-line"}>
      <div className="flex h-9 items-center gap-2 pr-3">
        <button type="button" disabled={!c} aria-expanded={open} onClick={() => setPicked(!open)} className="k-ring flex h-full min-w-0 flex-1 items-center gap-2 rounded-md pl-3 text-left text-xs outline-none">
          <span className="shrink-0 font-medium text-fg">What it uses</span>
          <ChevronRight size={12} aria-hidden className={cn("shrink-0 text-fg-subtle transition-transform duration-[calc(200ms*var(--k-dur,1))]", open && "rotate-90", !c && "opacity-0")} />
          {c ? (
            <span className={cn("min-w-0 truncate", missing.length ? "text-danger" : "text-fg-subtle")}>{summary}</span>
          ) : uses.isPending ? (
            <Skeleton className="h-3 w-40 rounded-full" />
          ) : (
            <span className="min-w-0 truncate text-fg-subtle" title={error ? errorText(error) : undefined}>
              {error ? `Couldn't read it: ${errorText(error)}` : empty}
            </span>
          )}
        </button>
        {!c && !!error && uses.refetch && (
          <Button size="xs" onClick={() => void uses.refetch?.()}>
            Try again
          </Button>
        )}
        {chips && c && <Exports exports={exportKeys(c)} />}
      </div>
      <Reveal show={open}>
        <div className="px-1 pb-1.5">
          <ul>
            {groups.map((g) => (
              <Row key={`${g.state} ${g.label}`} g={g} />
            ))}
          </ul>
          {!groups.length && <p className="px-2 py-1 text-xs text-fg-subtle">It asks its runner for nothing: no requests, no clock, no files.</p>}
          {unused.length > 0 && <p className="px-2 pt-1 text-2xs text-pretty text-fg-subtle">It also offers {unused.map((e) => e.label || e.name).join(", ")}. Nothing here calls that.</p>}
          {uses.of && <p className="px-2 pt-1 text-2xs text-fg-subtle">Read from {uses.of}.</p>}
        </div>
      </Reveal>
    </section>
  );
}

function Row({ g }: { g: ImportGroup }) {
  const [open, setOpen] = useState(false);
  const bad = g.state === "missing";
  const why = [...g.causes, ...g.fixes];
  return (
    <li className={cn("rounded-sm", bad && "mb-1 bg-danger/[0.07]")}>
      <button type="button" aria-expanded={open} onClick={() => setOpen((o) => !o)} title={g.names.join("\n")} className="k-ring flex min-h-7 w-full items-center gap-2 rounded-sm px-2 py-1 text-left text-xs outline-none transition-colors hover:bg-tint/[0.04]">
        {bad ? <CircleAlert size={13} aria-label="The runner doesn't have it" className="shrink-0 text-danger" /> : g.state === "denied" ? <CircleSlash size={13} aria-label="Always refused" className="shrink-0 text-fg-faint" /> : <Plug size={13} aria-hidden className="shrink-0 text-fg-subtle" />}
        <span className={cn("shrink-0", bad ? "text-danger" : g.state === "denied" ? "text-fg-subtle" : "text-fg")}>{g.label}</span>
        <span className="min-w-0 flex-1 truncate text-fg-subtle">{g.details.join(", ") || (g.state === "denied" ? "always answered with: not allowed" : "")}</span>
        <ChevronRight size={12} aria-hidden className={cn("shrink-0 text-fg-faint transition-transform duration-150", open && "rotate-90")} />
      </button>
      {/* What stops a deploy is said without a click. */}
      {bad && why.length > 0 && <p className="px-2 pb-1.5 pl-[29px] text-xs text-pretty text-fg-muted select-text">{settingNode(why.join(" "))}</p>}
      <Reveal show={open}>
        <div className="flex flex-col gap-1 pr-2 pb-1.5 pl-[29px] text-2xs text-fg-subtle select-text">
          {!bad && why.length > 0 && <p className="text-pretty text-fg-muted">{settingNode(why.join(" "))}</p>}
          {g.names.map((n) => (
            <code key={n} className="font-mono break-all">
              {n}
            </code>
          ))}
        </div>
      </Reveal>
    </li>
  );
}
