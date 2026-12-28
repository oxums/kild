// "Use a main instance": one field for the setup code, and before anything is
// saved, in plain words, what it lets that instance do here. The button is in
// the footer, so what the code turns out to be moves nothing.
import { useQuery } from "@tanstack/react-query";
import { KeyRound, Layers, ShieldCheck } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { motion } from "motion/react";
import { Problem } from "@/data/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { Notice } from "@/screens/authorize-parts";
import { useDebounced } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";
import { signInApi, type MainPlan } from "./api";
import { EITHER, planLines } from "./logic";
import * as ops from "./ops";
import { putMain } from "./queries";

/** issuing: this one signs people in on others, so it can use none itself. */
export function UseSheet({ open, issuing, onClose }: { open: boolean; issuing: boolean; onClose(): void }) {
  const key = useOpenKey(open);
  return <Body key={key} open={open} issuing={issuing} onClose={onClose} />;
}

function Body({ open, issuing, onClose }: { open: boolean; issuing: boolean; onClose(): void }) {
  const [code, setCode] = useState("");
  const [error, setError] = useState<unknown>();
  const input = useRef<HTMLInputElement>(null);
  const typed = code.trim();
  const settled = useDebounced(typed, useSetting("peers.look.debounce") as number);
  const could = !!typed && settled === typed;
  // It is a secret: it stays in this tab's memory only while the sheet is open.
  const look = useQuery({ queryKey: ["peers-setup-code", settled], queryFn: () => signInApi.look(settled), enabled: open && could && !issuing, retry: false, staleTime: Infinity, gcTime: 0 });
  const plan = could ? look.data : undefined;
  const problem = error ?? (could ? look.error : undefined);
  const allow = async () => {
    if (!plan) return input.current?.focus();
    setError(undefined);
    try {
      putMain(await signInApi.use(typed));
      toast({ title: `People sign in here with accounts of ${plan.name}`, description: "The sign-in page offers it from now on. The first time, everybody enters the password they have here once.", tone: "success" });
      onClose();
    } catch (e) {
      setError(e);
    }
  };
  useEffect(() => {
    if (open) input.current?.focus();
  }, [open]);
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Use a main instance"
      description="People then sign in here with the account they have there."
      initialFocus={input}
      footer={
        !issuing && (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" icon={ShieldCheck} disabled={!plan} onClick={allow}>
              Allow
            </Button>
          </>
        )
      }
    >
      {issuing ? (
        <Notice icon={Layers} title="This one signs people in on others" body={`${EITHER}. Switch that off here first, and make the other one the main instance for the rest too.`} action={<Button onClick={() => ops.issue(false)}>Switch it off</Button>} />
      ) : (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            void allow();
          }}
        >
          <Field label="Setup code" htmlFor="k-signin-code" hint={could && look.isFetching ? "Asking the main instance…" : "From an admin of the main instance: in the menu of this instance's card there, Let people sign in there."}>
            <Input id="k-signin-code" ref={input} mono value={code} maxLength={8192} spellCheck={false} autoComplete="off" autoCapitalize="none" onChange={(e) => (setCode(e.target.value), setError(undefined))} />
          </Field>
          <button type="submit" hidden aria-label="Allow" />
          {problem ? <Problem className="mt-3" error={problem} /> : plan && <Plan p={plan} />}
        </form>
      )}
    </Sheet>
  );
}

function Plan({ p }: { p: MainPlan }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.section aria-label={`What this lets ${p.name} do`} aria-live="polite" initial={{ opacity: 0, y: reduce ? 0 : 8, scale: reduce ? 1 : 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} className="mt-3 rounded-lg bg-surface-2 p-4 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2.5">
        <span className="grid size-8 shrink-0 place-items-center rounded-md bg-surface-3 text-fg">
          <KeyRound size={15} strokeWidth={1.9} aria-hidden />
        </span>
        <div className="min-w-0">
          <h2 className="truncate text-[13px] font-medium text-fg">{p.name}</h2>
          <p className="truncate font-mono text-2xs text-fg-subtle select-text">{p.url}</p>
        </div>
      </div>
      <ul className="mt-3 flex list-disc flex-col gap-1.5 pl-4 text-xs text-pretty text-fg-muted marker:text-fg-faint">
        {planLines(p).map((l, i) => (
          <li key={l} className={i ? undefined : "text-fg"}>
            <SettingText text={l} />
          </li>
        ))}
      </ul>
    </motion.section>
  );
}
