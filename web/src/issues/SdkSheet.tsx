// "Errors from SDKs" of one service (D384): the switch, the DSN and where it
// goes, a snippet, and a test error that arrives while the sheet is open.
//
// The order is Bugsink's and Sentry's own onboarding: the DSN right after the
// switch, then the setup, then "verify" as a step of its own, because the time
// to the first event is what decides whether somebody stays
// (https://docs.sentry.io/product/onboarding/,
// https://betterstack.com/community/comparisons/glitchtip-vs-bugsink/).
import { Box, Check, FlaskConical, Globe, KeyRound, Plug, Plus, Variable as VariableIcon } from "lucide-react";
import { useQueries, useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { envQuery, useChangeset, useResource, useVariables } from "@/api/queries";
import type { Environment, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { problemOf } from "@/data/logic";
import { Problem } from "@/data/parts";
import { DocsLink } from "@/forms/widgets/common";
import { StringList } from "@/forms/widgets/StringList";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { stage } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useNow } from "@/traces/parts";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tabs } from "@/ui/tabs";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { issuesApi } from "./api";
import { compact, full } from "./logic";
import { copy } from "./ops";
import { HELP, Note } from "./parts";
import { cachedIssues, ik, keepKey, testQuery, useErrorsKey, useIssuesLive } from "./queries";
import { langOf, pageOrigin, RUNS, SDK_LANGS, sdkSnippet, type SdkLang } from "./sdk";
import { closeSdk, openSdk, useClosesWith, useSdk } from "./sdk-store";
import { Fold } from "./Trace";
import type { IssueKeyChange, IssueKeyCounts, IssueKeyView } from "./types";

/** Opens the sheet of a service. */
export const SdkButton = ({ envId, serviceId, label = "SDKs", className }: { envId: string; serviceId: string; label?: string; className?: string }) => (
  <Tip content="Errors from SDKs and browsers">
    <Button size="sm" variant="ghost" icon={Plug} className={className} onClick={() => openSdk({ envId, serviceId })}>
      {label}
    </Button>
  </Tip>
);

/** The same for a page about several services: every one that runs code, also without an error so far. */
export function SdkMenu({ envs, label = "SDKs" }: { envs: Environment[]; label?: string }) {
  // Asked for as the pointer or the focus comes near: most visits never open it.
  const [near, setNear] = useState(false);
  const come = () => setNear(true);
  const views = useQueries({ queries: envs.map((e) => ({ ...envQuery(e.id), staleTime: 30_000, enabled: near })) });
  const list: MenuEntry[] = views.flatMap((v, k) => {
    const env = envs[k]!;
    const of = (v.data?.resources ?? []).filter((r) => RUNS.has(r.kind));
    return of.length ? [{ kind: "label" as const, label: env.name }, ...of.map((r) => ({ kind: "item" as const, label: r.name, icon: r.kind === "static" ? Globe : Box, onSelect: () => openSdk({ envId: env.id, serviceId: r.id }) }))] : [];
  });
  const failed = views.find((v) => v.isError)?.error;
  const said = failed ? `Couldn't list all services: ${errText(failed)}` : views.some((v) => v.isPending) ? "Loading…" : list.length ? "" : "Add a service first";
  return (
    <DropdownMenu
      align="end"
      trigger={
        <Button size="sm" variant="ghost" icon={Plug} onPointerEnter={come} onFocus={come} onPointerDown={come} onClick={come}>
          {label}
        </Button>
      }
      entries={said ? [...list, { kind: "label", label: said }] : list}
    />
  );
}

/** A button for editors, with the reason when it does nothing. */
const May = ({ edit, children }: { edit: boolean; children: ReactNode }) => (
  <Tip content="You may look, but not change this. It needs the editor role." disabled={edit}>
    <span className="inline-flex max-w-full">{children}</span>
  </Tip>
);

/** onShow: opens an error, in whichever list is below. */
export function SdkSheet({ projectId, onShow }: { projectId: string; onShow(issue: string): void }) {
  const open = useSdk();
  useClosesWith(projectId);
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(open);
  if (open && open !== last) setLast(open);
  const env = useQuery({ ...envQuery(last?.envId ?? ""), enabled: !!last, select: (v) => v.environment.name }).data;
  const r = useResource(last?.envId ?? "", last?.serviceId);
  return (
    <Sheet open={!!open} onOpenChange={(o) => !o && closeSdk()} title="Errors from SDKs" description={r ? `${r.name}${env ? ` in ${env}` : ""}` : "\u00a0"}>
      {last && <Body key={last.serviceId} projectId={projectId} envId={last.envId} id={last.serviceId} r={r} open={!!open} onShow={onShow} />}
    </Sheet>
  );
}

