// One command of a "How to fix" card (D399): the command with its copy button,
// and for the ones that only look at a machine a second line that runs it
// there. The line keeps its height from the first frame on, so what happens in
// it (run, stop, the output's one line, why it can't) moves nothing. The whole
// output opens in a dialog. Every command also takes a paste, for machines and
// commands Kild does not run.
//
// Patterns: one line of output with the rest a click away (GitHub Actions'
// step rows, Warp's blocks); say where and as whom something runs before it
// runs, and confirm root once with the exact command (macOS's authorization
// dialog); a reason beside a missing action instead of a hidden one.
import { Popover } from "@base-ui/react/popover";
import { useQuery } from "@tanstack/react-query";
import { ClipboardPaste, Copy, Download, Eraser, Info, Play, RotateCw, ScanText, Square, Terminal, TriangleAlert, WrapText, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { sessionQuery } from "@/api/queries";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useLate } from "@/lib/late";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { downloadText } from "@/screens/doctor-api";
import { CopyButton, popupClass } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Textarea } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerFill } from "@/ui/spinners";
import { Truncated } from "@/ui/tooltip";
import { useChecks, type FixChecks, type FixMachine, type FixOutput, type FixPlace } from "./api";
import { useKeepFocus } from "./keep-focus";
import { FIX_HELP, type FixCommand } from "./logic";
import { confirmed, forget, paste, refuse, run, stop, textOf, useRun } from "./runs";

/** Why a machine's checks can't run, in the words that fit the line. The server's sentence is in the popover. */
const cantRun: Record<string, (name: string) => string> = {
  checks_off: () => "Checks are turned off",
  unknown_machine: () => "It is not known where this failed",
  node_not_found: () => "The machine was removed",
  node_unreachable: (name) => `${name} is not reachable`,
  no_agent: () => "No kild agent runs here",
};

