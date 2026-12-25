// The calm frame of the sign-in, setup and new-project screens: the Kild
// wordmark over the canvas's dot grid and a
// soft spotlight that follows the pointer (echoes the canvas, Apple-calm).
import { useEffect, useRef, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import "./auth.css";

export function AuthLayout({ children, wide, footer, mark = true }: { children: ReactNode; wide?: boolean; footer?: ReactNode; mark?: boolean }) {
  const spot = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const move = (e: PointerEvent) => {
      const el = spot.current;
      if (el) el.style.maskImage = `radial-gradient(240px circle at ${e.clientX}px ${e.clientY}px, black, transparent 70%)`;
    };
    window.addEventListener("pointermove", move, { passive: true });
    return () => window.removeEventListener("pointermove", move);
  }, []);
  return (
    <div className="relative isolate h-full overflow-hidden bg-bg">
      <div aria-hidden className="k-auth-dots pointer-events-none absolute inset-0 -z-10" />
      <div ref={spot} aria-hidden className="k-auth-dots k-auth-dots-lit pointer-events-none absolute inset-0 -z-10" />
      {/* A card taller than the window (a phone, a low one on a laptop) scrolls, or its buttons are out of reach. */}
      <div className="h-full overflow-y-auto" style={{ scrollbarGutter: "stable both-edges" }}>
        <div className="grid min-h-full place-items-center py-6">
          <main className={cn("k-auth-in flex w-full flex-col items-center gap-7 px-4", wide ? "max-w-[440px]" : "max-w-[372px]")}>
            {mark && <h1 className="font-display text-[44px] leading-none font-bold tracking-[-0.02em] text-fg select-none">Kild</h1>}
            {children}
            {footer && <div className="text-xs text-fg-subtle">{footer}</div>}
          </main>
        </div>
      </div>
    </div>
  );
}

export function AuthCard({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div className={cn("w-full rounded-xl bg-surface p-6 shadow-float", className)}>{children}</div>
  );
}
