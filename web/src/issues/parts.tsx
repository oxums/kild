// Small pieces of the errors page: the last 24 hours as bars, what a row's
// status says, who has it, and what keeps errors from being counted.
import { Info, MoreHorizontal, Power, TriangleAlert } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { sessionQuery, useProjects } from "@/api/queries";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { SettingText } from "@/settings/SettingLink";
import { Avatar, Chip } from "@/team/parts";
import { useMembers } from "@/team/queries";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { cameBack, full, ignoredFor, shaOf, STATUS_LABEL, stillIn, times } from "./logic";
import { turnOn } from "./ops";
import type { IssueDeployment, IssueHealth, IssuePerson, IssueView } from "./types";

const GUIDE = "../site/src/content/docs/guides/errors.mdx";
/** What a message means and how to fix it: its heading in the guide. */
export const HELP = { problem: `${GUIDE}#new-errors-are-not-counted-right-now`, dropped: `${GUIDE}#lines-were-not-looked-at`, sdkGuide: `${GUIDE}#errors-from-a-sentry-sdk`, sdk: `${GUIDE}#a-warning-in-errors-from-sdks`, nothing: `${GUIDE}#nothing-arrives-from-an-sdk`, maps: `${GUIDE}#source-maps-your-own-code-instead-of-the-built-one`, noMap: `${GUIDE}#an-error-in-a-browser-shows-the-built-file` };
export const GuideLink = () => <DocsLink href={GUIDE}>Guide</DocsLink>;

const BAR_H = 20;
/** Occurrences per hour of the last day, now on the right. An hour without any is a hairline, so the axis stays visible. */
export function DayBars({ day, className }: { day: readonly number[]; className?: string }) {
  const max = Math.max(1, ...day);
  const sum = day.reduce((a, b) => a + b, 0);
  const said = sum ? `${times(sum)} in the last 24 hours, at most ${full(max)} in an hour` : "Not in the last 24 hours";
  return (
    <Tip content={said}>
      <span className={cn("block", className)}>
        <svg role="img" aria-label={said} viewBox={`0 0 ${day.length * 4 - 1} ${BAR_H}`} width={day.length * 4 - 1} height={BAR_H} className="block">
          {day.map((n, i) => {
            const h = n ? Math.max(2, (n / max) * BAR_H) : 1;
            return <rect key={i} x={i * 4} y={BAR_H - h} width={3} height={h} rx={n ? 1 : 0} className={n ? "fill-accent" : "fill-tint/15"} />;
          })}
        </svg>
      </span>
    </Tip>
  );
}

export const Sha = ({ d, className }: { d: IssueDeployment; className?: string }) => (
  <Tip content={`${d.title || d.id}, ${new Date(d.createdAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}`}>
    <span className={cn("max-w-40 truncate", d.commitSha && "font-mono", className)}>{shaOf(d)}</span>
  </Tip>
);

/** What is special about its status now. status: also which one, unless it is open. */
export function StatusChips({ i, now, status }: { i: IssueView; now: number; status?: boolean }) {
  const still = stillIn(i);
  const chips: ReactNode[] = [];
  if (status && i.status !== "open") chips.push(<Chip key="status">{STATUS_LABEL[i.status]}</Chip>);
  if (i.kind)
    chips.push(
      <Tip key="kind" content={i.kind === "sdk" ? "Only an SDK reported it. The logs do not have it." : "Not your code's fault, so it is ignored from the start."}>
        <span className="inline-flex">
          <Chip>{i.kind === "sdk" ? "SDK" : "Noise"}</Chip>
        </span>
      </Tip>,
    );
  if (cameBack(i))
    chips.push(
      <Tip key="back" content={`It was resolved, and occurred again${i.returnedIn ? ` in ${shaOf(i.returnedIn)}` : ""}.`}>
        <span className="inline-flex">
          <Chip tone="warn">Came back</Chip>
        </span>
      </Tip>,
    );
  if (still)
    chips.push(
      <Tip key="still" content="An older deployment still prints it. That does not open it again.">
        <span className="inline-flex">
          <Chip>
            Still in <span className={cn("ml-1", still.commitSha && "font-mono")}>{shaOf(still).slice(0, 24)}</span>
          </Chip>
        </span>
      </Tip>,
    );
  if (i.status === "ignored" && (i.ignoreLeft || i.ignoreUntil)) chips.push(<Chip key="ignored">{ignoredFor(i, now)}</Chip>);
  return chips;
}

