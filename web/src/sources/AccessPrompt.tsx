// "Approve from GitHub needs a permission": shown in Settings › Sources and in
// the Deploy gates sheet while the GitHub App lacks checks: write or an
// installation hasn't accepted it (core/gates/access.go). GitHub's API can't
// add a permission to an existing App, so the fix is two steps on GitHub,
// each a link to the exact page; the state updates live when an installation
// accepts (installation webhook, new_permissions_accepted).
//
// Research: GitHub Docs "Modifying a GitHub App registration" (new permissions
// need each installation's approval) and the installation webhook's actions;
// Apple's HIG on progress and onboarding checklists (one clear next step, done
// steps checked off in place); Vercel's and Netlify's "Configure GitHub App"
// links that open the exact GitHub settings page.
import { AlertTriangle, Check, Copy, ExternalLink, RefreshCw, ShieldAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { accessSteps, hideAccess, parseHidden, promptVisible, type Dismissal } from "./logic";
import { Avatar } from "./parts";
import { checkAccessAgain } from "./queries";
import type { SourceAccess } from "./types";

// ---- dismissals: per user (the user-scoped setting ui.sources.access_prompt_hidden, so
// they follow the account across browsers), per source; they lapse after ui.sources.access_prompt_snooze ----

const HIDDEN = "ui.sources.access_prompt_hidden";

const readAll = () => parseHidden(getSetting(HIDDEN));
const writeAll = (next: Record<string, Dismissal>) => void writeSetting(HIDDEN, JSON.stringify(next));

export function dismissAccess(a: SourceAccess) {
  writeAll(hideAccess(readAll(), a, Date.now(), getSetting("ui.sources.access_prompt_snooze")));
}

function undismiss(id: string) {
  const { [id]: _, ...rest } = readAll();
  writeAll(rest);
}

/** Whether the prompt for a shows now; re-renders when its snooze ends. */
export function useAccessPromptVisible(a: SourceAccess | null | undefined): boolean {
  const raw = useSetting(HIDDEN);
  const all = useMemo(() => parseHidden(raw), [raw]);
  const d = a ? all[a.instanceId] : undefined;
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!d) return;
    const left = d.until - Date.now();
    if (left <= 0 || left > 2 ** 31 - 1) return;
    const t = setTimeout(() => setNow(Date.now()), left);
    return () => clearTimeout(t);
  }, [d]);
  return promptVisible(a, d, now);
}

// ---- actions, shared by the card, its context menu, the sources menus and the palette ----

const open = (url: string) => void window.open(url, "_blank", "noopener,noreferrer");

/** Plain-text steps for chat or a ticket to the App's owner. */
function stepsText(a: SourceAccess): string {
  const waiting = a.installations.filter((i) => !i.granted && !i.suspended);
  const lines = [`Kild's approve-from-GitHub needs the GitHub App "${a.appName}" to have "${a.permission}".`];
  if (!a.appGranted) lines.push(`1. The App's owner opens ${a.appSettingsUrl}, sets Repository permissions > Checks to "Read and write" and saves.`);
  lines.push(`${a.appGranted ? "" : "2. "}An owner of each installation accepts the new permission:`);
  for (const i of waiting) lines.push(`   - ${i.account}: ${i.settingsUrl}`);
  return lines.join("\n");
}

export function accessEntries(a: SourceAccess): MenuEntry[] {
  const waiting = a.installations.filter((i) => !i.granted && !i.suspended);
  return [
    { kind: "item", label: "Check again", icon: RefreshCw, onSelect: () => void checkAccessAgain() },
    {
      kind: "item",
      label: "Open the App's permissions",
      icon: ExternalLink,
      disabled: a.appGranted ? "Done: the App has the permission" : false,
      onSelect: () => open(a.appSettingsUrl),
    },
    ...waiting.map(
      (i): MenuEntry => ({
        kind: "item",
        label: `Accept on ${i.account}`,
        icon: ExternalLink,
        disabled: a.appGranted ? false : "After step 1: there is nothing to accept yet",
        onSelect: () => open(i.settingsUrl),
      }),
    ),
    { kind: "item", label: "Copy the steps", icon: Copy, onSelect: () => void copy(stepsText(a), "steps") },
    { kind: "separator" },
    { kind: "item", label: "Hide for now", icon: X, onSelect: () => dismissWithUndo(a) },
  ];
}

function dismissWithUndo(a: SourceAccess) {
  dismissAccess(a);
  toast({
    title: "Hidden for now",
    description: "It comes back while approvals from GitHub are on and the permission is still missing, or as soon as something changes.",
    action: { label: "Undo", onClick: () => undismiss(a.instanceId) },
    duration: 4000,
  });
}

// ---- the card ----

