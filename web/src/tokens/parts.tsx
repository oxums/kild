// Small pieces of the tokens screen: type chips, scope chips, the expiry
// countdown, provider marks, what/why/fix cards, copyable code blocks and the
// big springy Copy button of the shown-once secret.
import { AlertTriangle, Apple, Check, Copy, GitBranch, Grid2x2, KeyRound, Monitor, SquareTerminal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode, type Ref } from "react";
import { ApiError } from "@/api/api";
import { writeClipboard } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { countdown, expiryTone, fullDate, scopeChip, TYPE_LABEL, TYPE_TONE, type ExpiryTone } from "./logic";
import type { Token, TokenType, TrustProvider } from "./types";

/** Now, refreshed every ui.tokens.tick, for countdowns that stay right without impure renders. */
export function useNow(): number {
  const every = useSetting("ui.tokens.tick");
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), Math.max(1000, every));
    return () => clearInterval(t);
  }, [every]);
  return now;
}

export function TypeChip({ type, className }: { type: TokenType; className?: string }) {
  return <span className={cn("inline-flex h-[18px] w-[68px] shrink-0 items-center justify-center rounded-full text-[10px] font-semibold tracking-wide uppercase", TYPE_TONE[type], className)}>{TYPE_LABEL[type]}</span>;
}

/** Only on a token that was made in a session of the main instance. */
export function ThroughMain({ device }: Pick<Token, "device">) {
  if (device?.via !== "main") return null;
  return (
    <Tip content="Made in a session that came through the main instance. Cutting that off revokes it.">
      <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 whitespace-nowrap text-fg-muted">main instance</span>
    </Tip>
  );
}

/** Scope chips; none means everything (in the binding). Long lists collapse into "+N" with the rest in a tooltip. */
export function ScopeChips({ scopes, max = 3, everything = "all scopes" }: { scopes?: string[] | null; max?: number; everything?: string }) {
  const list = scopes ?? [];
  if (!list.length || (list.length === 1 && list[0] === "*")) return <span className="w-fit justify-self-start rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 whitespace-nowrap text-fg-muted">{everything}</span>;
  const shown = list.slice(0, max);
  const rest = list.slice(max);
  return (
    <span className="flex min-w-0 items-center gap-1">
      {shown.map((s) => (
        <span key={s} className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 font-mono text-[10px] leading-4 text-fg-muted">
          {scopeChip(s)}
        </span>
      ))}
      {rest.length > 0 && (
        <Tip content={rest.join(", ")}>
          <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 text-fg-subtle">+{rest.length}</span>
        </Tip>
      )}
    </span>
  );
}

const TONE: Record<ExpiryTone, string> = { ok: "text-fg-muted", warn: "text-warning", danger: "text-crashed", off: "text-fg-faint" };

export function Countdown({ token, now }: { token: Pick<Token, "expiresAt" | "revokedAt">; now: number }) {
  const warn = useSetting("ui.tokens.expiry_warn_days");
  const tone = expiryTone(token, warn, now);
  return (
    <Tip content={`Expires ${fullDate(token.expiresAt)}`}>
      <span className={cn("font-mono text-xs tabular transition-colors duration-300", TONE[tone])}>
        {tone === "danger" && <span className="mr-1 inline-block size-1.5 animate-pulse rounded-full bg-crashed align-middle" aria-hidden />}
        {countdown(token.expiresAt, now)}
      </span>
    </Tip>
  );
}

/** GitHub's mark (Lucide dropped brand icons), as in sources/parts.tsx. */
export function GitHubMark({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden className="shrink-0">
      <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z" />
    </svg>
  );
}

export function ProviderIcon({ provider, size = 14 }: { provider?: TrustProvider | ""; size?: number }) {
  return (
    <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted" title={provider === "github" ? "GitHub Actions" : provider === "gitlab" ? "GitLab CI" : "Custom OIDC issuer"}>
      {provider === "github" ? <GitHubMark size={size} /> : provider === "gitlab" ? <GitBranch size={size} strokeWidth={1.9} /> : <KeyRound size={size} strokeWidth={1.9} />}
    </span>
  );
}

/** The machine's system as an icon tile (Lucide has no brand marks: an apple, four panes, a terminal). */
export function OsIcon({ os, size = 14, className }: { os: string; size?: number; className?: string }) {
  const o = os.toLowerCase();
  const Icon = o === "darwin" || o === "ios" ? Apple : o === "windows" ? Grid2x2 : o === "linux" || o.endsWith("bsd") ? SquareTerminal : Monitor;
  return (
    <span className={cn("grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted", className)}>
      <Icon size={size} strokeWidth={1.9} aria-hidden />
    </span>
  );
}

