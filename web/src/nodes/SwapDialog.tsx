// Manage swap (D408): what a machine's swap is, and who shares it out, Kild or
// the system. What each choice means is said with this machine's numbers before
// it is applied. Without swap it is the step that adds a file (D475), and turns
// into the choice once there is some.
//
// Research: option cards with a line each, stacked, in the words of what
// happens and not of what does not (Visa's and SAP Fiori's radio guidance); a
// change that is easy to take back asks nothing more (Microsoft's guidance on
// confirmations); a button that names what it does, with its size, is the
// confirmation of a step that shows all there is to know (Nielsen Norman Group,
// "Confirmation dialogs can prevent user errors", on specific button labels).
import { Copy, Plus, Trash2, TriangleAlert, Undo2 } from "lucide-react";
import { motion } from "motion/react";
import { useId, useState, type ReactNode } from "react";
import { Problem } from "@/data/parts";
import { BytesSlider } from "@/forms/widgets/units";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CommandLine, FixLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Choice } from "@/ui/choice";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { AutoHeight, Swap } from "@/ui/swap";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Node, SwapFileView, SwapService, SwapState } from "./api";
import { commandIn, sentence } from "./logic";
import * as ops from "./ops";
import { MemoryBars } from "./parts";
import { useNodeMemory } from "./queries";
import { DEVICES, deviceOf, limitText, means, SPEEDS, swapFileBusy, swapSize, warnings, type SwapBy } from "./swap-logic";

const CHOICES: readonly { by: SwapBy; title: string; text: string }[] = [
  { by: "kild", title: "Kild", text: "Shares it out by memory priority and puts fewer services to sleep." },
  { by: "system", title: "The system", text: "Kild leaves it alone and goes by the memory." },
];

export function SwapDialog({ node, onClose }: { node: Node | undefined; onClose(): void }) {
  // The last node stays shown while the dialog closes.
  const [last, setLast] = useState(node);
  if (node && node !== last) setLast(node);
  const key = useOpenKey(!!node);
  return last ? <Body key={key} n={last} open={!!node} onClose={onClose} /> : null;
}

