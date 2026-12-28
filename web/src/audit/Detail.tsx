// The entry sheet: who, from where, on what, the before/after diff (sorted,
// pretty JSON through the shared diff renderer), metadata and the hash link.
// ↑/↓ step to the newer/older entry without closing.
import { ArrowDown, ArrowUp, Braces, ExternalLink, Filter, Link2 } from "lucide-react";
import { lazy, Suspense, useEffect, type ComponentType, type ReactNode } from "react";
import { copy } from "@/panel/ops";
import type { DiffViewProps } from "@/screens/DiffView";
import { lineDiff } from "@/screens/diff";
import { cn } from "@/lib/cn";
import { CodeBlock } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Kbd } from "@/ui/kbd";
import { Sheet } from "@/ui/dialog";
import { Tip } from "@/ui/tooltip";
import { changedKeys, fullTime, prettyJson, targetLink, type AuditEntry, type TargetLink } from "./logic";
import { ActionPill, actorLabel, Avatar } from "./parts";

const DiffView = lazy<ComponentType<DiffViewProps>>(() => import("@/screens/DiffView").catch(() => ({ default: () => null })));

export interface DetailProps {
  entry: AuditEntry | undefined;
  /** An entry id from the URL that isn't in the loaded pages. */
  missingId?: string;
  open: boolean;
  onClose(): void;
  onStep(dir: 1 | -1): void;
  canStep: { newer: boolean; older: boolean };
  names: { workspace(id: string): string | undefined; project(id: string): string | undefined };
  onFilterActor(e: AuditEntry): void;
  onOpenTarget(l: TargetLink): void;
}

