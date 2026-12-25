// Presence for staged work (Figma/Google Docs-style avatar stack): who else
// has a draft in this environment. Each user stages into their own draft, so
// the canvas bar's count is yours alone; this tells you a teammate's deploy
// may soon change the same services. Hidden when nobody else has a draft.
import { UserRound } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useOtherDrafts, type OtherDraft } from "@/api/queries";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Tip } from "@/ui/tooltip";

const MAX_FACES = 3;

export function draftLine(d: OtherDraft): string {
  const who = d.author?.name.split(/\s+/)[0] || "A teammate";
  const tool = d.authorId.startsWith("iac:") ? "'s Terraform" : ""; // what it asks an approval for, apart from what they stage here; also my own
  return `${who}${tool} has ${d.count} staged ${d.count === 1 ? "change" : "changes"}`;
}

/** The author's avatar, else their initials on their colour (both from the server). */
function Face({ d }: { d: OtherDraft }) {
  const a = d.author;
  return (
    <span
      aria-hidden
      className="grid size-5 shrink-0 place-items-center overflow-hidden rounded-full bg-fg-subtle text-[9px] font-semibold text-bg shadow-[0_0_0_2px_var(--color-overlay)]"
      style={a?.color ? { background: a.color } : undefined}
    >
      {a?.avatarUrl ? (
        <img src={a.avatarUrl} alt="" width={20} height={20} className="size-5 object-cover" />
      ) : a?.initials ? (
        a.initials
      ) : (
        <UserRound size={11} aria-hidden />
      )}
    </span>
  );
}

/** Drop into the canvas bar: an animated divider + avatar stack whose tooltip names each draft. */
export function DraftPresence({ envId }: { envId: string }) {
  const drafts = useOtherDrafts(envId);
  const on = useSetting("ui.drafts.presence");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const shown = on ? drafts : [];
  const label = shown.map(draftLine).join(". ");

  return (
    <AnimatePresence initial={false}>
      {shown.length > 0 && (
        <motion.div
          key="presence"
          className="flex items-center overflow-hidden"
          initial={{ width: 0, opacity: 0 }}
          animate={{ width: "auto", opacity: 1 }}
          exit={{ width: 0, opacity: 0, transition: { ...spring, bounce: 0 } }}
          transition={spring}
        >
          <span aria-hidden className="mx-1 h-4 w-px shrink-0 bg-line-strong" />
          <Tip
            content={
              <span className="flex flex-col gap-0.5">
                {shown.map((d) => (
                  <span key={d.authorId}>{draftLine(d)}</span>
                ))}
              </span>
            }
          >
            <span className="flex items-center px-1.5">
              <span className="sr-only">{label}</span>
              <AnimatePresence initial={false} mode="popLayout">
                {shown.slice(0, MAX_FACES).map((d) => (
                  <motion.span
                    key={d.authorId}
                    layout={!reduce}
                    initial={{ scale: 0.6, opacity: 0 }}
                    animate={{ scale: 1, opacity: 1 }}
                    exit={{ scale: 0.6, opacity: 0 }}
                    transition={spring}
                    className="-ml-1.5 flex first:ml-0"
                  >
                    <Face d={d} />
                  </motion.span>
                ))}
              </AnimatePresence>
              {shown.length > MAX_FACES && <span className="ml-1 text-2xs text-fg-subtle tabular">+{shown.length - MAX_FACES}</span>}
            </span>
          </Tip>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