/** The two-step fix for one GitHub App; collapses in place when hidden or fixed. */
export function AccessPrompt({ access, className }: { access: SourceAccess | null | undefined; className?: string }) {
  const visible = useAccessPromptVisible(access);
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {visible && access && (
        <motion.div
          key="access"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          <Card a={access} className={className} />
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Card({ a, className }: { a: SourceAccess; className?: string }) {
  const menu = useContextMenu(() => accessEntries(a));
  const steps = accessSteps(a);
  const waiting = a.installations.filter((i) => !i.suspended);
  const name = a.appName || "Kild's GitHub App";
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also a button
    <div
      onContextMenu={menu}
      className={cn("flex flex-col gap-2.5 rounded-lg bg-warning/[0.06] px-3 py-2.5 shadow-[0_0_0_1px_color-mix(in_oklch,var(--color-warning)_28%,transparent)]", className)}
    >
      <div className="flex items-start gap-2.5">
        <span className="mt-px grid size-6 shrink-0 place-items-center rounded-md bg-warning/15 text-warning">
          {a.error ? <AlertTriangle size={13} aria-hidden /> : <ShieldAlert size={13} aria-hidden />}
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] text-fg">{a.error ? "Couldn't check approve-from-GitHub's permission" : "Approve from GitHub needs one more permission"}</div>
          <p className="text-xs text-pretty text-fg-subtle">
            {a.error
              ? a.error
              : `GitHub can't show Approve and Reject buttons until ${name} has “Checks: Read and write”. Apps made before Kild asked for it lack it, and GitHub doesn't let Kild add it, so it takes two steps there. Approvals in Kild keep working meanwhile.`}
          </p>
        </div>
        <Button size="xs" variant="secondary" icon={RefreshCw} onClick={() => checkAccessAgain()}>
          Check again
        </Button>
        <IconButton label="Hide for now" icon={X} size="icon-sm" onClick={() => dismissWithUndo(a)} />
      </div>
      {!a.error && (
        <ol className="flex flex-col gap-1.5 pl-[34px]">
          <Step n={1} state={steps.app} title="The App's owner adds Checks: Read and write" hint="Repository permissions › Checks › Read and write, then Save.">
            <Button size="xs" variant={steps.app === "now" ? "primary" : "ghost"} iconRight={ExternalLink} disabled={steps.app === "done"} onClick={() => open(a.appSettingsUrl)}>
              Open permissions
            </Button>
          </Step>
          <Step
            n={2}
            state={steps.installations}
            title="Each installation accepts it"
            hint={steps.installations === "later" ? "Once step 1 is saved, GitHub asks every account the App is installed on." : "An owner of the account reviews the request and accepts."}
          >
            {null}
          </Step>
          {waiting.length > 0 && (
            <li className="ml-7 flex flex-col overflow-hidden rounded-md bg-surface/60 shadow-[0_0_0_1px_var(--color-line)]">
              {waiting.map((i, n) => (
                <div key={i.id} className={cn("flex h-8 items-center gap-2 px-2.5 text-xs", n > 0 && "border-t border-line")}>
                  <Avatar login={i.account} org={i.organization} size={16} />
                  <span className="truncate text-fg">{i.account}</span>
                  <AnimatePresence mode="popLayout" initial={false}>
                    <motion.span
                      key={i.granted ? "ok" : "wait"}
                      initial={{ opacity: 0, scale: 0.9 }}
                      animate={{ opacity: 1, scale: 1 }}
                      exit={{ opacity: 0, scale: 0.9 }}
                      className={cn("rounded-full px-1.5 text-[10px] leading-4", i.granted ? "bg-live/12 text-live" : "bg-tint/[0.06] text-fg-subtle")}
                    >
                      {i.granted ? "accepted" : "waiting"}
                    </motion.span>
                  </AnimatePresence>
                  <Button
                    size="xs"
                    variant="ghost"
                    className="ml-auto"
                    iconRight={ExternalLink}
                    disabled={i.granted || steps.app !== "done"}
                    onClick={() => open(i.settingsUrl)}
                  >
                    Accept on GitHub
                  </Button>
                </div>
              ))}
            </li>
          )}
        </ol>
      )}
    </div>
  );
}

function Step({ n, state, title, hint, children }: { n: number; state: "done" | "now" | "later"; title: string; hint: string; children: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <li className="flex min-h-7 items-center gap-2.5">
      <span
        className={cn(
          "relative grid size-[18px] shrink-0 place-items-center rounded-full text-[10px] font-medium tabular transition-colors duration-200",
          state === "done" ? "bg-live text-on-accent" : state === "now" ? "bg-warning text-on-accent" : "bg-tint/[0.08] text-fg-subtle",
        )}
      >
        <AnimatePresence mode="popLayout" initial={false}>
          <motion.span
            key={state === "done" ? "done" : "n"}
            initial={{ opacity: 0, scale: 0.6 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.6 }}
            transition={spring}
            className="grid place-items-center"
          >
            {state === "done" ? <Check size={11} strokeWidth={3} aria-label="done" /> : n}
          </motion.span>
        </AnimatePresence>
      </span>
      <div className="min-w-0 flex-1">
        <div className={cn("text-xs transition-colors duration-200", state === "done" ? "text-fg-subtle line-through decoration-fg-subtle/40" : "text-fg")}>{title}</div>
        <div className="truncate text-2xs text-fg-subtle">{hint}</div>
      </div>
      {children}
    </li>
  );
}
