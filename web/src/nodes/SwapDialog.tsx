// Manage swap (D408): what a machine's swap is, and who shares it out, Kild or
// the system. What each choice means is said with this machine's numbers before
// it is applied. Without swap it says how to add some, and turns into the choice
// once that is there.
//
// Research: option cards with a line each, stacked, in the words of what
// happens and not of what does not (Visa's and SAP Fiori's radio guidance); a
// change that is easy to take back asks nothing more (Microsoft's guidance on
// confirmations).
import { TriangleAlert } from "lucide-react";
import { useId, useState } from "react";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { CommandLine, FixLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Choice } from "@/ui/choice";
import { Dialog } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Node, SwapService, SwapState } from "./api";
import { commandIn, sentence } from "./logic";
import * as ops from "./ops";
import { MemoryBars } from "./parts";
import { useNodeMemory } from "./queries";
import { deviceOf, limitText, means, SPEEDS, warnings, type SwapBy } from "./swap-logic";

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
  const save = async (to: SwapBy | "default") => (await ops.setSwap(n, to)) && onClose();
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Swap on ${n.server ? "the server" : n.name}`}
      description="Where the machine moves memory that nobody has used for a while."
      footer={
        <>
          {choose && s?.chosen && (
            <Button variant="ghost" className="-ml-2" onClick={() => save("default")}>
              Use the default
            </Button>
          )}
          <span className="flex-1" />
          <Button variant="ghost" onClick={onClose}>
            {choose ? "Cancel" : "Close"}
          </Button>
          {choose && (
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
          {choose ? <Manage s={s} by={by!} onPick={setPicked} /> : <None s={s} />}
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

function None({ s }: { s: SwapState }) {
  return (
    <div className="flex flex-col gap-2">
      <p className="text-xs text-pretty text-fg-muted">
        <span className="font-medium text-fg">This machine has no swap.</span> {s.suggestion?.text}
      </p>
      {s.suggestion?.command && (
        <>
          <CommandLine command={s.suggestion.command} />
          <p className="flex items-center gap-1.5 text-2xs text-fg-subtle">
            <SpinnerClassic size={12} />
            Run it on that machine. This page goes on by itself when it is there.
          </p>
        </>
      )}
    </div>
  );
}

function Manage({ s, by, onPick }: { s: SwapState; by: SwapBy; onPick(by: SwapBy): void }) {
  const group = useId();
  return (
    <>
      <div className="flex flex-col gap-2">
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
        {warnings(s).map((w) => (
          <p key={w} className="flex items-start gap-1.5 text-2xs leading-4 text-pretty text-fg-muted select-text">
            <TriangleAlert size={12} aria-label="Note" className="mt-0.5 shrink-0 text-warning" />
            <span>{w}</span>
          </p>
        ))}
      </div>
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