function Body({ projectId, envId, id, r, open, onShow }: { projectId: string; envId: string; id: string; r: Resource | undefined; open: boolean; onShow(issue: string): void }) {
  useIssuesLive(open ? projectId : undefined);
  const q = useErrorsKey(projectId, id, open);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const now = useNow();
  const toggle = useId();
  const v = q.data;
  /** Answers whether it was taken. */
  const change = async (c: IssueKeyChange, failed: string) => {
    try {
      keepKey(projectId, id, await issuesApi.setKey(id, c));
      return true;
    } catch (e) {
      toast({ title: failed, description: errText(e), tone: "danger" });
      return false;
    }
  };
  // Only the switch moves before the answer: without the DSN what is below would jump twice.
  const [turning, setTurning] = useState<boolean>();
  const turn = async (enabled: boolean) => {
    setTurning(enabled);
    await change({ enabled }, enabled ? "Couldn't turn it on" : "Couldn't turn it off");
    setTurning(undefined);
  };
  if (q.isError && !v) return <Problem error={q.error} onRetry={() => q.refetch()} />;
  if (!v)
    return (
      <div className="flex flex-col gap-5" aria-busy aria-label="Loading">
        <Skeleton className="h-12" />
        <Skeleton className="h-24" />
        <Skeleton className="h-60" />
      </div>
    );
  const said = !v.enabled ? "Off" : v.counts.lastAt ? `Last one ${ago(v.counts.lastAt, now)}` : "Nothing since Kild started";
  return (
    <div className="flex flex-col gap-5">
      <div className="flex h-12 items-center gap-3 rounded-md bg-surface-2 px-3">
        <label htmlFor={toggle} className="min-w-0 flex-1">
          <span className="block text-[13px] leading-5 text-fg">Take errors from this service's SDK</span>
          <span className="tabular block text-2xs leading-4 text-fg-subtle">{said}</span>
        </label>
        <May edit={v.canEdit}>
          <Switch id={toggle} checked={turning ?? v.enabled} disabled={!v.canEdit} onCheckedChange={(enabled) => void turn(enabled)} />
        </May>
      </div>
      {!!v.warnings.length && (
        <div className="flex flex-col gap-2">
          {v.warnings.map((w) => (
            <Note key={w} tone="warn">
              <SettingText text={w} scope={`project:${projectId}`} /> <DocsLink href={HELP.sdk}>What to do</DocsLink>
            </Note>
          ))}
        </div>
      )}
      <AnimatePresence initial={false} mode="popLayout">
        {v.enabled ? (
          <motion.div key="on" className="flex flex-col gap-5" initial={{ opacity: 0, y: reduce ? 0 : -8 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
            {v.dsn && (
              <>
                <Dsn dsn={v.dsn} number={v.number}>
                  {r && r.kind !== "static" && <SetVariable envId={envId} r={r} dsn={v.dsn} canEdit={v.canEdit} />}
                </Dsn>
                <Setup dsn={v.dsn} start={langOf(r, cachedIssues(projectId).find((i) => i.serviceId === id && i.language)?.language)} />
                <Test projectId={projectId} id={id} dsn={v.dsn} onShow={onShow} />
              </>
            )}
            <Counts c={v.counts} />
            <Pages v={v} own={r?.appliedDomains?.filter((d) => !d.host.includes("*")).map((d) => pageOrigin(d.host)) ?? []} change={change} />
            {v.dsn && <Key v={v} change={change} />}
          </motion.div>
        ) : (
          <motion.p key="off" className="text-xs leading-[18px] text-pretty text-fg-muted" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.1 } }}>
            Shows errors in browsers, and those your code catches. Any Sentry SDK works, and nothing is sent to Sentry. <DocsLink href={HELP.sdkGuide}>Guide</DocsLink>
          </motion.p>
        )}
      </AnimatePresence>
    </div>
  );
}

const Section = ({ title, extra, children }: { title: string; extra?: ReactNode; children: ReactNode }) => (
  <section aria-label={title} className="flex flex-col gap-2">
    <div className="flex h-6 items-center gap-2">
      <h3 className="min-w-0 flex-1 text-xs font-medium text-fg-muted">{title}</h3>
      {extra}
    </div>
    {children}
  </section>
);

