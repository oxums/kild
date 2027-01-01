// Code that uses a connection string: one tab per client, reading environment
// variables only (Neon's and Upstash's connect panels), with a copy button.
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { useChoice } from "@/lib/choice";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { Switch } from "@/ui/switch";
import { Tabs } from "@/ui/tabs";
import { DEFAULT_NAMES, LANGS, SQS_NAMES, snippet, type CompatKind, type Lang, type Names } from "./logic";

function Code({ kind, names, fifo, queue, outside, className }: { kind: CompatKind; names: Names; fifo: boolean; queue?: string; outside?: boolean; className: string }) {
  const [lang, setLang] = useChoice<Lang>(`${kind}-client`, LANGS[kind].map((l) => l.value), "node");
  const spring = useSpring("snappy");
  const code = snippet(kind, lang, { names, fifo, queue, outside });
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <Tabs<Lang> aria-label="Client" value={lang} onChange={setLang} items={LANGS[kind]} className="overflow-x-auto [scrollbar-width:none]" />
      <div className="relative">
        {/* One height for every tab, so switching never moves what is below. */}
        <pre className={`overflow-auto rounded-md bg-canvas p-3 pr-10 font-mono text-2xs leading-5 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin] ${className}`}>
          <AnimatePresence initial={false} mode="popLayout">
            <motion.code key={lang} className="block" initial={{ opacity: 0, filter: "blur(2px)" }} animate={{ opacity: 1, filter: "blur(0px)" }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring}>
              {code}
            </motion.code>
          </AnimatePresence>
        </pre>
        <CopyButton text={code} what="snippet" className="absolute top-2 right-2" />
      </div>
    </div>
  );
}

export function Snippets({ kind, fifo, queue, isPublic }: { kind: CompatKind; fifo: boolean; queue?: string; isPublic: boolean }) {
  const [own, setOwn] = useState(false);
  const [outside, setOutside] = useState(false);
  const id = useId();
  return (
    <div className="flex flex-col gap-2">
      <div className="flex h-6 items-center gap-2">
        <h4 className="flex-1 text-xs font-medium text-fg-muted">Snippets</h4>
        {kind === "kv" && isPublic && (
          <>
            <label htmlFor={id} className="text-2xs text-fg-subtle">
              For a client outside
            </label>
            <Switch id={id} checked={outside} onCheckedChange={setOutside} />
          </>
        )}
        {kind === "queue" && (
          <>
            <label htmlFor={id} className="text-2xs text-fg-subtle">
              The service also uses a bucket
            </label>
            <Switch id={id} checked={own} onCheckedChange={setOwn} />
          </>
        )}
      </div>
      <Code kind={kind} names={own ? SQS_NAMES : DEFAULT_NAMES[kind]} fifo={fifo} queue={queue} outside={outside && isPublic} className={kind === "kv" ? "h-44" : "h-60"} />
    </div>
  );
}

/** The question before a queue's key pair goes beside other AWS keys: which names it gets and the code that passes them. */
export function ExplicitNote({ service, names, fifo, queue }: { service: string; names: Names; fifo: boolean; queue: string }) {
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <p>
        {service} has AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY from a bucket or of its own, and they stay as they are. The queue's pair is added as <span className="font-mono text-xs text-fg">{names.keyId}</span> and{" "}
        <span className="font-mono text-xs text-fg">{names.secret}</span>, which SDKs do not find by themselves: pass them in the code.
      </p>
      <Code kind="queue" names={names} fifo={fifo} queue={queue} className="h-52" />
    </div>
  );
}
