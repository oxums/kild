// The master key's recovery code, shown at setup and in Settings › Security.
//
// Patterns: GitHub's 2FA recovery codes (Download / Copy side by side, "keep
// them somewhere safe"), 1Password's Emergency Kit (a file to keep offline,
// with instructions inside), Apple's recovery key (Apple can't give it back:
// say so plainly). The code is chunked into groups of four in JetBrains Mono
// (NN/g, "How Chunking Helps Content Processing"); base32 has no 0/1/8/9, so
// nothing reads as O/I/B. Selecting and copying the grid copies the exact code.
import type { RecoveryKey } from "@/api/types";
import { Check, Copy, Download, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ClipboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { toast } from "@/ui/toast";

/** Saves the recovery file (RecoveryKey.text) as a .txt download. */
export function downloadRecoveryKey(rk: RecoveryKey) {
  const url = URL.createObjectURL(new Blob([rk.text], { type: "text/plain;charset=utf-8" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = rk.fileName;
  document.body.append(a);
  a.click();
  a.remove();
  // Revoked on the next tick: some browsers start the download asynchronously.
  setTimeout(() => URL.revokeObjectURL(url));
}

export function RecoveryCode({ rk, className }: { rk: RecoveryKey; className?: string }) {
  const cols = useSetting("ui.security.code_columns");
  const stagger = useSetting("ui.security.code_stagger") / 1000;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const groups = rk.code.split("-");
  const onCopy = (e: ClipboardEvent) => {
    e.preventDefault();
    e.clipboardData.setData("text/plain", rk.code);
  };
  return (
    <div className={cn("flex flex-col gap-2.5", className)}>
      <fieldset
        onCopy={onCopy}
        aria-label={`Recovery key ${rk.code.split("").join(" ")}`}
        className="grid justify-center gap-x-2 gap-y-1.5 rounded-lg bg-canvas/70 px-4 py-3.5 shadow-[inset_0_0_0_1px_var(--color-line)]"
        style={{ gridTemplateColumns: `repeat(${cols}, max-content)` }}
      >
        {groups.map((g, i) => (
          <motion.span
            key={`${rk.keyId}-${i}`}
            aria-hidden
            initial={stagger ? { opacity: 0, y: reduce ? 0 : 4, filter: reduce ? "none" : "blur(3px)" } : false}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            transition={{ ...spring, delay: i * stagger }}
            className="rounded-[5px] px-1 font-mono text-[15px] leading-6 font-medium tracking-[0.08em] text-fg selection:bg-accent/30"
          >
            {g}
          </motion.span>
        ))}
      </fieldset>
      <div className="flex gap-2">
        <FlipButton icon={Download} label="Download .txt" done="Downloaded" onClick={() => downloadRecoveryKey(rk)} />
        <FlipButton
          icon={Copy}
          label="Copy"
          done="Copied"
          onClick={async () => {
            try {
              await navigator.clipboard.writeText(rk.code);
            } catch {
              toast({ title: "Couldn't copy the recovery key", description: "The browser blocked clipboard access. Download it instead.", tone: "danger" });
              return false;
            }
          }}
        />
      </div>
      <p className="text-2xs text-fg-subtle">
        Key id <span className="font-mono text-fg-muted">{rk.keyId}</span>
      </p>
    </div>
  );
}

/** A button whose icon morphs to a check for ui.feedback.copied_duration after it worked (blur crossfade, fixed width: no shift). */
function FlipButton({ icon: Icon, label, done, onClick }: { icon: LucideIcon; label: string; done: string; onClick: () => void | Promise<boolean | void> }) {
  const [ok, setOk] = useState(0);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    if (!ok) return;
    const t = setTimeout(() => setOk(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [ok]);
  const hidden = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <Button
      variant="secondary"
      className={cn("flex-1", ok > 0 && "text-live")}
      onClick={async () => {
        if ((await onClick()) !== false) setOk((n) => n + 1);
      }}
    >
      <span className="relative grid size-4 place-items-center">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={ok ? "ok" : "idle"} initial={hidden} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hidden} transition={spring} className="grid place-items-center">
            {ok ? <Check aria-hidden strokeWidth={2.5} /> : <Icon aria-hidden strokeWidth={1.9} />}
          </motion.span>
        </AnimatePresence>
      </span>
      {/* Both labels share one grid cell, so the width never changes. */}
      <span className="grid">
        <span aria-hidden={ok > 0} className={cn("col-start-1 row-start-1 transition-opacity duration-150", ok && "opacity-0")}>
          {label}
        </span>
        <span aria-hidden={!ok} className={cn("col-start-1 row-start-1 transition-opacity duration-150", !ok && "opacity-0")}>
          {done}
        </span>
      </span>
    </Button>
  );
}

/** "I saved it": required before leaving a freshly shown key. A spring-checked box over a real checkbox. */
export function SavedCheck({ checked, onChange, shake = 0 }: { checked: boolean; onChange(v: boolean): void; shake?: number }) {
  const spring = useSpring("bouncy");
  return (
    <label key={shake} className={cn("group/check flex cursor-default items-start gap-2.5 rounded-md px-1 py-1 text-[13px] text-fg select-none", shake > 0 && "k-shake")}>
      <input type="checkbox" className="peer sr-only" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      <span
        aria-hidden
        className={cn(
          "mt-px grid size-4 shrink-0 place-items-center rounded-[5px] transition-[background-color,box-shadow,scale] duration-150 ease-out group-active/check:scale-90",
          "peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
          checked ? "bg-live text-bg shadow-none" : "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line-strong)]",
        )}
      >
        <motion.span initial={false} animate={checked ? { scale: 1, opacity: 1 } : { scale: 0.4, opacity: 0 }} transition={spring} className="grid place-items-center">
          <Check size={11} strokeWidth={3.2} />
        </motion.span>
      </span>
      <span className="text-pretty">I saved my recovery key somewhere safe</span>
    </label>
  );
}