export function Detail({ entry: e, missingId, open, onClose, onStep, canStep, names, onFilterActor, onOpenTarget }: DetailProps) {
  useEffect(() => {
    if (!open) return;
    const key = (ev: KeyboardEvent) => {
      if (ev.target instanceof HTMLElement && ev.target.closest("input, textarea, [contenteditable]")) return;
      const d = ev.key === "ArrowDown" || ev.key === "j" ? 1 : ev.key === "ArrowUp" || ev.key === "k" ? -1 : 0;
      if (!d) return;
      ev.preventDefault();
      onStep(d);
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [open, onStep]);

  const link = e && targetLink(e);
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={e ? <ActionPill action={e.action} className="h-6 text-xs" /> : "Entry not loaded"}
      description={e ? <span className="tabular">{fullTime(e.time)} · #{e.seq}</span> : undefined}
      footer={
        e && (
          <>
            <Tip content="Newer" shortcut={["↑"]}>
              <Button size="sm" variant="ghost" icon={ArrowUp} disabled={!canStep.newer} onClick={() => onStep(-1)} aria-label="Newer entry" />
            </Tip>
            <Tip content="Older" shortcut={["↓"]}>
              <Button size="sm" variant="ghost" icon={ArrowDown} disabled={!canStep.older} onClick={() => onStep(1)} aria-label="Older entry" />
            </Tip>
            <span className="flex-1" />
            <Button size="sm" icon={Link2} onClick={() => copy(location.href, "link to this entry")}>
              Copy link
            </Button>
            <Button size="sm" icon={Braces} onClick={() => copy(JSON.stringify(e, null, 2), "entry as JSON")}>
              Copy JSON
            </Button>
          </>
        )
      }
    >
      {!e ? (
        <p className="text-fg-muted">
          Entry <code className="font-mono text-fg">{missingId}</code> isn't in the loaded part of the log. It may be outside the current filters or older than the pages loaded so far. Clear the filters, or scroll down to load older entries, then open it again.
        </p>
      ) : (
        <div className="flex flex-col gap-5">
          <dl className="grid grid-cols-[92px_minmax(0,1fr)] gap-x-3 gap-y-2.5">
            <Row label="Actor">
              <span className="flex min-w-0 items-center gap-2">
                <Avatar e={e} />
                <span className="truncate text-fg">{actorLabel(e)}</span>
                <span className="shrink-0 text-2xs text-fg-subtle">{e.actorKind === "token" ? `via token ${e.tokenId ?? ""}` : e.actorKind === "main" ? `through the main instance${e.tokenId ? `, token ${e.tokenId}` : ""}` : e.actorKind}</span>
                {e.actorId && (
                  <Tip content="Show only this actor's entries">
                    <button type="button" onClick={() => onFilterActor(e)} aria-label="Filter by this actor" className="k-ring ml-auto grid size-6 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90">
                      <Filter size={12} />
                    </button>
                  </Tip>
                )}
              </span>
            </Row>
            {(e.ip || e.userAgent) && (
              <Row label="From">
                <span className="font-mono text-xs text-fg-muted">{e.ip}</span>
                {e.userAgent && <span className="block truncate text-2xs text-fg-subtle" title={e.userAgent}>{e.userAgent}</span>}
              </Row>
            )}
            {(e.targetKind || e.targetId) && (
              <Row label="Target">
                <span className="flex min-w-0 items-center gap-2">
                  <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 text-fg-muted">{e.targetKind}</span>
                  <span className="truncate text-fg">{e.targetName || e.targetId}</span>
                  {link && (
                    <Button size="xs" variant="ghost" iconRight={ExternalLink} className="ml-auto" onClick={() => onOpenTarget(link)}>
                      Open
                    </Button>
                  )}
                </span>
                {e.targetName && e.targetId && <span className="block font-mono text-2xs text-fg-subtle">{e.targetId}</span>}
              </Row>
            )}
            {(e.workspaceId || e.projectId) && (
              <Row label="Where">
                <span className="text-fg-muted">
                  {[e.workspaceId && (names.workspace(e.workspaceId) ?? e.workspaceId), e.projectId && (names.project(e.projectId) ?? e.projectId)].filter(Boolean).join(" › ")}
                </span>
              </Row>
            )}
            <Row label="Entry">
              <button type="button" className="k-ring rounded-[4px] font-mono text-xs text-fg-muted outline-none hover:text-fg" onClick={() => copy(e.id, "entry id")}>
                {e.id}
              </button>
            </Row>
          </dl>

          {(e.before != null || e.after != null) && (
            <Section title="Changes" extra={<ChangedKeys e={e} />}>
              <Changes e={e} />
            </Section>
          )}
          {e.meta != null && (
            <Section title="Details">
              <CodeBlock code={prettyJson(e.meta) ?? ""} what="details" maxHeight={240} />
            </Section>
          )}
          <Section title="Integrity">
            <p className="mb-1.5 text-2xs text-pretty text-fg-subtle">Each entry stores the SHA-256 of its content and of the entry before it, so an edit or deletion outside Kild breaks the chain. Verify integrity checks every link.</p>
            <dl className="grid grid-cols-[92px_minmax(0,1fr)] gap-x-3 gap-y-1 font-mono text-[11px]">
              <dt className="text-fg-subtle">hash</dt>
              <dd className="truncate text-fg-muted select-all" title={e.hash}>{e.hash}</dd>
              <dt className="text-fg-subtle">previous</dt>
              <dd className="truncate text-fg-muted select-all" title={e.prevHash}>{e.prevHash || "(first kept entry)"}</dd>
            </dl>
          </Section>
          <p className="text-2xs text-fg-faint">
            <Kbd keys={["↑"]} /> <Kbd keys={["↓"]} /> newer / older · <Kbd keys={["esc"]} /> close
          </p>
        </div>
      )}
    </Sheet>
  );
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="pt-0.5 text-xs text-fg-subtle">{label}</dt>
      <dd className="min-w-0 text-[13px]">{children}</dd>
    </>
  );
}

function Section({ title, extra, children }: { title: string; extra?: ReactNode; children: ReactNode }) {
  return (
    <section>
      <header className="mb-2 flex items-center gap-2">
        <h3 className="text-xs font-medium text-fg">{title}</h3>
        {extra}
      </header>
      {children}
    </section>
  );
}

function ChangedKeys({ e }: { e: AuditEntry }) {
  const keys = changedKeys(e.before, e.after);
  if (!keys.length) return null;
  return (
    <span className="flex min-w-0 flex-wrap gap-1">
      {keys.map((k) => (
        <span key={k} className="rounded-full bg-accent/12 px-1.5 font-mono text-[10px] leading-4 text-accent">
          {k}
        </span>
      ))}
    </span>
  );
}

function Changes({ e }: { e: AuditEntry }) {
  const before = prettyJson(e.before);
  const after = prettyJson(e.after);
  return (
    <div className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
      <Suspense fallback={<PlainDiff before={before} after={after} />}>
        <DiffView before={before} after={after} name={`audit-${e.id}.json`} onReady={() => {}} />
      </Suspense>
    </div>
  );
}

/** The same lines without highlighting, while the diff library loads (reserves the height). */
function PlainDiff({ before, after }: { before: string | null; after: string | null }) {
  return (
    <pre className="overflow-auto bg-surface px-3 py-2 font-mono text-[11.5px] leading-[1.6]">
      {lineDiff(before, after).map((l, i) => (
        <div key={i} className={cn(l.type === "added" && "bg-live/10 text-live", l.type === "removed" && "bg-danger/10 text-danger", l.type === "context" && "text-fg-muted")}>
          {l.type === "added" ? "+ " : l.type === "removed" ? "- " : "  "}
          {l.text}
        </div>
      ))}
    </pre>
  );
}
