// The traffic bubble that replaces the cursor on a wire (docs/ui/wire-hover.png):
// `→ 5mb/s  2mb/s ←`. Values are relative to the endpoint nearest the cursor:
// orange is traffic out of that service, green traffic into it, and each
// arrow points at the service receiving that flow (wires.ts spells this out
// in the live aria-label). Rendered once inside the world layer and moved by
// the shared wire loop — no React render per frame.
import { ArrowRight } from "lucide-react";
import { useLayoutEffect, useRef } from "react";
import type { CanvasStore } from "./engine/store";
import { mountBubble } from "./wires";

export function WireBubble({ store, nameOf }: { store: CanvasStore; nameOf(id: string): string }) {
  const root = useRef<HTMLOutputElement>(null);
  const inner = useRef<HTMLDivElement>(null);
  const row = useRef<HTMLDivElement>(null);
  const reason = useRef<HTMLDivElement>(null);
  const outValue = useRef<HTMLSpanElement>(null);
  const inValue = useRef<HTMLSpanElement>(null);
  const outArrow = useRef<HTMLSpanElement>(null);
  const inArrow = useRef<HTMLSpanElement>(null);
  const names = useRef(nameOf);
  useLayoutEffect(() => {
    names.current = nameOf;
  });

  useLayoutEffect(() => {
    mountBubble(
      { root: root.current!, inner: inner.current!, row: row.current!, reason: reason.current!, outValue: outValue.current!, inValue: inValue.current!, outArrow: outArrow.current!, inArrow: inArrow.current! },
      () => store.vp.zoom,
      (id) => names.current(id),
    );
    return () => mountBubble(null, () => 1);
  }, [store]);

  return (
    <output ref={root} className="k-bubble" style={{ visibility: "hidden" }} aria-live="off">
      <div style={{ transform: "translate(-50%, -50%)" }}>
        <div ref={inner} style={{ opacity: 0, transform: "scale(0.9)" }} className="relative">
        <div
          ref={row}
          className="flex h-8 items-center gap-1.5 rounded-full bg-bg/95 px-3 text-[13px] leading-none whitespace-nowrap tabular shadow-float backdrop-blur-md"
        >
          <span ref={outArrow} className="grid size-4 place-items-center text-net-out">
            <ArrowRight size={15} strokeWidth={2} />
          </span>
          {/* Fixed widths: values change every second and must not make the bubble breathe. */}
          <span ref={outValue} className="inline-block min-w-[7ch] text-net-out">
            –
          </span>
          <span ref={inValue} className="inline-block min-w-[7ch] text-right text-net-in">
            –
          </span>
          <span ref={inArrow} className="grid size-4 place-items-center text-net-in">
            <ArrowRight size={15} strokeWidth={2} />
          </span>
        </div>
        {/* Why the wire exists (D42: wires are derived). Hangs below the pill, out of flow, so the pill stays centred on the wire. */}
        <div ref={reason} hidden className="absolute top-full left-1/2 mt-1 -translate-x-1/2 rounded-full bg-bg/90 px-2.5 py-1 text-2xs leading-none whitespace-nowrap text-fg-muted shadow-float backdrop-blur-md" />
        </div>
      </div>
    </output>
  );
}