// ---------------------------------------------------------------- problems

export interface Problem {
  what: string;
  why: string;
  fix: string;
  code?: string;
}

/** Fix hints per problem code, so every error says how to get out of it. */
const FIXES: Record<string, string> = {
  token_revoked: "Revoked tokens can't be rotated. Create a new token instead.",
  confirmation_required: "Type the exact name to confirm and try again.",
  not_found: "It may have been deleted in another tab. Reload the page.",
  forbidden: "Ask a project admin for manage access, or have them add the rule.",
  unauthorized: "Your session ended. Sign in again.",
};

export function problemOf(err: unknown): Problem {
  if (err instanceof ApiError) {
    const detail = err.detail ?? "";
    // Server details often end with the fix after a ";" ("…; pick another name").
    const semi = detail.lastIndexOf("; ");
    const why = semi > 0 ? detail.slice(0, semi) : detail;
    const fixFromDetail = semi > 0 ? detail.slice(semi + 2) : "";
    const fix =
      fixFromDetail ||
      FIXES[err.code ?? ""] ||
      (err.status === 0
        ? "Check that the server is running (`sudo systemctl status kild`) and reachable."
        : err.status === 401
          ? FIXES.unauthorized!
          : err.status === 403
            ? FIXES.forbidden!
            : err.status === 429
              ? `Wait ${err.retryAfter ?? 60} seconds and try again.`
              : "Try again; if it keeps failing, check `kild logs` on the server.");
    return { what: err.message, why: why || "The server refused the request.", fix: fix.charAt(0).toUpperCase() + fix.slice(1), code: err.code };
  }
  return { what: "Something went wrong", why: err instanceof Error ? err.message : String(err), fix: "Try again; if it keeps failing, check `kild logs` on the server." };
}

/** An error the way every Kild error reads: what happened, why, and the exact fix. */
export function ProblemCard({ problem, actions, className }: { problem: Problem; actions?: ReactNode; className?: string }) {
  return (
    <div role="alert" className={cn("k-rise rounded-md bg-crashed/8 p-3 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_30%,transparent)]", className)}>
      <div className="flex items-start gap-2">
        <AlertTriangle size={14} className="mt-0.5 shrink-0 text-crashed" aria-hidden />
        <div className="min-w-0 flex-1 text-xs">
          <p className="font-medium text-fg">{problem.what}</p>
          {problem.why && (
            <p className="mt-0.5 text-pretty text-fg-muted">
              <SettingText text={problem.why} />
            </p>
          )}
          {problem.fix && <FixLine text={problem.fix} />}
        </div>
      </div>
      {actions && <div className="mt-2.5 flex justify-end gap-2">{actions}</div>}
    </div>
  );
}

function FixLine({ text }: { text: string }) {
  const parts = text.split(/(`[^`]+`)/);
  return (
    <p className="mt-1.5 text-pretty text-fg">
      <span className="text-fg-subtle">Fix: </span>
      {parts.map((p, i) =>
        p.startsWith("`") ? (
          <code key={i} className="rounded-[4px] bg-surface-3 px-1 font-mono text-[11px] text-fg select-all">
            {p.slice(1, -1)}
          </code>
        ) : (
          <SettingText key={i} text={p} />
        ),
      )}
    </p>
  );
}

// ---------------------------------------------------------------- copy

/** Copies and morphs Copy → Check with a bouncy spring for ui.tokens.copied_ms. Calls onCopied after a successful copy. */
export function useCopy(text: string, what: string, onCopied?: () => void) {
  const [copied, setCopied] = useState(0);
  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.tokens.copied_ms"));
    return () => clearTimeout(t);
  }, [copied]);
  const run = async () => {
    try {
      await writeClipboard(text);
      setCopied((n) => n + 1);
      onCopied?.();
    } catch {
      toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access. Select the text and press Ctrl+C (⌘C) instead.", tone: "danger" });
    }
  };
  return { copied: copied > 0, run };
}