/** Who has it. The space is there without anybody, so assigning moves nothing. */
export const Who = ({ person, size = 20 }: { person: IssuePerson | undefined; size?: number }) => (
  <span className="grid shrink-0 place-items-center" style={{ width: size, height: size }}>
    {person && (
      <Tip content={`Assigned to ${person.name}`}>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a picture or initials, read as one phrase */}
        <span className="k-rise inline-flex" role="img" aria-label={`Assigned to ${person.name}`}>
          <Avatar name={person.name} email="" url={person.avatarUrl} size={size} />
        </span>
      </Tip>
    )}
  </span>
);

export const MoreButton = ({ name, entries, className }: { name: string; entries: MenuEntry[] | (() => MenuEntry[]); className?: string }) => (
  <DropdownMenu align="end" trigger={<IconButton label={`More for ${name}`} icon={MoreHorizontal} size="icon-sm" className={className} />} entries={entries} />
);

export function Note({ tone = "info", children, action }: { tone?: "info" | "warn"; children: ReactNode; action?: ReactNode }) {
  const Icon = tone === "warn" ? TriangleAlert : Info;
  const color = tone === "warn" ? "var(--color-warning)" : "var(--color-line)";
  return (
    <div role="note" className={cn("flex items-start gap-2.5 rounded-md p-2.5 text-xs leading-[18px] text-fg-muted", tone === "warn" ? "bg-warning/[0.08]" : "bg-surface")} style={{ boxShadow: `inset 0 0 0 1px color-mix(in oklab, ${color} ${tone === "warn" ? "28%" : "100%"}, transparent)` }}>
      <Icon aria-hidden size={14} className={cn("mt-0.5 shrink-0", tone === "warn" ? "text-warning" : "text-fg-subtle")} />
      <div className="min-w-0 flex-1 text-pretty wrap-anywhere">{children}</div>
      {/* In line with the first line of the text, however many there are. */}
      {action && <span className="-my-[5px] shrink-0">{action}</span>}
    </div>
  );
}

/** What counting misses right now, with what to do. */
export function HealthNotes({ h, projectId }: { h: IssueHealth; projectId: string }) {
  return (
    <>
      {h.problem && (
        <Note tone="warn">
          <span className="font-medium text-fg">New errors are not counted right now.</span> <SettingText text={h.problem.reason} scope={`project:${projectId}`} /> <DocsLink href={HELP.problem}>What to do</DocsLink>
        </Note>
      )}
      {h.dropped > 0 && (
        <Note>
          {full(h.dropped)} {h.dropped === 1 ? "line was" : "lines were"} not looked at since Kild started: they came faster than they could be read. The logs have all of them. <SettingText text="More room: issues.queue.max." /> <DocsLink href={HELP.dropped}>What to do</DocsLink>
        </Note>
      )}
    </>
  );
}

/** Whether errors are looked for, and who may turn that on. envId: only for this environment. */
export function useSwitch(projectId: string, h: IssueHealth, env?: { id: string; name: string }) {
  const user = useQuery(sessionQuery).data?.user;
  const workspace = useProjects().data?.projects.find((p) => p.id === projectId)?.workspaceId;
  const inProject = useMembers("project", projectId).data?.find((m) => m.userId === user?.id)?.role;
  const inWorkspace = useMembers("workspace", workspace).data?.find((m) => m.userId === user?.id)?.role;
  const instance = h.offBy === "issues.enabled";
  const admin = !!user && user.role !== "user";
  // As core/authz decides it: a role in the project wins over the one in its workspace.
  const may = admin || (!instance && (inProject ? inProject === "owner" : inWorkspace === "admin"));
  const where = instance ? "this instance" : env ? env.name : "this project";
  const ask = instance ? "Ask an instance admin to turn on issues.enabled." : "Ask an owner of this project to turn on issues.project.";
  return {
    title: `Errors are off for ${where}`,
    ask,
    body: `Kild does not look for stack traces in the logs. ${may ? `${h.offBy ?? "issues.project"} turned it off.` : ask}`,
    button: may && (
      <Button size="sm" icon={Power} onClick={() => turnOn(projectId, h.offBy, env?.id)}>
        Turn on for {where}
      </Button>
    ),
  };
}

export function OffState({ projectId, h, env }: { projectId: string; h: IssueHealth; env?: { id: string; name: string } }) {
  const s = useSwitch(projectId, h, env);
  return <EmptyState icon={Power} title={s.title} body={s.body} action={s.button} />;
}
/** The same below errors found before it was turned off. */
export function OffNote({ projectId, h, env }: { projectId: string; h: IssueHealth; env?: { id: string; name: string } }) {
  const s = useSwitch(projectId, h, env);
  return (
    <Note tone="warn" action={s.button}>
      <span className="font-medium text-fg">{s.title}.</span> <SettingText text={s.body} scope={`project:${projectId}`} />
    </Note>
  );
}
