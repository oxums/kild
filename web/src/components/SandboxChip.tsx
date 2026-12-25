// "Sandboxed": a component in WebAssembly (D367, docs/04), the only kind Kild
// holds to what its publisher declares. Click for what that means in facts:
// what it cannot do, its limits, and what it sees all the same. The last part
// matters most: Istio and Flathub both warn that people read "sandboxed" as
// "safe", and a component is trusted with the credentials it works with.
import { Popover } from "@base-ui/react/popover";
import { Box, Eye, FileX2, Gauge, Globe, GlobeLock, SquareTerminal, TriangleAlert, type LucideIcon } from "lucide-react";
import { useEffect, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { popupClass } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { ensureAllDefs, useResolvedSetting } from "@/settings/store";
import type { ComponentSandbox } from "./api";
import { limits, reaches } from "./sandbox";

export function SandboxChip({ sandbox, className }: { sandbox?: ComponentSandbox | null; className?: string }) {
  // best-effort: it also runs where the kernel cannot build every wall around it, so the label alone would promise too much.
  const weak = useResolvedSetting("component.wasm.sandbox")?.value === "best-effort";
  const shown = !!sandbox;
  useEffect(() => {
    if (shown) void ensureAllDefs(); // a server setting: not among those the page starts with
  }, [shown]);
  if (!sandbox) return null;
  return (
    <Popover.Root>
      <Popover.Trigger
        aria-label={weak ? "Sandboxed, perhaps not fully: what that means" : "Sandboxed: what that means"}
        className={cn(
          "k-ring pointer-events-auto relative inline-flex h-5 shrink-0 items-center gap-1 rounded-full bg-tint/[0.06] px-1.5 font-sans text-[10.5px] font-medium text-fg-muted outline-none",
          "transition-[background-color,color,scale] duration-[calc(150ms*var(--k-dur,1))] ease-out before:absolute before:-inset-1 hover:bg-tint/[0.1] hover:text-fg active:scale-[0.97] data-popup-open:bg-tint/[0.1] data-popup-open:text-fg",
          weak && "bg-warning/10 text-warning hover:bg-warning/15 hover:text-warning data-popup-open:bg-warning/15 data-popup-open:text-warning",
          className,
        )}
      >
        {weak ? <TriangleAlert size={11} strokeWidth={2.2} aria-hidden /> : <Box size={11} strokeWidth={2.2} aria-hidden />} Sandboxed
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={12} className="z-50">
          {/* A popup is a child of the card in React, so its right click must not open the card's menu. */}
          <Popover.Popup className={cn(popupClass, "w-80 text-xs")} onContextMenu={(e) => e.stopPropagation()}>
            <Popover.Title className="font-display text-sm text-fg">Runs in a sandbox</Popover.Title>
            <Popover.Description className="mt-0.5 text-pretty text-fg-muted">It is WebAssembly, so it has only what Kild gives it.</Popover.Description>
            <ul className="mt-2.5 flex flex-col gap-2">
              <Fact icon={FileX2}>Sees no files on this server.</Fact>
              <Fact icon={SquareTerminal}>Starts no programs and opens no ports.</Fact>
              <Fact icon={sandbox.internet ? Globe : GlobeLock}>{reaches(sandbox)}</Fact>
              <Fact icon={Gauge}>
                <SettingText text={limits(sandbox)} />
              </Fact>
            </ul>
            <div className="mt-2.5 flex flex-col gap-2 border-t border-line pt-2.5">
              {weak && (
                <Fact icon={TriangleAlert} strong>
                  <SettingText text="One wall around it may be missing: component.wasm.sandbox is best-effort, so it runs also where this server's kernel lacks one. The server's log says what is missing. With strict it would not start there." />
                </Fact>
              )}
              <Fact icon={Eye} strong>
                What it still sees: only what Kild sends it, including the credentials you enter here.
              </Fact>
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

function Fact({ icon: Icon, strong, children }: { icon: LucideIcon; strong?: boolean; children: ReactNode }) {
  const Tag = strong ? "div" : "li";
  return (
    <Tag className={cn("flex items-start gap-2", strong ? "text-fg" : "text-fg-muted")}>
      <Icon size={13} aria-hidden className={cn("mt-0.5 shrink-0", strong ? "text-warning" : "text-fg-subtle")} />
      <span className="min-w-0 text-pretty break-words">{children}</span>
    </Tag>
  );
}
