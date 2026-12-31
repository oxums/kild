// Small pieces shared by the envlife dialogs: what a deletion removes, the
// typed confirmation (GitHub's type-the-name pattern), and date words.
import { Box, Database, HardDrive, Monitor, Package } from "lucide-react";
import { useState, type ReactNode } from "react";
import { retryable } from "@/api/api";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import type { DeleteItem } from "./api";

const kindIcon: Record<string, typeof Box> = {
  database: Database,
  volume: HardDrive,
  bucket: Package,
  vm: Monitor,
};

/** What goes, data holders first, so the confirmation shows the real cost. */
export function DeleteList({
  items,
  title = "Deleted with it",
}: {
  items: DeleteItem[];
  title?: ReactNode;
}) {
  if (!items.length) return null;
  return (
    <div className="flex flex-col gap-1">
      <div className="text-xs font-medium text-fg-muted">{title}</div>
      <ul className="flex max-h-40 flex-col gap-0.5 overflow-y-auto rounded-md bg-surface-2/60 p-1.5">
        {items.map((it, i) => {
          const Icon = kindIcon[it.kind] ?? Box;
          return (
            <li
              key={it.id ?? it.name}
              className="k-rise flex items-center gap-2 px-1 py-0.5 text-[13px]"
              style={{ animationDelay: `${Math.min(i, 8) * 20}ms` }}
            >
              <Icon
                size={13}
                className={cn(
                  "shrink-0",
                  it.data ? "text-danger" : "text-fg-subtle",
                )}
                aria-hidden
              />
              <span className="truncate text-fg">{it.name}</span>
              {it.data && (
                <span className="ml-auto shrink-0 text-2xs font-medium text-danger">
                  data lost
                </span>
              )}
            </li>
          );
        })}
        <li className="px-1 py-0.5 text-2xs text-fg-subtle">
          …and its revisions, deployments, variables and logs.
        </li>
      </ul>
    </div>
  );
}

/** Why something can't be read, in its place. Asking again is offered where it can help. */
export function Unread({
  error,
  again,
}: {
  error: unknown;
  again: () => Promise<unknown>;
}) {
  return (
    <ProblemCard
      problem={problemOf(error)}
      actions={
        retryable(error) && (
          <Button size="xs" onClick={again}>
            Try again
          </Button>
        )
      }
    />
  );
}

/** Type-the-name confirmation. Returns the typed text through onChange; ok when it matches exactly. */
export function TypeToConfirm({
  name,
  value,
  onChange,
  verb = "delete",
}: {
  name: string;
  value: string;
  onChange: (v: string) => void;
  verb?: string;
}) {
  const ok = value === name;
  return (
    <Field
      label={
        <>
          Type <span className="font-mono text-fg">{name}</span> to {verb}
        </>
      }
      htmlFor="life-confirm"
      hint={ok ? "Confirmed." : " "}
    >
      <Input
        id="life-confirm"
        mono
        value={value}
        spellCheck={false}
        autoComplete="off"
        onChange={(e) => onChange(e.target.value)}
        aria-invalid={(value !== "" && !ok) || undefined}
      />
    </Field>
  );
}

const dtf = new Intl.DateTimeFormat(undefined, {
  weekday: "short",
  month: "short",
  day: "numeric",
  hour: "2-digit",
  minute: "2-digit",
});

/** "Tue, Dec 15, 08:00" in the viewer's zone. */
export const when = (iso?: string) => (iso ? dtf.format(new Date(iso)) : "");

/** "in 3 days", "in 5 h", "in 12 min", "now", "2 days ago". */
export function relative(iso: string, now = Date.now()): string {
  const ms = new Date(iso).getTime() - now;
  const abs = Math.abs(ms);
  const fmt = new Intl.RelativeTimeFormat(undefined, { numeric: "auto" });
  if (abs < 60_000) return "now";
  if (abs < 3_600_000) return fmt.format(Math.round(ms / 60_000), "minute");
  if (abs < 172_800_000) return fmt.format(Math.round(ms / 3_600_000), "hour");
  return fmt.format(Math.round(ms / 86_400_000), "day");
}

/** What a dialog asks about: it stays while the exit animation plays, and each opening starts fresh (its seq is the key). */
export function useDialog<T extends object>() {
  const [open, setOpen] = useState(false);
  const [about, setAbout] = useState<(T & { seq: number }) | null>(null);
  return {
    open,
    about,
    show(x: T) {
      setAbout((o) => ({ ...x, seq: (o?.seq ?? 0) + 1 }));
      setOpen(true);
    },
    close: () => setOpen(false),
  };
}

/** A tinted pill for states. */
export function Pill({
  tone = "neutral",
  children,
}: {
  tone?: "neutral" | "accent" | "warn" | "danger" | "live";
  children: ReactNode;
}) {
  const tones = {
    neutral: "bg-tint/[0.07] text-fg-muted",
    accent: "bg-accent/14 text-accent",
    warn: "bg-warning/15 text-warning",
    danger: "bg-danger/12 text-danger",
    live: "bg-live/14 text-live",
  };
  return (
    <span
      className={cn(
        "inline-flex h-5 shrink-0 items-center rounded-full px-2 text-2xs font-medium tabular-nums",
        tones[tone],
      )}
    >
      {children}
    </span>
  );
}
