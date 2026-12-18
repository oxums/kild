// The "certificate isn't trusted yet" hint on a local-CA domain row (D125,
// logic in ./local-ca.ts). The chip lives in the row's fixed-height meta line,
// so it springs in without moving anything; the panel opens only when asked
// (the chip or the row's "Trust certificate…"), like the DNS records panel.
import { Download, ExternalLink, RefreshCw, ShieldAlert, ShieldCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { CopyButton } from "@/panel/CopyButton";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, buttonVariants } from "@/ui/button";
import { FitSegmented } from "@/ui/segmented";
import { Tip } from "@/ui/tooltip";
import { CA_FILE, INSTALL, osGuess, type LocalCa, type TrustOs } from "./local-ca";

const NOT_TRUSTED = "This certificate isn't trusted yet (or the domain didn't answer over HTTPS)";

/** "· Not trusted yet" in the row's meta line; renders nothing unless show. */
export function TrustChip({ show, open, onToggle }: { show: boolean; open: boolean; onToggle: () => void }) {
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.span
          key="trust"
          className="flex min-w-0 items-center gap-1"
          initial={{ opacity: 0, scale: reduce ? 1 : 0.9, filter: "blur(2px)" }}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.9, transition: { duration: 0.12 } }}
          transition={bouncy}
          style={{ transformOrigin: "left center" }}
        >
          <span>·</span>
          <Tip content={`${NOT_TRUSTED}. Click for the certificate and the command that trusts it.`}>
            <button type="button" aria-expanded={open} onClick={onToggle} className="flex min-w-0 items-center gap-1 rounded-xs text-warning hover:underline k-ring">
              <ShieldAlert size={11} aria-hidden className="shrink-0" />
              <span className="truncate">Not trusted yet</span>
            </button>
          </Tip>
        </motion.span>
      )}
    </AnimatePresence>
  );
}

/** The panel: the verdict, Download, Check again, plain HTTP, the per-OS command and the fingerprint. */
/** onCheck returns the probe's promise: the button's fill spinner shows only after ui.feedback.spinner_delay. */
export function TrustPanel({ host, ca, trusted, plainHttp, onCheck, onClose }: { host: string; ca: LocalCa; trusted: boolean | undefined; plainHttp: boolean; onCheck: () => Promise<unknown>; onClose: () => void }) {
  const [os, setOs] = useState<TrustOs>(() => osGuess());
  const how = INSTALL.find((x) => x.os === os) ?? INSTALL[0]!;
  const spring = useSpring("snappy");
  const verdict = trusted === undefined ? "Checking whether this browser trusts it…" : trusted ? "This browser trusts it." : `${NOT_TRUSTED}.`;
  return (
    <div className="mt-1.5 flex flex-col gap-1.5 rounded-xs bg-bg/60 p-2 text-2xs">
      <output aria-live="polite" className={cn("flex items-center gap-1.5 text-xs transition-[color] duration-200", trusted ? "text-live" : trusted === false ? "text-warning" : "text-fg-subtle")}>
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={String(trusted)} className="grid place-items-center" initial={{ scale: 0.6, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.6, opacity: 0 }} transition={spring}>
            {trusted ? <ShieldCheck size={13} aria-hidden /> : <ShieldAlert size={13} aria-hidden />}
          </motion.span>
        </AnimatePresence>
        <span className="min-w-0">{verdict}</span>
      </output>
      <p className="text-fg-subtle">
        <span className="font-mono text-fg-muted">{host}</span> has a certificate from Kild's local CA. Trust the CA once on this device and every local domain is trusted; restart the browser after.
      </p>
      <span className="flex flex-wrap items-center gap-1">
        <a href={ca.certificateUrl} download={CA_FILE} className={buttonVariants({ variant: "secondary", size: "xs" })}>
          <Download aria-hidden strokeWidth={1.9} />
          Download {CA_FILE}
        </a>
        <Button size="xs" variant="ghost" icon={RefreshCw} onClick={onCheck} title="Probe the domain over HTTPS again">
          Check again
        </Button>
        {plainHttp && (
          <Tip content="Also served over plain HTTP: browsers treat http://*.localhost as a secure context, so no certificate is needed.">
            <a href={`http://${host}`} target="_blank" rel="noreferrer" className={buttonVariants({ variant: "ghost", size: "xs" })}>
              <ExternalLink aria-hidden strokeWidth={1.9} />
              Open over HTTP
            </a>
          </Tip>
        )}
        <Button size="xs" variant="ghost" icon={X} onClick={onClose} className="ml-auto">
          Close
        </Button>
      </span>
      <FitSegmented aria-label="Your system" value={os} onChange={setOs} items={INSTALL.map((x) => ({ value: x.os, label: x.label }))} />
      <span className="flex h-7 items-center gap-1 rounded-xs bg-surface-2 pl-2 shadow-[0_0_0_1px_var(--color-line)]">
        <span className="min-w-0 flex-1 truncate font-mono text-fg select-all" title={how.command}>
          {how.command}
        </span>
        <CopyButton text={how.command} what={os === "firefox" ? "setting name" : "command"} />
      </span>
      {/* Three lines reserved, so switching systems never moves the fingerprint below. */}
      <p className="min-h-12 text-fg-subtle">{how.note}</p>
      {ca.sha256 && (
        <span className="flex h-6 items-center gap-1.5">
          <span className="shrink-0 text-fg-subtle">SHA-256</span>
          <span className="min-w-0 flex-1 truncate font-mono text-fg-muted select-all" title={`Check that the certificate you install has this fingerprint: ${ca.sha256}`}>
            {ca.sha256}
          </span>
          <CopyButton text={ca.sha256} what="fingerprint" />
        </span>
      )}
    </div>
  );
}
