// Which processors' images a machine runs (D391), on its own page: its own,
// and one row for each other one with the button that turns emulation on.
// A button and not a switch: it downloads something and can fail, and a switch
// has to take effect at once (NN/g, Toggle-Switch Guidelines).
import { Copy, Cpu, Power, PowerOff, RotateCw } from "lucide-react";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import type { Emulator, MachineEmulation, Node } from "./api";
import { ARCHS, archTitle, emulationLine, NOT_OURS } from "./logic";
import * as ops from "./ops";
import { CheckFix, sentence } from "./parts";

/** error: why nobody knows what it runs. */
export function Processors({ n, m, error }: { n: Node; m: MachineEmulation | undefined; error?: unknown }) {
  const own = m?.architecture || n.arch;
  // What is in the way is mostly the machine's and not one processor's: then it is said once, below the rows.
  const [first, ...rest] = m?.emulators ?? [];
  const shared = first?.state === "blocked" && rest.length > 0 && rest.every((x) => x.state === "blocked" && x.detail === first.detail && x.command === first.command) ? first : undefined;
  return (
    <>
      <ul className="flex flex-col rounded-lg bg-surface-2 px-3.5 py-1.5" aria-label="Processors" aria-busy={!m && !error}>
        {ARCHS.toSorted((a, b) => Number(b === own) - Number(a === own)).map((a) =>
          a === own ? (
            <li key={a} className="flex h-8 items-center gap-2 text-xs">
              <Name arch={a} on />
              <span className="flex-1" />
              <span className="text-fg-subtle">Its own</span>
            </li>
          ) : (
            <Row key={a} m={m} arch={a} x={m?.emulators.find((e) => e.architecture === a)} shared={!!shared} />
          ),
        )}
        <li className="empty:hidden">
          <Reveal show={!!shared}>
            <Trouble x={shared} className="pt-1" />
          </Reveal>
        </li>
      </ul>
      <Reveal show={!!m?.detail || !!error}>
        <p className="text-xs text-pretty text-fg-muted select-text">{sentence(m?.detail || (error ? errorText(error) : ""))}</p>
      </Reveal>
    </>
  );
}

function Name({ arch, on }: { arch: string; on: boolean }) {
  return (
    <>
      <Cpu size={13} aria-hidden className={cn("shrink-0 transition-colors duration-200", on ? "text-live" : "text-fg-subtle")} />
      <span className="shrink-0 text-fg">{archTitle(arch)}</span>
    </>
  );
}

function Trouble({ x, className }: { x: Emulator | undefined; className?: string }) {
  return (
    <div className={cn("pb-2.5", className)}>
      <CheckFix check={{ name: "", detail: x?.detail && sentence(x.detail), fix: x?.fix, command: x?.command }} />
    </div>
  );
}

/** shared: what is in the way is said below all rows. */
function Row({ m, arch, x, shared }: { m: MachineEmulation | undefined; arch: string; x: Emulator | undefined; shared: boolean }) {
  const state = x?.state ?? "off";
  const away = !m || !!m.stale || !x;
  const trouble = state === "problem" || state === "blocked";
  const ours = x?.by !== "system";
  const stuck = trouble && x?.by === "kild"; // it was turned on, and does not work
  const off = (): MenuEntry => ({ kind: "item", label: "Turn off", icon: PowerOff, disabled: away ? "The machine does not answer now" : false, onSelect: () => void ops.emulationOff(m!, x!) });
  const menu = useContextMenu(() => [
    ...(m && x ? [ops.emulationEntry(m, x)] : []),
    ...(m && stuck ? [off()] : []),
    { kind: "item", label: "Copy command", icon: Copy, disabled: x?.command ? false : "Nothing to run", onSelect: () => void ops.copy(x?.command ?? "", "the command") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the row has the same as buttons
    <li onContextMenu={menu} data-arch={arch}>
      <div className="flex h-8 items-center gap-2 text-xs">
        <Name arch={arch} on={state === "on"} />
        <span className="tabular min-w-0 flex-1 truncate text-2xs text-fg-subtle">{x && emulationLine(x)}</span>
        {stuck && (
          <Button size="xs" variant="ghost" icon={PowerOff} disabled={away} aria-label={`Turn off ${archTitle(arch)} emulation`} onClick={() => void ops.emulationOff(m!, x)}>
            Turn off
          </Button>
        )}
        {state === "blocked" ? (
          <CheckButton size="xs" icon={RotateCw} run={() => ops.checkEmulation(m!, arch)}>
            Check again
          </CheckButton>
        ) : state === "on" && !ours ? (
          <Tip content={NOT_OURS}>
            {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- the reason is in its tooltip */}
            <span tabIndex={0} className="rounded-sm text-fg-subtle outline-none k-ring">
              Emulated
            </span>
          </Tip>
        ) : (
          <Tip content={state === "on" ? "Images for it stop working here" : `Downloads QEMU, about 30 MB. ${archTitle(arch)} images then run here, several times slower.`}>
            <Button size="xs" variant={state === "on" ? "ghost" : "secondary"} icon={state === "on" ? PowerOff : Power} pending={state === "installing"} disabled={away} aria-label={`${state === "on" ? "Turn off" : trouble ? "Try again:" : "Turn on"} ${archTitle(arch)} emulation`} onClick={() => void (state === "on" ? ops.emulationOff(m!, x!) : ops.emulationOn(m!, arch))}>
              {state === "on" ? "Turn off" : trouble ? "Try again" : "Turn on"}
            </Button>
          </Tip>
        )}
      </div>
      <Reveal show={trouble && !shared}>
        <Trouble x={x} className="pl-[21px]" />
      </Reveal>
    </li>
  );
}