function Body({ n, open, onClose }: { n: Node; open: boolean; onClose(): void }) {
  const q = useNodeMemory(n.id, open);
  const v = q.data;
  const s = v?.swap;
  const [picked, setPicked] = useState<SwapBy>();
  const by = picked ?? s?.managedBy;
  // The list of machines knows whether there is any before the answer is here, so the right shape is there from the start.
  const choose = v ? !!s && s.totalBytes > 0 : !!n.usage?.swapTotal;
  const f = v?.swapFile;
  // The step that adds a file: at once where there is no swap, else when it is asked for.
  const [asked, setAsked] = useState(false);
  const [size, setSize] = useState<unknown>();
  const adding = !!f && f.state === "none" && (asked || !choose);
  const fits = f && swapSize(f, size ?? f.suggestedBytes);
  const own = !!f && !["none", "blocked"].includes(f.state);
  const add = (bytes?: number) => {
    setAsked(false);
    setSize(undefined);
    void ops.addSwapFile(n, bytes);
  };
  const save = async (to: SwapBy | "default") => (await ops.setSwap(n, to)) && onClose();
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Swap on ${n.server ? "the server" : n.name}`}
      description="Where the machine moves memory that nobody has used for a while."
      footer={
        <>
          {adding && choose && (
            <Button variant="ghost" className="-ml-2" onClick={() => setAsked(false)}>
              Back
            </Button>
          )}
          {!adding && choose && s?.chosen && (
            <Button variant="ghost" className="-ml-2" onClick={() => save("default")}>
              Use the default
            </Button>
          )}
          <span className="flex-1" />
          <Button variant="ghost" onClick={onClose}>
            {adding || choose ? "Cancel" : "Close"}
          </Button>
          {adding && (
            <Button variant="primary" disabled={!fits} onClick={() => add(fits)}>
              {fits ? `Add ${bytes(fits)} of swap` : "Add swap"}
            </Button>
          )}
          {!adding && choose && (
            <Button variant="primary" disabled={!s || by === s.managedBy} onClick={() => save(by!)}>
              Apply
            </Button>
          )}
        </>
      }
    >
      {v?.error ? (
        <Unreadable text={v.error} />
      ) : s ? (
        <div className="flex flex-col gap-4">
          <MemoryBars total={v.host.totalBytes} available={v.host.availableBytes} swapTotal={s.totalBytes} swapFree={s.freeBytes} />
          <AutoHeight>
            <Swap k={adding ? "add" : choose ? "manage" : own ? "file" : "none"}>
              {adding ? (
                <AddFile n={n} s={s} f={f} memory={v.host.totalBytes} value={size ?? f.suggestedBytes} fits={!!fits} onChange={setSize} />
              ) : choose || own ? (
                <div className="flex flex-col gap-4">
                  <Areas s={s}>{f && <OwnFile n={n} s={s} f={f} onAdd={() => setAsked(true)} onTurnOn={() => add()} />}</Areas>
                  {choose && <Manage s={s} by={by!} onPick={setPicked} />}
                </div>
              ) : (
                <None s={s} f={f} />
              )}
            </Swap>
          </AutoHeight>
        </div>
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <div className="flex flex-col gap-4" aria-busy="true">
          {/* As high as what comes: the bars, one area that is not encrypted, the choice, the services. */}
          <Skeleton className="h-9 rounded-md" />
          <Skeleton className={cn("rounded-md", choose ? "h-[76px]" : "h-[148px] max-sm:h-[198px]")} />
          {choose && <Skeleton className="h-[156px] rounded-md max-sm:h-[188px]" />}
          {choose && <Skeleton className="h-4 rounded-md" />}
        </div>
      )}
    </Dialog>
  );
}

function Unreadable({ text }: { text: string }) {
  const [fix, command] = commandIn(text);
  return <FixLine fix={command ? fix : sentence(fix)} command={command} />;
}

/** Nothing is there, and Kild cannot make it: why, and what to do there instead. */
function None({ s, f }: { s: SwapState; f: SwapFileView | undefined }) {
  const command = f ? f.command : s.suggestion?.command;
  return (
    <div className="flex flex-col gap-2">
      <p className="text-xs text-pretty text-fg-muted">
        <span className="font-medium text-fg">This machine has no swap.</span> {f ? f.detail : s.suggestion?.text}
      </p>
      {f?.fix && <FixLine fix={f.fix} />}
      {command && (
        <>
          <CommandLine command={command} />
          <p className="flex items-center gap-1.5 text-2xs text-fg-subtle">
            <SpinnerClassic size={12} />
            Run it on that machine. This page goes on by itself when it is there.
          </p>
        </>
      )}
    </div>
  );
}

/** The step that adds one: how large, where, and what that means. Its button is in the footer. */
function AddFile({ n, s, f, memory, value, fits, onChange }: { n: Node; s: SwapState; f: SwapFileView; memory: number; value: unknown; fits: boolean; onChange(v: unknown): void }) {
  const id = useId();
  const [least, most] = [f.leastBytes ?? 0, f.mostBytes ?? 0];
  // What makes sense, so that the slider is of use on a large disk. More can be typed.
  const far = Math.min(most, Math.max(memory * 2, (f.suggestedBytes ?? 0) * 2));
  return (
    <div className="flex flex-col gap-3">
      <p className="text-xs text-pretty text-fg-muted">
        <span className="font-medium text-fg">{s.totalBytes > 0 ? `A file beside the swap ${n.server ? "the server" : n.name} has.` : "This machine has no swap."}</span> Services can move memory there that they rarely use. It helps in bad moments and is no replacement for memory.
      </p>
      {f.detail && <LastTry f={f} />}
      <div className="flex flex-col gap-1.5">
        <label htmlFor={id} className="text-xs text-fg">
          Size
        </label>
        <BytesSlider id={id} title="Size" min={least} max={far} value={value} aria-invalid={!fits || undefined} aria-describedby={`${id}-note`} onBlur={() => {}} onChange={onChange} />
        <p id={`${id}-note`} className={cn("text-2xs text-pretty transition-colors duration-150", fits ? "text-fg-subtle" : "text-danger")}>
          {bytes(least)} to {bytes(most)}. {bytes(f.suggestedBytes ?? 0)} is a good size here.
        </p>
      </div>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 rounded-md bg-surface-2 px-3 py-2 text-xs">
        <dt className="text-fg-subtle">Where</dt>
        <dd className="min-w-0 text-fg">
          <Truncated className="block font-mono">{f.path ?? ""}</Truncated>
        </dd>
        <dt className="text-fg-subtle">Disk</dt>
        <dd className="text-fg">
          {f.device && `${DEVICES[f.device]}, `}
          {bytes(f.freeBytes)} free
          {(f.device === "hdd" || f.device === "card" || f.device === "network") && <span className="text-warning"> (slow, so services get less of it)</span>}
        </dd>
      </dl>
      <p className="flex items-start gap-1.5 text-2xs leading-4 text-pretty text-fg-muted">
        <TriangleAlert size={12} aria-label="Note" className="mt-0.5 shrink-0 text-warning" />
        <span>Unless that disk is encrypted, what services keep in memory, passwords too, can end up on it in clear text.</span>
      </p>
    </div>
  );
}

/** Why the last try did not work. */
function LastTry({ f }: { f: SwapFileView }) {
  return (
    <div role="alert" className="flex flex-col gap-1.5 rounded-md bg-warning/10 px-3 py-2 text-xs text-fg select-text">
      <p className="text-pretty">{f.detail}</p>
      <FixLine fix={f.fix} command={f.command} />
    </div>
  );
}

/** The file that Kild made, and what can be done with it. A line of one height in every state, so a new one moves nothing. */
function OwnFile({ n, s, f, onAdd, onTurnOn }: { n: Node; s: SwapState; f: SwapFileView; onAdd(): void; onTurnOn(): void }) {
  const spring = useSpring("gentle");
  const other = s.areas.some((a) => a.name !== f.path);
  const [size, used] = [f.sizeBytes ?? 0, f.usedBytes ?? 0];
  const takeAway = () => void ops.removeSwapFile(n, f, other);
  const there = f.state === "on" || f.state === "off";
  const menu = useContextMenu(() => [
    ...(f.state === "off" ? [{ kind: "item" as const, label: "Turn on", icon: Plus, onSelect: onTurnOn }] : []),
    ...(f.state === "none" || f.state === "blocked" ? [{ kind: "item" as const, label: "Add swap file…", icon: Plus, disabled: f.state === "blocked" && (f.detail ?? "Kild cannot make one there"), onSelect: onAdd }] : []),
    ...(f.state === "removing" ? [{ kind: "item" as const, label: "Keep it", icon: Undo2, onSelect: () => void ops.keepSwapFile(n) }] : []),
    { kind: "item", label: "Copy path", icon: Copy, disabled: f.path ? false : "There is none", onSelect: () => void ops.copy(f.path ?? "", "the path") },
    ...(there || f.state === "adding" ? [{ kind: "separator" as const }, { kind: "item" as const, label: "Take away…", icon: Trash2, danger: true, onSelect: takeAway }] : []),
  ]);
  const text = {
    none: "",
    blocked: "",
    adding: `Making a file of ${bytes(size)}…`,
    on: "Kild made the file, and turns it on whenever the machine starts.",
    off: `Kild's file of ${bytes(size)} is off.`,
    removing: used > 0 ? `${bytes(used)} go back into memory…` : "Taking the file away…",
    keeping: "It stays. Finishing what is coming back…",
  }[f.state];
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- its menu has nothing that its buttons do not
    <div onContextMenu={menu} className="flex flex-col gap-2">
      <div className="relative flex min-h-7 items-center gap-2 text-xs text-fg-muted max-sm:min-h-8">
        {swapFileBusy(f) && <SpinnerClassic size={12} />}
        <span aria-live="polite" className="tabular min-w-0 flex-1 text-pretty">
          {text}
        </span>
        {f.state === "blocked" && (
          <Tip content={f.detail}>
            <span>
              <Button size="xs" variant="ghost" icon={Plus} disabled>
                Add swap file…
              </Button>
            </span>
          </Tip>
        )}
        {f.state === "none" && (
          <Button size="xs" variant="ghost" icon={Plus} onClick={onAdd}>
            Add swap file…
          </Button>
        )}
        {f.state === "off" && (
          <Button size="xs" onClick={onTurnOn}>
            Turn on
          </Button>
        )}
        {f.state === "removing" && (
          <Button size="xs" onClick={() => ops.keepSwapFile(n)}>
            Keep it
          </Button>
        )}
        {(there || f.state === "adding") && (
          <Button size="xs" variant="ghost" onClick={takeAway}>
            Take away…
          </Button>
        )}
        {f.state === "removing" && size > 0 && (
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- drawn like the bars above it
          <span role="progressbar" aria-label="Given back" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round((1 - used / size) * 100)} className="absolute inset-x-0 -bottom-1 h-0.5 overflow-hidden rounded-full bg-tint/[0.06]">
            <motion.span className="absolute inset-y-0 left-0 rounded-full bg-accent" initial={false} animate={{ width: `${(1 - used / size) * 100}%` }} transition={spring} />
          </span>
        )}
      </div>
      {f.detail && f.state !== "blocked" && <LastTry f={f} />}
    </div>
  );
}

