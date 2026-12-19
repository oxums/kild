// The loading indicators from loading.dev, recreated faithfully from the
// site's own markup and CSS (https://loading.dev/spinners/<name>):
//   classic → building, fill → network wait on buttons, scan → fetching logs,
//   atom → reconnecting the socket, trace → booting a sandbox,
//   stencil → the assistant thinking, and while one of its tools starts:
//   beacon → staging a change, lenticular → listing, vault → variables,
//   knot → logs, lockstep → metrics, telemetry and dashboards. umbra is spare. The pixel ones' films are in ui.css.
// All draw in currentColor and take a pixel size.
import { motion } from "motion/react";
import type { CSSProperties } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import "./ui.css";

export type PixelKind = "stencil" | "beacon" | "lenticular" | "vault" | "knot" | "lockstep" | "umbra";
export type SpinnerKind = "classic" | "fill" | "scan" | "atom" | "trace" | PixelKind;
interface P {
  size?: number;
  className?: string;
}

const sz = (size: number, extra?: Record<string, string | number>) =>
  ({ "--ld-size": `${size}px`, ...extra }) as CSSProperties;
const step = (n: number) => ({ "--ld-step": n }) as CSSProperties;

export function SpinnerClassic({ size = 16, className }: P) {
  return (
    <span aria-hidden className={cn("ld-classic inline-block", className)} style={sz(size)}>
      <span className="ld-classic-inner block">
        {Array.from({ length: 12 }, (_, i) => (
          <span key={i} className="ld-classic-bar" style={step(i)} />
        ))}
      </span>
    </span>
  );
}

export function SpinnerFill({ size = 16, className }: P) {
  return (
    <svg aria-hidden className={cn("ld-fill", className)} style={sz(size)} fill="none" stroke="currentColor" viewBox="0 0 24 24">
      <circle cx="12" cy="12" opacity="0.2" r="10.25" strokeWidth="2.5" />
      <circle className="ld-fill-pie" cx="12" cy="12" pathLength={100} r="3.75" strokeWidth="7.5" transform="rotate(-90 12 12)" />
    </svg>
  );
}

export function SpinnerScan({ size = 16, className }: P) {
  return (
    <svg aria-hidden className={cn("ld-scan", className)} style={sz(size)} fill="none" stroke="currentColor" viewBox="0 0 24 24">
      <rect height="18" opacity="0.2" rx="4" strokeWidth="2" width="18" x="3" y="3" />
      <line className="ld-scan-line" strokeLinecap="round" strokeWidth="2.5" x1="7.5" x2="16.5" y1="6.5" y2="6.5" />
    </svg>
  );
}

export function SpinnerAtom({ size = 16, className }: P) {
  return (
    <span aria-hidden className={cn("ld-atom inline-block", className)} style={sz(size)}>
      <span className="ld-atom-shell" />
      {[0, 60, 120].map((tilt, i) => (
        <span key={tilt} className="ld-atom-orbit" style={{ "--ld-atom-tilt": `${tilt}deg` } as CSSProperties}>
          <span className="ld-atom-spin" style={step(i)}>
            <span className="ld-atom-ring" />
          </span>
        </span>
      ))}
    </span>
  );
}

/**
 * With progress (0–1) the dash becomes a determinate bar running clockwise around the square
 * from its top-left corner (an image download); without it, it is loading.dev's spinning trace.
 */
export function SpinnerTrace({ size = 16, className, progress }: P & { progress?: number }) {
  return (
    <svg aria-hidden className={cn("ld-trace", className)} style={sz(size)} fill="none" stroke="currentColor" strokeWidth="2.5" viewBox="0 0 20 20">
      <rect height="17.5" rx="4" width="17.5" x="1.25" y="1.25" opacity="0.2" />
      {progress === undefined ? (
        <rect
          className="ld-trace-spin"
          height="17.5"
          rx="4"
          width="17.5"
          x="1.25"
          y="1.25"
          strokeDasharray="16 47.132741228718345"
          strokeLinecap="round"
        />
      ) : (
        <TraceBar progress={progress} />
      )}
    </svg>
  );
}

/** Grows in from empty, then glides linearly to each reading (constant motion reads as steady progress). */
function TraceBar({ progress }: { progress: number }) {
  const glide = useSetting("ui.pull.bar_glide");
  return (
    <motion.rect
      height="17.5"
      rx="4"
      width="17.5"
      x="1.25"
      y="1.25"
      strokeLinecap="round"
      initial={{ pathLength: 0 }}
      animate={{ pathLength: Math.min(1, Math.max(0, progress)) }}
      transition={{ type: "tween", ease: "linear", duration: glide / 1000 }}
    />
  );
}

/** A pixel film spinner (loading.dev's PixelSpinner): one markup, the film per kind in ui.css. */
function pixel(kind: PixelKind) {
  return function SpinnerPixel({ size = 16, className }: P) {
    return (
      <span aria-hidden className={cn("ld-pix", `ld-${kind}`, className)} style={sz(size)}>
        <span className="ld-pix-drawing">
          <span />
        </span>
      </span>
    );
  };
}
export const SpinnerStencil = pixel("stencil");
export const SpinnerBeacon = pixel("beacon");
export const SpinnerLenticular = pixel("lenticular");
export const SpinnerVault = pixel("vault");
export const SpinnerKnot = pixel("knot");
export const SpinnerLockstep = pixel("lockstep");
export const SpinnerUmbra = pixel("umbra");

const byKind = {
  classic: SpinnerClassic,
  fill: SpinnerFill,
  scan: SpinnerScan,
  atom: SpinnerAtom,
  trace: SpinnerTrace,
  stencil: SpinnerStencil,
  beacon: SpinnerBeacon,
  lenticular: SpinnerLenticular,
  vault: SpinnerVault,
  knot: SpinnerKnot,
  lockstep: SpinnerLockstep,
  umbra: SpinnerUmbra,
} as const;

export function Spinner({ kind, size, className }: P & { kind: SpinnerKind }) {
  const C = byKind[kind];
  return <C size={size} className={className} />;
}