/** `at`: the machine it is about; without one there is only copy. `name`: what that machine is called, when that is known already. */
export function Command({ c, at, name }: { c: FixCommand; at?: FixPlace; name?: string }) {
  const role = useQuery(sessionQuery).data?.user.role;
  // Everybody else has copy and paste, as for a command Kild does not run.
  const mine = !!at && !!c.check && !!role && role !== "user";
  const checks = useChecks(at, mine);
  const machine = checks.data?.machine;
  const where = machine?.name ?? name ?? "the machine";
  const can = mine && (checks.isError || !!machine?.canRun); // not known: the run says why
  const r = useRun(at, c.command);
  const [view, setView] = useState(false);
  const [pasting, setPasting] = useState(false);

  const start = async () => {
    if (!at) return;
    const ask = getSetting("ui.fixes.confirm_root");
    if (c.root && ask !== "never" && !(ask === "first" && confirmed.has(c.check!))) {
      // What exactly runs as root is the server's to say, not this page's.
      const list = checks.data ?? (await checks.refetch()).data;
      const exact = list?.checks.find((x) => x.id === c.check);
      if (!exact)
        return refuse(at, c, { title: "Nothing was run", detail: "Kild could not look up what exactly this check runs as root, so it did not start it. Try again, or run the command yourself and paste what it prints." });
      if (!(await confirmRoot(exact, c.port, where, ask === "first"))) return;
    }
    await run(at, c);
  };
  const label = r?.out && !r.out.pasted ? "Run again" : `${c.root ? "Run as root on" : "Run on"} ${where}`;
  const menu = useContextMenu((): MenuEntry[] => [
    ...(at
      ? ([
          r?.ctl
            ? { kind: "item", label: "Stop", icon: Square, onSelect: () => stop(at, c) }
            : { kind: "item", label, icon: r?.out ? RotateCw : Play, disabled: !can && whyNot(c, mine, machine), onSelect: () => void start() },
          { kind: "item", label: "Paste what it printed…", icon: ClipboardPaste, onSelect: () => setPasting(true) },
          { kind: "item", label: "View the output", icon: ScanText, disabled: !r?.out && "Nothing ran yet, and nothing was pasted", onSelect: () => setView(true) },
          { kind: "separator" },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: "Copy the command", icon: Copy, onSelect: () => void copy(c.command, "the command") },
    ...(at
      ? ([
          { kind: "item", label: "Copy the output", disabled: !r?.out && "There is no output yet", onSelect: () => void copy(textOf(r!.out!), "the output") },
          { kind: "item", label: "Remove the output", icon: Eraser, disabled: !r?.out && "There is no output yet", onSelect: () => forget(at, c) },
        ] satisfies MenuEntry[])
      : []),
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu repeats what the buttons do
    <div onContextMenu={menu} className="overflow-hidden rounded-md bg-canvas/70 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-0.5 py-1 pr-1 pl-2.5">
        <code className="min-w-0 flex-1 py-0.5 pr-1 font-mono text-[11.5px] leading-[18px] [overflow-wrap:anywhere] whitespace-pre-wrap text-fg select-text">{c.command}</code>
        {at && <IconButton label="Paste what it printed" icon={ClipboardPaste} size="icon-sm" className="size-6 text-fg-subtle" onClick={() => setPasting(true)} />}
        <CopyButton text={c.command} label="Copy the command" />
      </div>
      {at && <Strip mine={mine} settled={!mine || !checks.isPending} machine={machine} name={where} label={label} r={r} start={() => void start()} can={can} stop={() => stop(at, c)} onView={() => setView(true)} onPaste={() => setPasting(true)} />}
      {at && (
        <>
          <OutputDialog open={view && !!r?.out} onOpenChange={setView} c={c} out={r?.out} />
          <PasteDialog open={pasting} onOpenChange={setPasting} c={c} at={at} name={machine?.name ?? name} />
        </>
      )}
    </div>
  );
}

function whyNot(c: FixCommand, mine: boolean, m: FixMachine | undefined): string {
  if (!c.check) return `Kild does not run this one${c.manual ? `: ${c.manual}` : ""}`;
  if (!mine) return "Only admins of this Kild can run it";
  return m?.why ?? "Still looking up the machine";
}

/** The second line. Its height never changes; it is there for a check, and for any command once something was pasted. */
function Strip({
  mine,
  settled,
  machine,
  name,
  label,
  r,
  can,
  start,
  stop: end,
  onView,
  onPaste,
}: {
  mine: boolean;
  settled: boolean;
  machine?: FixMachine;
  name: string;
  label: string;
  r: ReturnType<typeof useRun>;
  can: boolean;
  start(): void;
  stop(): void;
  onView(): void;
  onPaste(): void;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const late = useLate(!!r?.ctl);
  const out = r?.out;
  const phase = late ? "running" : r?.error && !r.ctl ? "failed" : out ? "done" : !settled ? "" : can ? "idle" : "blocked";
  const key = `${phase} ${out?.at ?? ""}`;
  const keep = useKeepFocus(key);
  const shown = mine || !!r;
  const again = can && (
    <IconButton label={r?.error ? "Try again" : label} icon={RotateCw} size="icon-sm" className="size-6 text-fg-subtle" onClick={start} />
  );
  const pasteIt = (
    <Button size="xs" variant="ghost" icon={ClipboardPaste} className="ml-auto" onClick={onPaste}>
      Paste its output
    </Button>
  );
  return (
    <AnimatePresence initial={false}>
      {shown && (
        <motion.div initial={{ height: 0 }} animate={{ height: 32 }} exit={{ height: 0 }} transition={reduce ? { duration: 0 } : spring}>
          <div {...keep} aria-live="polite" className="relative h-8 overflow-hidden border-t border-line text-xs">
            <AnimatePresence initial={false}>
              <motion.div
                key={key}
                data-phase={key}
                initial={{ opacity: 0, y: reduce ? 0 : 10 }}
                animate={{ opacity: 1, y: 0 }}
                exit={{ opacity: 0, y: reduce ? 0 : -10, transition: { duration: 0.12 } }}
                transition={spring}
                className="absolute inset-0 flex items-center gap-1 pr-1 pl-1.5"
              >
                {phase === "idle" && (
                  <Button size="xs" variant="ghost" icon={Play} aria-busy={!!r?.ctl || undefined} onClick={start}>
                    <span className="max-w-[min(26rem,56vw)] truncate">{label}</span>
                  </Button>
                )}
                {phase === "running" && (
                  <>
                    <SpinnerFill size={13} className="ml-1 shrink-0 text-fg-muted" />
                    <span className="min-w-0 flex-1 truncate pl-1 text-fg-muted">Running on {name}</span>
                    <Button size="xs" variant="ghost" icon={Square} onClick={end}>
                      Stop
                    </Button>
                  </>
                )}
                {phase === "blocked" && (
                  <>
                    <Reason icon={Info} short={(cantRun[machine?.code ?? ""] ?? (() => "It can't run here now"))(name)} detail={machine?.why} />
                    {pasteIt}
                  </>
                )}
                {phase === "failed" && (
                  <>
                    <Reason icon={TriangleAlert} tone="text-danger" short={r!.error!.title} detail={r!.error!.detail} />
                    {pasteIt}
                    {again}
                  </>
                )}
                {phase === "done" && out && (
                  <>
                    <Printed out={out} />
                    {!!out.exitCode && (
                      <span className="shrink-0 rounded-full bg-warning/12 px-1.5 text-2xs leading-4 text-warning tabular">{out.timedOut ? "took too long" : `exit code ${out.exitCode}`}</span>
                    )}
                    <Button size="xs" variant="ghost" onClick={onView}>
                      View
                    </Button>
                    {again}
                  </>
                )}
              </motion.div>
            </AnimatePresence>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** The one line of an output that matters. */
function Printed({ out }: { out: FixOutput }) {
  if (out.missing && !out.output) return <Reason icon={TriangleAlert} tone="text-warning" short={`${out.missing.split(" is not installed")[0]} is not installed`} detail={out.missing} grow />;
  const Icon = out.pasted ? ClipboardPaste : Terminal;
  return (
    <>
      <span title={origin(out)} className="ml-1 shrink-0 text-fg-subtle">
        <Icon size={12} aria-hidden />
        <span className="sr-only">{origin(out)}</span>
      </span>
      <Truncated className={cn("min-w-0 flex-1 px-1 select-text", out.output ? "font-mono text-[11.5px] text-fg" : "text-fg-muted")}>{out.line || "It printed nothing"}</Truncated>
    </>
  );
}

const origin = (out: FixOutput) => (out.pasted ? `Pasted ${ago(out.at)}` : `Ran on ${out.nodeName ?? "the machine"} ${ago(out.at)}`);

/** A few words, and the whole reason with its fix on hover, focus or a tap. */
function Reason({ icon: Icon, tone = "text-fg-subtle", short, detail, grow }: { icon: LucideIcon; tone?: string; short: string; detail?: string; grow?: boolean }) {
  const delay = useSetting("ui.feedback.tooltip_delay");
  return (
    <Popover.Root>
      <Popover.Trigger
        openOnHover
        delay={delay}
        closeDelay={120}
        render={
          <button
            type="button"
            className={cn("k-ring flex h-6 min-w-0 cursor-default items-center gap-1.5 rounded-xs px-1 text-left text-fg-muted transition-colors duration-150 hover:text-fg data-popup-open:text-fg", grow && "flex-1")}
          />
        }
      >
        <Icon size={12} aria-hidden className={cn("shrink-0", tone)} />
        <span className="truncate underline decoration-fg-subtle/50 decoration-dotted underline-offset-[3px]">{short}</span>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="top" align="start" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup className={cn(popupClass, "w-80 max-w-[calc(100vw-24px)] text-xs text-pretty text-fg-muted select-text")}>
            <p className="mb-1 font-medium text-fg">{short}</p>
            <SettingText text={detail} />
            <p className="mt-1.5">
              <DocsLink href={FIX_HELP}>Troubleshooting</DocsLink>
            </p>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

const mono = "overflow-auto overscroll-contain rounded-md bg-canvas/70 font-mono text-[11.5px] leading-[17px] text-fg shadow-[inset_0_0_0_1px_var(--color-line)] select-text";

/** Everything it printed. */
function OutputDialog({ open, onOpenChange, c, out: now }: { open: boolean; onOpenChange(o: boolean): void; c: FixCommand; out?: FixOutput }) {
  const [out, setOut] = useState(now);
  if (now && now !== out) setOut(now); // the last one stays while the dialog closes
  const text = out ? textOf(out) : "";
  const wrap = useSetting("ui.logs.wrap"); // as in the logs
  const save = () => downloadText(text, `${c.check ?? "output"}.txt`);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy the output", icon: Copy, onSelect: () => void copy(text, "the output") },
    { kind: "item", label: "Copy the command", onSelect: () => void copy(c.command, "the command") },
    { kind: "separator" },
    { kind: "item", label: "Wrap long lines", icon: WrapText, checked: wrap, onSelect: () => void writeSetting("ui.logs.wrap", !wrap) },
    { kind: "item", label: "Save as a file", icon: Download, onSelect: save },
  ]);
  if (!out) return null;
  const notes = [
    out.timedOut && "It took too long and was ended (fixes.checks.timeout). This is what it printed until then.",
    !!out.exitCode && !out.timedOut && `It ended with exit code ${out.exitCode}, which usually means that it failed.`,
    out.output && out.missing,
    out.truncated && `There was more. The rest was cut (${out.pasted ? "fixes.paste.max_bytes" : "fixes.checks.max_output_bytes"}).`,
    !!out.masked && (out.masked === 1 ? "One secret in it is masked." : `${out.masked} secrets in it are masked.`),
  ].filter((x): x is string => !!x);
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="lg"
      title="What it printed"
      description={
        <>
          <code className="font-mono text-xs [overflow-wrap:anywhere] text-fg select-text">{c.command}</code>
          <span className="mt-0.5 block text-xs text-fg-subtle">
            {origin(out)}
            {!out.pasted && c.root && ", as root"}
          </span>
        </>
      }
      footer={
        <>
          <Button size="sm" variant="ghost" icon={Download} onClick={save}>
            Save as a file
          </Button>
          <Button size="sm" variant="primary" icon={Copy} onClick={() => copy(text, "the output")}>
            Copy
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-2">
        {notes.map((n) => (
          <p key={n} className="flex gap-1.5 text-xs text-pretty text-fg-muted">
            <Info size={12} aria-hidden className="mt-0.5 shrink-0 text-warning" />
            <span className="min-w-0">
              <SettingText text={n} />
            </span>
          </p>
        ))}
        {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex, jsx-a11y/no-noninteractive-element-interactions -- it scrolls, so the keyboard has to reach it */}
        <pre tabIndex={0} aria-label="Output" onContextMenu={menu} className={cn(mono, "k-ring max-h-[56vh] min-h-24 p-3", wrap ? "[overflow-wrap:anywhere] whitespace-pre-wrap" : "whitespace-pre")}>
          {text}
        </pre>
      </div>
    </Dialog>
  );
}

/** For a command Kild does not run, or a machine it can't reach. */
function PasteDialog({ open, onOpenChange, c, at, name }: { open: boolean; onOpenChange(o: boolean): void; c: FixCommand; at: FixPlace; name?: string }) {
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  const field = useRef<HTMLTextAreaElement>(null);
  const close = (o: boolean) => {
    onOpenChange(o);
    if (!o) setError("");
  };
  const use = async () => {
    try {
      await paste(at, c, text);
      setText("");
      close(false);
    } catch (e) {
      setError(errText(e));
      field.current?.focus();
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={close}
      size="lg"
      initialFocus={field}
      title="Paste what it printed"
      description={`Run this ${!c.check ? "yourself" : name ? `on ${name}` : "on the machine where it failed"}, then select everything it prints and paste it here.`}
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={() => close(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" disabled={!text.trim()} onClick={use}>
            Use this output
          </Button>
        </>
      }
    >
      <div className="mb-2.5 flex items-start gap-1.5 rounded-md bg-canvas/70 py-1 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className="max-h-24 min-w-0 flex-1 overflow-y-auto py-0.5 font-mono text-[11.5px] leading-[18px] [overflow-wrap:anywhere] whitespace-pre-wrap text-fg select-text">{c.command}</code>
        <CopyButton text={c.command} label="Copy the command" />
      </div>
      <Textarea
        ref={field}
        mono
        aria-label="What the command printed"
        aria-invalid={!!error || undefined}
        value={text}
        onChange={(e) => {
          setText(e.target.value);
          setError("");
        }}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.ctrlKey || e.metaKey) && text.trim()) void use();
        }}
        spellCheck={false}
        placeholder="Paste here"
        className="field-sizing-fixed h-[min(34vh,260px)] leading-[17px]"
      />
      {/* Two lines, so that an error moves nothing. */}
      <p role={error ? "alert" : undefined} className={cn("mt-2 min-h-8 text-xs leading-4 text-pretty", error ? "text-danger" : "text-fg-subtle")}>
        <SettingText text={error || "It is treated as your own text: secrets Kild knows are masked, and it is kept in this browser tab only, until you ask the assistant about it."} />
      </p>
    </Dialog>
  );
}

/** Before something runs as root: what exactly, once per check (ui.fixes.confirm_root). */
async function confirmRoot(check: FixChecks["checks"][number], port: string | undefined, where: string, once: boolean): Promise<boolean> {
  const yes = await confirm({
    title: `Run this as root on ${where}?`,
    confirmLabel: "Run as root",
    body: (
      <div className="flex flex-col gap-2.5">
        <pre className={cn(mono, "px-2.5 py-2 [overflow-wrap:anywhere] whitespace-pre-wrap")}>{check.commands.map((x) => x.replace("{1}", port ?? "")).join("\n")}</pre>
        <p>
          The kild agent on that machine runs {check.oneOf ? "the one of these that fits it, which depends on where it keeps its logs" : "exactly this"}. It only reads: nothing is installed or changed. The run is noted in the audit log.
        </p>
        {once && (
          <p className="text-xs text-fg-subtle">
            <SettingText text="You are asked once for each command (ui.fixes.confirm_root)." />
          </p>
        )}
      </div>
    ),
  });
  if (yes) confirmed.add(check.id);
  return yes;
}
