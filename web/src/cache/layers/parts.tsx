// Pieces the layer tabs share.
import { Pin, PinOff, Trash2 } from "lucide-react";
import { Fragment, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { ago, bytes, duration } from "@/lib/format";
import { CopyButton } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import { imageUse } from "../logic";
import { removeImage } from "../ops";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { goesText, hoursText, KIND_COLOR, KIND_LABEL, KINDS, lastBuild, parseSizes, parseTimes, usersText } from "./logic";
import { noPin } from "./menus";
import * as ops from "./ops";
import { useLayer } from "./queries";
import type { NodeImage, NodeImages } from "../types";
import type { Layer, LayerMap, ShownKind } from "./types";
import "./layers.css";

export const kindVar = (k: ShownKind | undefined) => ({ "--kc": k ? KIND_COLOR[k] : "var(--color-fg-subtle)" }) as CSSProperties;

export const Dot = ({ kind }: { kind: ShownKind }) => <span aria-hidden className="size-2 shrink-0 rounded-[3px]" style={{ background: KIND_COLOR[kind] }} />;

export const card = "rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";

/** An element's size, and whether it is changing right now. */
export function useBox() {
  const ref = useRef<HTMLDivElement>(null);
  const [box, setBox] = useState({ w: 0, h: 0, still: true });
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    let t: ReturnType<typeof setTimeout>;
    const read = () => {
      setBox((b) => (b.w === el.clientWidth && b.h === el.clientHeight ? b : { w: el.clientWidth, h: el.clientHeight, still: true }));
      clearTimeout(t);
      t = setTimeout(() => setBox((b) => (b.still ? { ...b, still: false } : b)), 120);
    };
    read();
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => {
      ro.disconnect();
      clearTimeout(t);
    };
  }, []);
  return { ref, ...box };
}

export const useKeepTimes = () => parseTimes(useSetting("ui.cache.keep_times"));
export const useKeepSizes = () => parseSizes(useSetting("ui.cache.keep_sizes"));

export function Failed({ error, retry }: { error: unknown; retry(): void }) {
  return <ProblemCard className="mx-auto mt-8 max-w-lg" problem={problemOf(error)} actions={<Button size="sm" onClick={retry}>Try again</Button>} />;
}

/** All there is, by kind, in what there may be. Hovering or choosing a kind lights it up everywhere. */
export function UsageBar({ m, kind }: { m: LayerMap | undefined; kind: ShownKind | null }) {
  const full = Math.max(m?.limitBytes ?? 0, m?.bytes ?? 0) || 1;
  const over = !!m?.limitBytes && m.bytes > m.limitBytes;
  const segs = (m?.kinds ?? []).map((k, i, all) => ({ ...k, left: (all.slice(0, i).reduce((n, x) => n + x.bytes, 0) / full) * 100, width: (k.bytes / full) * 100 }));
  return (
    <div className="flex h-8 shrink-0 items-center gap-3">
      <span className="min-w-20 font-mono text-xl text-fg tabular">{m ? bytes(m.bytes, 1) : <Skeleton className="h-6 w-20" />}</span>
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a bar of coloured parts read as one picture */}
      <span className="relative h-2.5 flex-1 overflow-hidden rounded-full bg-tint/[0.07]" role="img" aria-label={m ? `${bytes(m.bytes, 1)}${m.limitBytes ? ` of ${bytes(m.limitBytes)}` : ""}: ${m.kinds.map((k) => `${KIND_LABEL[k.kind]} ${bytes(k.bytes)}`).join(", ")}` : "Loading"}>
        {segs.map((k) => (
          <span key={k.kind} className="k-seg absolute inset-y-0 border-r-2 border-bg" style={{ left: `${k.left}%`, width: `${k.width}%`, background: KIND_COLOR[k.kind], opacity: kind && kind !== k.kind ? 0.25 : 1 }} />
        ))}
        {over && <span className="k-seg absolute inset-y-0 w-0.5 bg-fg" style={{ left: `${(m.limitBytes / full) * 100}%` }} />}
      </span>
      <span className={cn("min-w-16 text-right font-mono text-xs tabular", over ? "text-warning" : "text-fg-subtle")} title={over ? "Over its limit. The next clean-up brings it down" : undefined}>{m && (m.limitBytes ? `of ${bytes(m.limitBytes)}` : "no limit")}</span>
    </div>
  );
}

