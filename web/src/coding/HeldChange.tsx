// A change that waits for a person before its pull request opens (state held,
// D354): why it waits, the agent's words, and every file as it would be
// committed. This is where someone decides whether to trust text a stranger
// may have steered, so all of it is plain text: no Markdown, lines wrap (code
// cannot hide past the right edge) and characters nobody can see are named.
// Why: Trojan Source (https://trojansource.codes/trojan-source.pdf) and
// GlassWorm (https://snyk.io/articles/defending-against-glassworm/) hid code
// from reviewers with them; GitHub asks reviewers to look at workflow files
// first (https://docs.github.com/en/actions/how-tos/manage-workflow-runs/approve-runs-from-forks).
import { ChevronDown, Copy, GitPullRequest, Hand, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { cancelTask, releaseTask } from "./actions";
import type { CodingTask, HeldFile, TaskHold } from "./api";
import { changeId, heldNote, reveal, shownPath, whyHeld } from "./logic";

export function HeldChange({ task }: { task: CodingTask }) {
  const spring = useSpring("gentle");
  // Other files came up in place of the ones being read: for a moment a click on Open was meant for those.
  const pause = useSetting("ui.feedback.hold_confirm");
  const digest = task.state === "held" ? task.hold?.digest : undefined;
  const [settled, setSettled] = useState(digest);
  const fresh = !!digest && digest !== settled;
  useEffect(() => {
    if (!fresh) return;
    const i = setTimeout(() => setSettled(digest), pause);
    return () => clearTimeout(i);
  }, [fresh, digest, pause]);
  return (
    <AnimatePresence initial={false}>
      {task.state === "held" && task.hold && (
        <motion.section
          key="held"
          id={changeId(task)}
          aria-label="A change that waits for you"
          initial={{ opacity: 0, scale: 0.98 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className="flex shrink-0 flex-col gap-3 rounded-lg bg-surface-2 p-3 text-[13px] shadow-[0_0_0_1px_var(--color-line)]"
        >
          <Held task={task} hold={task.hold} fresh={fresh} />
        </motion.section>
      )}
    </AnimatePresence>
  );
}

function Held({ task, hold, fresh }: { task: CodingTask; hold: TaskHold; fresh: boolean }) {
  const note = heldNote(task);
  const cut = hold.files.filter((f) => f.truncated || f.binary).length;
  return (
    <>
      <div className="flex items-start gap-2.5">
        <Hand size={15} aria-hidden className="mt-0.5 shrink-0 text-staged" />
        <div className="flex min-w-0 flex-col gap-1">
          <h3 className="font-medium text-fg">This change needs your OK</h3>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a paragraph that is read out when the reason changes */}
          <p role="status" className="text-pretty break-words text-fg-muted">
            {whyHeld(hold)}
          </p>
          {note && (
            <p role={note.failed ? "alert" : undefined} className={cn("text-pretty break-words", note.failed ? "text-danger" : "text-fg-muted")}>
              <SettingText text={note.text} />
            </p>
          )}
        </div>
      </div>
      {hold.summary?.trim() && (
        <div className="flex flex-col gap-1">
          <h4 className="text-2xs text-fg-subtle">What the agent says about it</h4>
          {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it */}
          <p tabIndex={0} aria-label="The agent's summary" className="max-h-40 overflow-y-auto rounded-md bg-surface px-2.5 py-2 whitespace-pre-wrap text-fg [overflow-wrap:anywhere]">
            <Revealed text={hold.summary.trim()} />
          </p>
        </div>
      )}
      {/* Keyed by the change: new files start as unread ones, not in the old ones' open state. */}
      <ul key={hold.digest} aria-label="Changed files" className="flex flex-col gap-1">
        {hold.files.map((f) => (
          <FileRow key={f.path} f={f} />
        ))}
      </ul>
      <div className="flex flex-wrap items-center justify-end gap-2">
        <span className="min-w-48 flex-1 text-2xs text-pretty text-fg-subtle">
          {cut > 0 ? `${cut} of ${hold.files.length} ${hold.files.length === 1 ? "file is" : "files are"} not shown in full.` : "What opens is the change shown here."}
        </span>
        <Button size="sm" icon={Trash2} onClick={() => void cancelTask(task).catch(() => {})}>
          Drop the change
        </Button>
        <Button size="sm" variant="primary" icon={GitPullRequest} aria-disabled={fresh || undefined} className={cn(fresh && "opacity-45")} onClick={() => (fresh ? undefined : releaseTask(task))}>
          Open pull request
        </Button>
      </div>
    </>
  );
}

/** Copies without repeating the text in the toast: a whole file does not fit there. */
const copyQuietly = (text: string, what: string) => void copyText(text, what).then((ok) => ok && toast({ title: `Copied the ${what}`, tone: "success" }));

function FileRow({ f }: { f: HeldFile }) {
  const [open, setOpen] = useState(!!f.protected); // the ones that need a look are open from the start
  const spring = useSpring("snappy");
  const body = useId();
  const path = shownPath(f.path);
  const { hidden } = reveal(f.content ?? "", 0);
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Hide" : "Show", icon: ChevronDown, onSelect: () => setOpen(!open) },
    { kind: "separator" },
    { kind: "item", label: "Copy path", icon: Copy, onSelect: () => copyQuietly(f.path, "path") },
    { kind: "item", label: "Copy content", icon: Copy, disabled: f.content ? false : "Nothing to copy here", onSelect: () => copyQuietly(f.content!, "content") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the row is a button and the text can be selected
    <li onContextMenu={menu} className="rounded-md bg-surface">
      <button
        type="button"
        onClick={() => setOpen(!open)}
        aria-expanded={open}
        aria-controls={body}
        className="k-ring flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left transition-[background-color] duration-[calc(160ms*var(--k-dur,1))] hover:bg-tint/[0.04]"
      >
        <motion.span initial={false} animate={{ rotate: open ? 0 : -90 }} transition={spring} className="inline-flex shrink-0 text-fg-subtle">
          <ChevronDown size={13} aria-hidden />
        </motion.span>
        <span className="min-w-0 flex-1 font-mono text-[12px] break-all text-fg">{path}</span>
        {hidden > 0 && <Chip className="bg-danger/10 text-danger">{hidden === 1 ? "1 hidden character" : `${hidden} hidden characters`}</Chip>}
        {f.executable && (
          <Chip className="bg-tint/[0.08] text-fg-muted" title="It can be run as a program">
            Executable
          </Chip>
        )}
        {f.protected && (
          <Chip className="bg-staged/10 text-staged" title="It runs in CI or configures Kild (coding.protected_paths)">
            Protected
          </Chip>
        )}
        <span className={cn("shrink-0 font-mono text-2xs tabular-nums", f.deleted ? "text-danger" : "text-fg-subtle")}>{f.deleted ? "deleted" : bytes(f.size)}</span>
      </button>
      <div id={body}>
        <AnimatePresence initial={false}>
          {open && (
            <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              <Content f={f} path={path} />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </li>
  );
}

function Content({ f, path }: { f: HeldFile; path: string }) {
  const says = f.deleted
    ? "The pull request deletes this file."
    : f.content
      ? f.truncated && `Only the beginning is shown: the file has ${bytes(f.size)}, and coding.hold.preview_bytes limits what is kept to read here.`
      : f.binary
        ? `Not shown: it is a binary file (${bytes(f.size)}). Look at it in the pull request before you merge.`
      : f.truncated
        ? `Not shown (${bytes(f.size)}): it is past what coding.hold.preview_bytes keeps to read here. Look at it in the pull request before you merge.`
        : f.size > 0
          ? "Its content is not loaded. Reload the page to read it before you open the pull request."
          : "This file is empty.";
  return (
    <div className="flex flex-col gap-1.5 px-2.5 pb-2.5">
      {f.content && (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it
        <pre dir="ltr" tabIndex={0} aria-label={path} className="max-h-96 overflow-y-auto rounded-md bg-canvas px-2.5 py-2 font-mono text-[12px] leading-[1.5] whitespace-pre-wrap text-fg [overflow-wrap:anywhere]">
          <Revealed text={f.content} />
        </pre>
      )}
      {says && (
        <p className="text-2xs text-pretty text-fg-muted">
          <SettingText text={says} />
        </p>
      )}
    </div>
  );
}

// shortcut: a constant, not a setting (settings/defs.gen.ts is generated elsewhere); make it one if someone needs more.
const MAX_MARKS = 200;

function Revealed({ text }: { text: string }) {
  const { parts, unmarked } = reveal(text, MAX_MARKS);
  return (
    <>
      {parts.map((s, i) =>
        i % 2 ? (
          <mark key={i} title="A character you cannot see, or one that changes the order of the text" className="mx-px rounded-[3px] bg-danger/15 px-0.5 text-[10px] text-danger">
            {s}
          </mark>
        ) : (
          s
        ),
      )}
      {unmarked > 0 && (
        <span className="mt-1.5 block font-sans text-2xs text-danger">
          {unmarked} more hidden {unmarked === 1 ? "character is" : "characters are"} in this text and not marked. Do not trust it without looking at its bytes.
        </span>
      )}
    </>
  );
}

const Chip = ({ className, title, children }: { className: string; title?: string; children: ReactNode }) => (
  <span title={title} className={cn("shrink-0 rounded-full px-1.5 py-px text-2xs", className)}>
    {children}
  </span>
);