function Areas({ s, children }: { s: SwapState; children?: ReactNode }) {
  return (
    <div className="flex flex-col gap-2">
      {s.areas.length > 0 && (
        <ul aria-label="Where it is" className="flex flex-col rounded-md bg-surface-2 px-3 py-1">
          {s.areas.map((a) => (
            <li key={a.name} className="flex h-7 items-center gap-2 text-xs">
              <Truncated className="min-w-0 font-mono text-fg">{a.name}</Truncated>
              <span className="shrink-0 text-fg-subtle">{deviceOf(a)}</span>
              <span className="flex-1" />
              <span className="tabular shrink-0 font-mono text-fg-muted max-sm:hidden">
                {bytes(a.usedBytes)} of {bytes(a.sizeBytes)}
              </span>
              <Tip content={SPEEDS[a.speed].text}>
                <span className={cn("shrink-0 rounded-xs bg-tint/[0.06] px-1.5 text-2xs leading-[18px]", a.speed === "slow" ? "text-warning" : "text-fg-muted")}>{SPEEDS[a.speed].word}</span>
              </Tip>
            </li>
          ))}
        </ul>
      )}
      {children}
      {warnings(s).map((w) => (
        <p key={w} className="flex items-start gap-1.5 text-2xs leading-4 text-pretty text-fg-muted select-text">
          <TriangleAlert size={12} aria-label="Note" className="mt-0.5 shrink-0 text-warning" />
          <span>{w}</span>
        </p>
      ))}
    </div>
  );
}