function Dsn({ dsn, number, children }: { dsn: string; number: number | undefined; children: ReactNode }) {
  const line = `SENTRY_DSN=${dsn}`;
  return (
    <Section title="DSN">
      <div
        className="flex h-9 items-center gap-1 rounded-sm bg-surface-2 pr-1.5 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]"
        onContextMenu={(e) =>
          openContextMenu(e, [
            { kind: "item", label: "Copy DSN", onSelect: () => void copy(dsn, "the DSN") },
            { kind: "item", label: "Copy SENTRY_DSN=…", onSelect: () => void copy(line, "the variable") },
            ...(number ? [{ kind: "item" as const, label: "Copy project number", onSelect: () => void copy(String(number), "the number") }] : []),
          ])
        }
      >
        <code className="min-w-0 flex-1 overflow-x-auto font-mono text-2xs whitespace-nowrap text-fg select-all [scrollbar-width:none]">{dsn}</code>
        <CopyButton text={dsn} what="the DSN" />
      </div>
      <div className="flex min-h-7 flex-wrap items-center gap-2">
        <CopyButton text={line} what="SENTRY_DSN=…" label="SENTRY_DSN=…" />
        {children}
      </div>
    </Section>
  );
}

/** Stages SENTRY_DSN of the service, and says so once it has it. */
function SetVariable({ envId, r, dsn, canEdit }: { envId: string; r: Resource; dsn: string; canEdit: boolean }) {
  const q = useVariables(r.id);
  const staged = useChangeset(envId)?.changes.find((c) => c.resourceId === r.id && c.path === "variables.SENTRY_DSN");
  const all = q.data?.filter((x) => x.name === "SENTRY_DSN");
  // Its own one counts; a shared one is what it uses without.
  const has = all?.find((x) => !x.shared) ?? all?.[0];
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  // What is sealed cannot be compared.
  const done = staged ? staged.op !== "delete" && (staged.after === dsn || !!has?.sealed) : has?.value === dsn;
  const put = async () => {
    if (has && !(await confirm({ title: "Replace SENTRY_DSN?", body: "SENTRY_DSN has another value now. From the next deployment on, errors arrive here instead.", confirmLabel: "Replace" }))) return;
    await stage(envId, r.id, has?.sealed && !has.shared ? { sealedVariables: { SENTRY_DSN: dsn } } : { variables: { SENTRY_DSN: dsn } }, "variable");
  };
  return (
    <span className="grid items-center [&>*]:col-start-1 [&>*]:row-start-1">
      <AnimatePresence initial={false}>
        {done ? (
          <motion.span key="done" className="inline-flex h-7 items-center gap-1.5 text-xs whitespace-nowrap text-fg-muted" initial={{ opacity: 0, scale: reduce ? 1 : 0.95 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring}>
            <Check size={14} aria-hidden className="text-live" /> {staged ? "Staged. Deploy to use it" : `${r.name} has it`}
          </motion.span>
        ) : (
          <motion.span key="set" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.95 }} transition={spring}>
            <May edit={canEdit}>
              <Button size="sm" variant="primary" icon={VariableIcon} disabled={!q.data || !canEdit} onClick={put}>
                {has ? "Replace SENTRY_DSN…" : "Set SENTRY_DSN"}
              </Button>
            </May>
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

function Setup({ dsn, start }: { dsn: string; start: SdkLang }) {
  const [picked, setPicked] = useState<SdkLang>();
  const lang = picked ?? start;
  const spring = useSpring("snappy");
  const all = sdkSnippet(lang, dsn);
  const cut = all.indexOf("\n\n");
  const [install, code] = [all.slice(0, cut), all.slice(cut + 2)];
  return (
    <Section title="Setup" extra={<DocsLink href={HELP.sdkGuide}>Guide</DocsLink>}>
      <Tabs<SdkLang> aria-label="Language" value={lang} onChange={setPicked} items={SDK_LANGS} className="overflow-x-auto overflow-y-hidden [scrollbar-width:none]" />
      <div className="flex h-9 items-center gap-1 rounded-md bg-canvas pr-2 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className="min-w-0 flex-1 overflow-x-auto font-mono text-2xs whitespace-nowrap text-fg-muted [scrollbar-width:none]">{install}</code>
        <CopyButton text={install} what="install line" />
      </div>
      <div className="flex items-start gap-1 rounded-md bg-canvas pr-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
        {/* One height for every language, so switching moves nothing. */}
        <pre className="h-37 min-w-0 flex-1 overflow-auto p-3 pr-0 font-mono text-2xs leading-5 text-fg-muted [scrollbar-width:thin]">
          <AnimatePresence initial={false} mode="popLayout">
            <motion.code key={lang} className="block" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring}>
              {code}
            </motion.code>
          </AnimatePresence>
        </pre>
        <CopyButton text={code} what="snippet" className="mt-1.5" />
      </div>
    </Section>
  );
}

type Sent = { state: "sending" | "sent" | "late"; before: number } | { state: "failed"; why: { title: string; detail?: string } };

/** One error from this browser through the DSN, and the moment it is in the list. */
function Test({ projectId, id, dsn, onShow }: { projectId: string; id: string; dsn: string; onShow(issue: string): void }) {
  const [sent, setSent] = useState<Sent>();
  const found = useQuery({ ...testQuery(projectId, id), enabled: sent?.state === "sent" || sent?.state === "late" }).data;
  const wait = useSetting("ui.issues.test_wait");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const issue = (sent?.state === "sent" || sent?.state === "late") && found && found.count > sent.before ? found : undefined;
  useEffect(() => {
    if (sent?.state !== "sent" || issue) return;
    const t = setTimeout(() => setSent({ ...sent, state: "late" }), wait);
    return () => clearTimeout(t);
  }, [sent, issue, wait]);
  const send = async () => {
    try {
      const before = (await queryClient.fetchQuery({ ...testQuery(projectId, id), staleTime: 0 }))?.count ?? 0;
      setSent({ state: "sending", before });
      await issuesApi.sendTest(dsn, wait);
      setSent({ state: "sent", before });
      void queryClient.invalidateQueries({ queryKey: ik.test(projectId, id) });
    } catch (e) {
      setSent({ state: "failed", why: problemOf(e) });
    }
  };
  const show = () => {
    closeSdk();
    onShow(issue!.id);
  };
  const key = issue ? "arrived" : sent?.state === "sent" ? "sending" : (sent?.state ?? "idle");
  const help = sent?.state === "failed" ? sent.why.detail : sent?.state === "late" && !issue && "Kild took it, but it is not in the list. The warnings above and the numbers below say more.";
  return (
    <Section title="Try it">
      <div className="flex min-h-8 items-center gap-3">
        <Button size="sm" icon={FlaskConical} onClick={send}>
          Send a test error
        </Button>
        <div className="min-w-0 flex-1" aria-live="polite">
          <AnimatePresence initial={false} mode="wait">
            <motion.div key={key} className="flex items-center gap-2 text-xs text-fg-muted" initial={{ opacity: 0, x: reduce ? 0 : -6 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, transition: { duration: 0.08 } }} transition={spring}>
              {issue ? (
                <>
                  <Check size={14} aria-hidden className="shrink-0 text-live" /> It arrived
                  <Button size="xs" variant="ghost" onClick={show}>
                    Show it
                  </Button>
                </>
              ) : sent?.state === "failed" ? (
                <span className="text-danger">{sent.why.title}</span>
              ) : sent?.state === "late" ? (
                <span className="text-warning">Not here yet</span>
              ) : sent ? (
                "On its way…"
              ) : null}
            </motion.div>
          </AnimatePresence>
        </div>
      </div>
      <Fold open={!!help} className="-mt-2">
        <p className="pt-2 text-2xs leading-4 text-pretty text-fg-subtle">
          <SettingText text={help || ""} scope={`project:${projectId}`} /> <DocsLink href={HELP.nothing}>What to do</DocsLink>
        </p>
      </Fold>
    </Section>
  );
}

const COUNTS: { key: Exclude<keyof IssueKeyCounts, "lastAt">; label: string; tip: string; bad?: boolean }[] = [
  { key: "received", label: "Errors", tip: "Taken and counted." },
  { key: "ignored", label: "Not errors", tip: "Traces, sessions and replays. They are not kept, and the SDK is told to stop sending them." },
  { key: "limited", label: "Too many", tip: "Told to wait: issues.sdk.rate, issues.sdk.address_rate. SDKs drop what goes wrong meanwhile.", bad: true },
  { key: "refused", label: "Refused", tip: "A wrong key, or a page that may not send. Copy the DSN again, or look at the allowed pages.", bad: true },
  { key: "broken", label: "Unreadable", tip: "Too large, or changed on the way.", bad: true },
];

/** Five places, whatever arrived: a number that comes in moves nothing. */
function Counts({ c }: { c: IssueKeyCounts }) {
  const bad = COUNTS.some((x) => x.bad && c[x.key]);
  return (
    <Section title="Since Kild started" extra={bad && <DocsLink href={HELP.nothing}>What to do</DocsLink>}>
      <dl className="grid grid-cols-5 divide-x divide-line overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
        {COUNTS.map((x) => (
          <Tip key={x.key} content={<SettingText text={x.tip} />}>
            <div className="relative flex min-w-0 flex-col-reverse px-1.5 py-1.5 min-[480px]:px-2">
              <dt className="truncate text-[10px] leading-4 text-fg-subtle">
                {x.label}
                <span className="sr-only">. {x.tip}</span>
              </dt>
              <dd className={cn("tabular text-[13px] leading-5", !c[x.key] ? "text-fg-faint" : x.bad ? "text-warning" : "text-fg")} title={full(c[x.key])}>
                {compact(c[x.key])}
              </dd>
            </div>
          </Tip>
        ))}
      </dl>
    </Section>
  );
}

type Change = (c: IssueKeyChange, failed: string) => Promise<boolean>;

function Pages({ v, own, change }: { v: IssueKeyView; own: string[]; change: Change }) {
  const id = useId();
  const [tries, setTries] = useState(0);
  // Shown before the answer, so that a second one typed meanwhile adds to it.
  const [want, setWant] = useState<string[]>();
  const list = want ?? v.origins;
  const missing = own.filter((o) => !list.includes(o));
  const set = async (typed: string[]) => {
    const origins = [...new Set(typed.map(pageOrigin))];
    setWant(origins);
    // Refused ones leave the box again: it is drawn anew from what counts.
    if (!(await change({ origins }, "Couldn't change the allowed pages"))) setTries((n) => n + 1);
    setWant((w) => (w === origins ? undefined : w));
  };
  return (
    <Section title="Allowed pages">
      <StringList key={tries} id={id} item="Page" duplicate={false} value={list} disabled={!v.canEdit} placeholder={list.length ? "Add a page" : "Every page. Or https://shop.example.com"} onChange={(x) => void set(x ?? [])} />
      {v.canEdit && !!missing.length && (
        <Tip content={missing.join(", ")}>
          <Button size="xs" variant="ghost" icon={Plus} className="self-start" onClick={() => set([...list, ...missing])}>
            {list.length ? "Add its own pages" : "Only its own pages"}
          </Button>
        </Tip>
      )}
    </Section>
  );
}

function Key({ v, change }: { v: IssueKeyView; change: Change }) {
  const old = v.oldKeyUntil && new Date(v.oldKeyUntil).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
  const renew = async () => {
    const ok = await confirm({
      title: "Renew the key?",
      body: "You get a new DSN, for SENTRY_DSN and for your pages. The old one ends after issues.sdk.key_overlap.",
      confirmLabel: "Renew key",
    });
    if (ok && (await change({ renew: true }, "Couldn't renew the key"))) toast({ title: "The key is renewed", description: "Put the new DSN into your app and deploy.", tone: "success" });
  };
  const end = async () => {
    const ok = await confirm({ title: "End the old key now?", body: "Pages and deployments that still have it stop reporting errors at once. The new key is not affected.", confirmLabel: "End it", danger: true });
    if (ok) await change({ endOld: true }, "Couldn't end the old key");
  };
  return (
    <Section title="Key">
      <div className="flex min-h-7 flex-wrap items-center gap-x-3 gap-y-1">
        {old ? (
          <>
            <span className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">The old key works until {old}.</span>
            <May edit={v.canEdit}>
              <Button size="sm" disabled={!v.canEdit} onClick={end}>
                End it now…
              </Button>
            </May>
          </>
        ) : (
          <>
            <span className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">Everybody who opens your page can read it. It only adds errors here.</span>
            <May edit={v.canEdit}>
              <Button size="sm" icon={KeyRound} disabled={!v.canEdit} onClick={renew}>
                Renew…
              </Button>
            </May>
          </>
        )}
      </div>
    </Section>
  );
}
