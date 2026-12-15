// Small pieces shared by the environment dialogs: the copy notes, a diff row
// with its checkbox, and the house checkbox.
import { Check, Database, GitBranch, Globe, KeyRound, Link2Off, Lock, Network, type LucideIcon } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { SettingText } from "@/settings/SettingLink";
import type { CopyNote, NoteKind, ResourceDiff } from "./api";

const noteIcon: Record<NoteKind, LucideIcon> = {
  sealed_variable: Lock,
  secret_variable: KeyRound,
  reference_dropped: Link2Off,
  custom_domain: Globe,
  tcp_proxy: Network,
  domain_renamed: Globe,
  starts_empty: Database,
  branch_kept: GitBranch,
  database_branched: Database,
  branch_failed: Database,
};

/** Things to set by hand: sealed values and custom domains first, informational ones last. */
const weight: Record<NoteKind, number> = { sealed_variable: 0, secret_variable: 0, reference_dropped: 1, custom_domain: 2, tcp_proxy: 2, starts_empty: 3, domain_renamed: 4, branch_kept: 4, database_branched: 4, branch_failed: 1 };

export function NotesList({ notes, empty }: { notes: CopyNote[]; empty?: ReactNode }) {
  if (!notes.length) return empty ? <p className="text-fg-muted">{empty}</p> : null;
  const sorted = [...notes].sort((a, b) => weight[a.kind] - weight[b.kind] || (a.resource ?? "").localeCompare(b.resource ?? ""));
  return (
    <ul className="flex flex-col gap-1">
      {sorted.map((n, i) => {
        const Icon = noteIcon[n.kind] ?? Lock;
        const todo = weight[n.kind] <= 2;
        return (
          <li
            key={`${n.resourceId}-${n.kind}-${n.key}-${i}`}
            className="k-rise flex items-start gap-2.5 rounded-md bg-surface-2/60 px-2.5 py-2"
            style={{ animationDelay: `${Math.min(i, 8) * 24}ms` }}
          >
            <Icon size={14} className={cn("mt-px shrink-0", todo ? "text-warning" : "text-fg-subtle")} aria-hidden />
            <div className="min-w-0 text-[13px]">
              {n.resource && <span className="mr-1 font-medium text-fg">{n.resource}</span>}
              <span className="text-pretty text-fg-muted">{n.detail}</span>
            </div>
          </li>
        );
      })}
    </ul>
  );
}

export function Checkbox({ checked, onChange, label, disabled }: { checked: boolean; onChange: (v: boolean) => void; label?: string; disabled?: boolean }) {
  return (
    <>
      <input type="checkbox" className="peer sr-only" aria-label={label} checked={checked} disabled={disabled} onChange={(e) => onChange(e.target.checked)} />
      <span
        aria-hidden
        className={cn(
          "grid size-4 shrink-0 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-[background-color,scale] duration-150 ease-out peer-focus-visible:ring-2 peer-focus-visible:ring-accent/70 peer-active:scale-90",
          checked && "bg-accent shadow-none",
          disabled && "opacity-50",
        )}
      >
        <Check size={11} strokeWidth={3} className={cn("text-on-accent transition-[opacity,scale] duration-150", checked ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
      </span>
    </>
  );
}

const changeTone = { added: "text-live", removed: "text-danger", changed: "text-accent" } as const;
const changeWord = { added: "Added", removed: "Removed", changed: "Changed" } as const;

/** "/config/domains/0/host" → "config › domains › host" */
export const fieldLabel = (path: string) =>
  path
    .split("/")
    .filter((s) => s && !/^\d+$/.test(s))
    .join(" › ");

export function DiffRow({ d, checked, onChange }: { d: ResourceDiff; checked?: boolean; onChange?: (v: boolean) => void }) {
  const fields = [...new Set((d.fields ?? []).map((f) => fieldLabel(f.path)).filter(Boolean))];
  return (
    <label className={cn("flex min-h-9 items-start gap-2.5 rounded-sm px-2 py-1.5 text-[13px]", onChange && "cursor-default hover:bg-surface-2")}>
      {onChange && (
        <span className="mt-0.5 flex">
          <Checkbox checked={!!checked} onChange={onChange} label={`Include ${d.name}`} />
        </span>
      )}
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <span className={cn("truncate", onChange && !checked ? "text-fg-subtle" : "text-fg")}>{d.name}</span>
          <span className={cn("text-2xs font-medium", changeTone[d.change])}>{changeWord[d.change]}</span>
        </div>
        {fields.length > 0 && <div className="truncate font-mono text-2xs text-fg-subtle">{fields.slice(0, 6).join(", ") + (fields.length > 6 ? ` +${fields.length - 6}` : "")}</div>}
      </div>
    </label>
  );
}

/** A server error in full (what happened, why, how to fix), under the form that caused it. */
export function ErrorNote({ text }: { text: string | null }) {
  if (!text) return null;
  return (
    <p role="alert" className="k-rise rounded-md bg-danger/10 px-2.5 py-2 text-[13px] text-pretty text-danger">
      <SettingText text={text} />
    </p>
  );
}
