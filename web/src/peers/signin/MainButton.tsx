// The button above the sign-in form: "Continue with Frankfurt", never instead
// of the form. Its name comes with the page, so it is there at first paint; then
// this server asks whether that instance answers. When it does not, the button
// keeps its place and its size and says so, and the cursor stays in the form.
//
// Research: WorkOS, sign-in UX (one button per way in, passwords stay); web.dev
// sign-in form best practices (the form is ready to type in); OpenID Connect
// Core 4 (a sign-in begins at the one who wants it).
import { ArrowRight, CloudOff, KeyRound } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { afterSignIn } from "@/team/logic";
import { useSsoOptions } from "@/team/queries";
import { SpinnerFill } from "@/ui/spinners";
import { useBusy } from "@/ui/button";
import { mainStartUrl, shutLines } from "./logic";
import { useDoor } from "./queries";

/** next: where they wanted to go. below: under a form that was drawn before the name was known, so it moves nothing. */
export function MainButton({ next, below }: { next?: string | null; below?: boolean }) {
  const name = useSsoOptions().data?.main;
  const door = useDoor(!!name);
  const [going, setGoing] = useState(false);
  const ask = useBusy();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  if (!name) return null;
  // Until the answer is there it is taken as open: the way in asks once more.
  const shut = door.data && !door.data.open;
  const [first, second] = shut ? shutLines(name, door.data.detail) : [`Continue with ${name}`, "With the account you have there"];
  const look = "k-ring relative flex h-14 w-full items-center gap-3 rounded-md px-3.5 text-left outline-none transition-[background-color,box-shadow,scale,opacity] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.98]";
  const Icon = shut ? CloudOff : KeyRound;
  const words = (
    <AnimatePresence initial={false} mode="popLayout">
      <motion.span key={shut ? "shut" : "open"} initial={{ opacity: 0, y: reduce ? 0 : 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: reduce ? 0 : -6 }} transition={spring} className="flex min-w-0 flex-1 items-center gap-3">
        <span className={cn("grid size-8 shrink-0 place-items-center rounded-[9px]", shut ? "bg-surface-3 text-fg-subtle" : "bg-fg text-bg")}>
          <Icon size={15} strokeWidth={2} aria-hidden />
        </span>
        <span className="flex min-w-0 flex-1 flex-col">
          <span className={cn("truncate text-[13px] leading-[18px] font-medium", shut ? "text-fg-muted" : "text-fg")}>{first}</span>
          <span className="truncate text-2xs leading-4 text-fg-subtle">{second}</span>
        </span>
      </motion.span>
    </AnimatePresence>
  );
  const or = (
    <div aria-hidden className={cn("flex items-center gap-3 text-2xs text-fg-subtle", below ? "mt-3 mb-2" : "my-4")}>
      <span className="h-px flex-1 bg-line" />
      or
      <span className="h-px flex-1 bg-line" />
    </div>
  );
  return (
    <div>
      {below && or}
      {shut ? (
        <button type="button" title="Ask it again" aria-label={`${first}. ${second}. Ask it again`} aria-busy={ask.busy || undefined} onClick={() => void ask.track(door.refetch())} className={cn(look, "cursor-pointer bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]")}>
          {words}
          <span className="grid size-4 shrink-0 place-items-center text-fg-subtle">{ask.spinning && <SpinnerFill size={14} />}</span>
        </button>
      ) : (
        <a href={mainStartUrl(afterSignIn(next))} onClick={() => setGoing(true)} aria-busy={going || undefined} className={cn(look, "bg-surface-3 shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_var(--color-line-strong)] hover:bg-[color-mix(in_oklab,var(--color-surface-3),white_6%)]", going && "opacity-70")}>
          {words}
          <ArrowRight size={16} aria-hidden className="shrink-0 text-fg-subtle" />
        </a>
      )}
      <output className="sr-only">{shut ? `${first}. ${second}.` : ""}</output>
      {!below && or}
    </div>
  );
}