export function Legend({ m, images, kind, onKind, children }: { m: LayerMap | undefined; images?: NodeImages | "wait"; kind: ShownKind | null; onKind(k: ShownKind | null): void; children?: ReactNode }) {
  const kinds: ShownKind[] = [...KINDS, ...(m?.kinds.some((k) => k.kind === "own") ? ["own" as const] : []), ...(images ? ["image" as const] : [])];
  return (
    <div className="flex min-h-7 shrink-0 flex-wrap items-center gap-x-1 gap-y-0.5 text-xs text-fg-muted">
      {kinds.map((k) => (
        <button key={k} type="button" aria-pressed={kind === k} onClick={() => onKind(kind === k ? null : k)} className={cn("flex h-7 items-center gap-1.5 rounded-full px-2 transition-[background-color,opacity] duration-[calc(160ms*var(--k-dur,1))] outline-none hover:bg-tint/[0.06] k-ring", kind === k && "bg-tint/[0.08] text-fg", kind && kind !== k && "opacity-55")}>
          <Dot kind={k} />
          {KIND_LABEL[k]}
          <span className="min-w-[5ch] font-mono text-2xs text-fg-subtle tabular">{k === "image" ? (typeof images === "object" ? bytes(images.totalBytes) : "") : m ? bytes(m.kinds.find((x) => x.kind === k)?.bytes ?? 0) : ""}</span>
        </button>
      ))}
      <span className="ml-auto flex items-center gap-1">{children}</span>
    </div>
  );
}

const Fact = ({ name, children, tone }: { name: string; children: ReactNode; tone?: string }) => (
  <>
    <dt className="text-fg-subtle">{name}</dt>
    <dd className={cn("min-w-0 text-fg", tone)}>{children}</dd>
  </>
);

/** One layer: what it is, whose, what it is worth and what it stands on. */
export function LayerPanel({ l, total, project, readOnly, onOpen }: { l: Layer; total: number; project: string; readOnly: boolean; onOpen(l: Layer): void }) {
  const q = useLayer(l.cache, l.id);
  const d = q.data;
  const build = lastBuild(l);
  const wait = <Skeleton className="my-0.5 h-3.5 w-28" />;
  const unpinnable = noPin(l, readOnly);
  const why = q.isError ? problemOf(q.error).why || problemOf(q.error).what : d?.whyNot;
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="min-h-0 flex-1 overflow-y-auto p-4 text-xs">
        <div className="mb-3 flex h-5 items-center gap-2 text-fg-muted">
          <Dot kind={l.kind} />
          {KIND_LABEL[l.kind]}
          <span className="flex-1" />
          {l.never && (
            <span className="flex items-center gap-1 rounded-full bg-accent/14 px-1.5 text-2xs leading-4 font-medium text-accent">
              <Pin size={10} /> {l.pinned ? "Pinned" : "Kept"}
            </span>
          )}
        </div>
        <div className="group relative mb-3 rounded-md bg-canvas p-2.5 pr-8 shadow-[0_0_0_1px_var(--color-line)]">
          <code className="line-clamp-4 font-mono text-xs leading-4.5 wrap-anywhere text-fg" title={l.command}>
            {/* Breaks after / , = and not inside a name. <wbr> is not copied with the text. */}
            {l.command.split(/(?<=[/,=])/).map((s, i) => (
              // oxlint-disable-next-line react/no-array-index-key -- a part is its place
              <Fragment key={i}>{s}<wbr /></Fragment>
            ))}
          </code>
          <span className="absolute top-1 right-1">
            <CopyButton text={l.command} what="command" />
          </span>
        </div>
        <p className="mb-3 flex items-baseline gap-1.5">
          <span className="font-display text-2xl text-fg tabular">{bytes(l.bytes, 1)}</span>
          <span className="text-fg-subtle">{total > 0 ? `${((l.bytes / total) * 100).toFixed(1)}% of ${project ? "this project" : "everything"}` : ""}</span>
        </p>
        <dl className="grid grid-cols-[76px_1fr] gap-y-2 leading-4.5">
          <Fact name="Used by">{usersText(l)}</Fact>
          <Fact name="Last used">{l.busy ? "Right now" : ago(l.usedAt)}</Fact>
          <Fact name="Reused" tone={d && d.builds > 0 && d.reused / d.builds >= 0.6 ? "text-live" : undefined}>{d ? (d.builds ? `${d.reused} of the last ${d.builds} builds` : "Not known yet") : q.isError ? "Not known" : wait}</Fact>
          <Fact name="Saves">{d ? (d.savesMs ? `About ${duration(d.savesMs)} per build` : "Not known yet") : q.isError ? "Not known" : wait}</Fact>
          <Fact name="Goes away">
            {readOnly ? "Not decided here" : goesText(l)}
            <span className="block min-h-4 text-2xs text-fg-subtle">{d?.rule}</span>
          </Fact>
        </dl>
        <div className="mt-3 border-t border-line pt-3">
          <h3 className="mb-2 text-fg-subtle">Built on top of</h3>
          <div className="flex flex-col gap-1">
            {!d && !q.isError && [0, 1].map((i) => <Skeleton key={i} className="h-7 rounded-sm" />)}
            {d && !d.below.length && <p className="text-fg-subtle">Nothing: it starts here.</p>}
            {d?.below.map((b) => (
              <button key={b.id} type="button" onClick={() => onOpen(b)} className="flex h-7 items-center gap-2 rounded-sm bg-tint/[0.04] px-2 text-left text-fg transition-colors outline-none hover:bg-tint/[0.08] k-ring">
                <Dot kind={b.kind} />
                <Truncated className="min-w-0 flex-1">{b.label}</Truncated>
                <span className="font-mono text-2xs text-fg-subtle tabular">{bytes(b.bytes)}</span>
              </button>
            ))}
          </div>
        </div>
      </div>
      <div className="flex items-center gap-1.5 border-t border-line p-3">
        <Tip content={unpinnable || (l.pinned ? "Let the rules decide about it again" : "Never delete the newest layer of this step")}>
          <span>
            <Button size="sm" icon={l.pinned ? PinOff : Pin} disabled={!!unpinnable} onClick={() => ops.pinLayer(l)}>
              {l.pinned ? "Unpin" : "Pin"}
            </Button>
          </span>
        </Tip>
        <Button size="sm" disabled={!build} onClick={() => (build ? ops.openBuild(build.projectId, build.environmentId, build.serviceId, build.deploymentId!) : undefined)}>
          Last build
        </Button>
        <span className="flex-1" />
        <Tip content={why || (d?.above ? `${d.above} more on top of it go with it` : undefined)}>
          <span>
            <Button size="sm" variant="ghost" icon={Trash2} className="text-crashed" disabled={!d?.mayDelete} onClick={() => ops.deleteLayer(l)}>
              Delete
            </Button>
          </span>
        </Tip>
      </div>
    </div>
  );
}

