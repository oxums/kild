// The shown-once secret: monospace, a big springy Copy, the "you won't see it
// again" warning (GitHub's and Vercel's wording pattern) and ready-to-paste
// snippets. Closing before copying asks once, in place, instead of a second
// modal over the first.
import { AnimatePresence, motion } from "motion/react";
import { EyeOff, ShieldAlert } from "lucide-react";
import { useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { Segmented } from "@/ui/segmented";
import { curlSnippet, ghSecretSnippet, shellSnippet } from "./logic";
import { CodeBlock, CopyPill } from "./parts";

type Snip = "shell" | "curl" | "github";

export function SecretPanel({ secret, onCopied, extra }: { secret: string; onCopied(): void; extra?: ReactNode }) {
  const [snip, setSnip] = useState<Snip>("shell");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const url = location.origin;
  const code = snip === "shell" ? shellSnippet(secret, url) : snip === "curl" ? curlSnippet(secret, url) : ghSecretSnippet(secret);
  return (
    <motion.div initial={{ opacity: 0, y: reduce ? 0 : 8, scale: reduce ? 1 : 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} className="flex flex-col gap-3">
      <div className="flex items-center gap-2 rounded-md bg-warning/10 px-3 py-2 text-xs text-warning shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
        <EyeOff size={14} className="shrink-0" aria-hidden />
        <span className="text-pretty">
          <b className="font-semibold">Copy it now. You won't see it again.</b> Kild keeps only a hash; if you lose it, rotate the token.
        </span>
      </div>
      <div className="flex items-center gap-2 rounded-md bg-bg/70 p-1.5 pl-3 shadow-[0_0_0_1px_var(--color-line-strong)]">
        <code className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-fg select-all" title={secret}>
          {secret}
        </code>
        <CopyPill text={secret} what="token" onCopied={onCopied} primary />
      </div>
      {extra}
      <div className="flex flex-col gap-2">
        <div className="flex items-center gap-2">
          <span className="text-xs font-medium text-fg-muted">Use it</span>
          <span className="flex-1" />
          <Segmented<Snip>
            size="sm"
            value={snip}
            onChange={setSnip}
            aria-label="Snippet"
            items={[
              { value: "shell", label: "Shell" },
              { value: "curl", label: "curl" },
              { value: "github", label: "GitHub secret" },
            ]}
          />
        </div>
        {/* Fixed height across the three snippets: switching never shifts the dialog. */}
        <CodeBlock code={code} what="snippet" className="min-h-[78px]" />
      </div>
    </motion.div>
  );
}

/**
 * Footer for a dialog showing a secret: Done, or the in-place "close without
 * copying?" question. Controlled, so Escape and the backdrop can ask too
 * (the dialog sets asking instead of closing). `nudge` replays the shake.
 */
export function SecretFooter({ copied, asking, nudge, onAsk, onDone }: { copied: boolean; asking: boolean; nudge: number; onAsk(v: boolean): void; onDone(): void }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false} mode="popLayout">
      {asking && !copied ? (
        <motion.div key="ask" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -6 }} transition={spring} className="w-full">
          <div key={nudge} className={cn("flex w-full items-center gap-2", nudge > 0 && "k-shake")}>
            <ShieldAlert size={14} className="shrink-0 text-warning" aria-hidden />
            <span className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">You haven't copied the token. Without it you'll have to rotate.</span>
            <Button variant="ghost" size="sm" onClick={() => onAsk(false)}>
              Go back
            </Button>
            <Button variant="danger" size="sm" onClick={onDone}>
              Close without copying
            </Button>
          </div>
        </motion.div>
      ) : (
        <motion.div key="done" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -6 }} transition={spring}>
          <Button variant="primary" onClick={() => (copied ? onDone() : onAsk(true))}>
            Done
          </Button>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** State for a dialog that may show a secret. `guardClose` returns true when the dialog may close now. */
export function useSecretGuard() {
  const [copied, setCopied] = useState(false);
  const [asking, setAsking] = useState(false);
  const [nudge, setNudge] = useState(0);
  return {
    copied,
    asking,
    nudge,
    markCopied: () => setCopied(true),
    setAsking: (v: boolean) => {
      setAsking(v);
      if (v) setNudge((n) => n + 1);
    },
    guardClose: (hasSecret: boolean) => {
      if (!hasSecret || copied) return true;
      setAsking(true);
      setNudge((n) => n + 1);
      return false;
    },
  };
}