function Manage({ s, by, onPick }: { s: SwapState; by: SwapBy; onPick(by: SwapBy): void }) {
  const group = useId();
  return (
    <>
      <div className="flex flex-col gap-2">
        <div role="radiogroup" aria-label="Who manages it" className="grid gap-2">
          {CHOICES.map((c) => (
            <Choice key={c.by} group={group} on={by === c.by} title={c.title} text={c.text} end={c.by === s.managedBy ? "Now" : undefined} onPick={() => onPick(c.by)} />
          ))}
        </div>
        {/* Both are there, one on the other, so that picking moves nothing. */}
        <div className="grid px-0.5" aria-live="polite">
          {CHOICES.map((c) => (
            <ul key={c.by} aria-hidden={by !== c.by} className={cn("flex flex-col gap-1 text-xs text-pretty text-fg-muted transition-[opacity,translate,visibility] duration-[calc(180ms*var(--k-dur,1))] ease-out [grid-area:1/1]", by !== c.by && "invisible translate-y-0.5 opacity-0")}>
              {means(s, c.by).map((line) => (
                <li key={line}>
                  <SettingText text={line} />
                </li>
              ))}
            </ul>
          ))}
        </div>
      </div>
      {s.services.length > 0 && (
        <Disclosure label="Services here" summary={`${s.services.length}, ${bytes(s.services.reduce((n, x) => n + (x.usedBytes ?? 0), 0))} in swap`}>
          <ul className="flex max-h-52 flex-col overflow-y-auto">
            {s.services.map((x) => (
              <Service key={x.resourceId} x={x} by={by} now={by === s.managedBy} />
            ))}
          </ul>
        </Disclosure>
      )}
    </>
  );
}

/** A service: what it has there, and what each replica may have with the choice that is picked. */
function Service({ x, by, now }: { x: SwapService; by: SwapBy; now: boolean }) {
  const limit = now ? x.limitBytes : by === "kild" || x.setting !== "auto" ? x.shareBytes : -1;
  return (
    <li>
      <button type="button" onClick={() => ops.openService(x)} className="k-ring flex h-7 w-full items-center gap-2 rounded-sm px-1.5 text-left transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] active:scale-[0.99]">
        <Truncated className="min-w-0 text-fg">{x.name}</Truncated>
        {x.setting === "auto" && x.priority !== "normal" && <span className="shrink-0 text-2xs text-fg-subtle">{x.priority}</span>}
        {x.setting !== "auto" && <span className="shrink-0 text-2xs text-fg-subtle">own setting</span>}
        {x.paused && <span className="shrink-0 text-2xs text-fg-subtle">paused</span>}
        <span className="flex-1" />
        <span className="tabular shrink-0 font-mono text-fg-muted">
          {x.usedBytes !== undefined && `${bytes(x.usedBytes)} · `}
          {limit && limit > 0 ? `up to ${limitText(limit)}` : limitText(limit)}
        </span>
      </button>
    </li>
  );
}