/** One pulled image: who holds it, and when it goes. */
export function ImagePanel({ im, total, limit, onAll }: { im: NodeImage; total: number; limit: number; onAll(): void }) {
  const [use, who] = imageUse(im);
  const held = use !== "Unused";
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="min-h-0 flex-1 overflow-y-auto p-4 text-xs">
        <div className="mb-3 flex h-5 items-center gap-2 text-fg-muted">
          <Dot kind="image" />
          Pulled image
        </div>
        <div className="group relative mb-3 rounded-md bg-canvas p-2.5 pr-8 shadow-[0_0_0_1px_var(--color-line)]">
          <code className="line-clamp-4 font-mono text-xs leading-4.5 wrap-anywhere text-fg" title={im.ref}>{im.ref}</code>
          <span className="absolute top-1 right-1">
            <CopyButton text={im.ref} what="image reference" />
          </span>
        </div>
        <p className="mb-3 flex items-baseline gap-1.5">
          <span className="font-display text-2xl text-fg tabular">{bytes(im.sizeBytes, 1)}</span>
          <span className="text-fg-subtle">{total > 0 ? `${((im.sizeBytes / total) * 100).toFixed(1)}% of all images` : ""}</span>
        </p>
        <dl className="grid grid-cols-[76px_1fr] gap-y-2 leading-4.5">
          <Fact name="Use"><span className={cn(held && "text-live")}>{use}</span>{who}</Fact>
          <Fact name="Pulled">{im.createdAt ? ago(im.createdAt) : "Not known"}</Fact>
          <Fact name="Goes away">{held ? "Not while it is needed" : limit ? `When images take over ${bytes(limit)}` : "When you prune"}</Fact>
        </dl>
      </div>
      <div className="flex items-center gap-1.5 border-t border-line p-3">
        <Button size="sm" onClick={onAll}>All images</Button>
        <span className="flex-1" />
        <Tip content={held ? `${use}${who}` : undefined}>
          <span>
            <Button size="sm" variant="ghost" icon={Trash2} className="text-crashed" disabled={held} onClick={() => void removeImage(im.ref, im.sizeBytes, im.namespace)}>
              Remove
            </Button>
          </span>
        </Tip>
      </div>
    </div>
  );
}

export { hoursText };