/** The labelled Copy button of a secret: icon and label morph to a green "Copied". Fixed width, so nothing shifts. */
export function CopyPill({ text, what, onCopied, className, primary, ref }: { text: string; what: string; onCopied?: () => void; className?: string; primary?: boolean; ref?: Ref<HTMLButtonElement> }) {
  const { copied, run } = useCopy(text, what, onCopied);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <button
      ref={ref}
      type="button"
      onClick={() => void run()}
      aria-label={`Copy ${what}`}
      className={cn(
        "k-ring relative inline-flex h-8 w-[92px] shrink-0 items-center justify-center overflow-hidden rounded-sm text-[13px] font-medium outline-none select-none",
        "transition-[background-color,color,box-shadow,scale] duration-200 ease-out active:scale-[0.96]",
        copied
          ? "bg-live/16 text-live shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_40%,transparent)]"
          : primary
            ? "bg-fg text-bg hover:bg-tint"
            : "bg-surface-3 text-fg shadow-[0_0_0_1px_var(--color-line)] hover:bg-[color-mix(in_oklab,var(--color-surface-3),white_6%)]",
        className,
      )}
    >
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={copied ? "y" : "n"}
          initial={{ opacity: 0, y: reduce ? 0 : 10, scale: reduce ? 1 : 0.8, filter: reduce ? "none" : "blur(3px)" }}
          animate={{ opacity: 1, y: 0, scale: 1, filter: "blur(0px)" }}
          exit={{ opacity: 0, y: reduce ? 0 : -10, scale: reduce ? 1 : 0.8, filter: reduce ? "none" : "blur(3px)" }}
          transition={spring}
          className="inline-flex items-center gap-1.5"
        >
          {copied ? <Check size={14} strokeWidth={2.75} /> : <Copy size={14} strokeWidth={1.9} />}
          {copied ? "Copied" : "Copy"}
        </motion.span>
      </AnimatePresence>
      <span aria-live="polite" className="sr-only">
        {copied ? `Copied ${what}` : ""}
      </span>
    </button>
  );
}

/** A monospace block with a copy button in the corner. wrap: long lines break instead of running on under the button. */
export function CodeBlock({ code, what, className, maxHeight, wrap }: { code: string; what: string; className?: string; maxHeight?: number; wrap?: boolean }) {
  const { copied, run } = useCopy(code, what);
  const spring = useSpring("bouncy");
  return (
    <div className={cn("group/code relative rounded-md bg-bg/70 shadow-[0_0_0_1px_var(--color-line)]", className)}>
      <pre className={cn("overflow-auto px-3 py-2.5 pr-11 font-mono text-[11.5px] leading-[1.6] text-fg-muted select-text", wrap ? "wrap-anywhere whitespace-pre-wrap" : "whitespace-pre")} style={{ maxHeight }}>
        {code}
      </pre>
      <Tip content={copied ? "Copied" : `Copy ${what}`}>
        <button
          type="button"
          aria-label={`Copy ${what}`}
          onClick={() => void run()}
          className={cn(
            "k-ring absolute top-1.5 right-1.5 grid size-7 place-items-center rounded-xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90",
            copied && "text-live hover:text-live",
          )}
        >
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span key={copied ? "y" : "n"} initial={{ opacity: 0, scale: 0.4 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.4 }} transition={spring} className="grid place-items-center">
              {copied ? <Check size={13} strokeWidth={2.75} /> : <Copy size={13} />}
            </motion.span>
          </AnimatePresence>
        </button>
      </Tip>
    </div>
  );
}

/** A springy pass/fail mark: the check draws in, the cross pops. */
export function PassMark({ pass, delay = 0 }: { pass: boolean; delay?: number }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.span
      initial={{ scale: reduce ? 1 : 0, opacity: 0 }}
      animate={{ scale: 1, opacity: 1 }}
      transition={{ ...spring, delay }}
      className={cn("grid size-[18px] shrink-0 place-items-center rounded-full", pass ? "bg-live text-bg" : "bg-crashed text-on-accent")}
      aria-label={pass ? "passes" : "fails"}
    >
      {pass ? (
        <svg viewBox="0 0 16 16" width="11" height="11" fill="none" stroke="currentColor" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
          <motion.path d="M3.5 8.5l3 3 6-7" initial={{ pathLength: reduce ? 1 : 0 }} animate={{ pathLength: 1 }} transition={{ duration: 0.28, delay: delay + 0.08, ease: [0.23, 1, 0.32, 1] }} />
        </svg>
      ) : (
        <svg viewBox="0 0 16 16" width="10" height="10" fill="none" stroke="currentColor" strokeWidth="2.6" strokeLinecap="round" aria-hidden>
          <path d="M4.5 4.5l7 7M11.5 4.5l-7 7" />
        </svg>
      )}
    </motion.span>
  );
}
