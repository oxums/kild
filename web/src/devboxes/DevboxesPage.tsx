// /p/$projectId/devboxes: a project's dev boxes (D212, D291-D294), personal
// development environments from a repository and its devcontainer.json.
// Left: compact cards (name, repo@branch, state with loading.dev's trace
// spinner while booting or setting up and the classic one while an image
// builds, the setup step, the idle countdown or why it is not counting, and
// warnings). Right: the open dev box (DevboxDetail). Header: your quotas as
// meters, Mine / Everyone, Prebuilds and New dev box.
//
// Research: GitHub Codespaces (idle timeout, private-by-default forwarded
// ports, the codespace list's "..." menu), Gitpod's workspace list (state
// colours, stop and delete from each row's menu, 30 min inactivity), Coder's
// workspace schedule (a stop deadline shown and bumped by activity, sessions
// as activity), Apple HIG (compact list rows, context menus mirror visible
// controls). Every card action is also a button and a key: O editor, T shell,
// S start/stop, R rebuild, ⌘⌫ delete. Git credentials (D306) opens your own
// tokens per git host, which pushing from a dev box needs.
import { useQuery } from "@tanstack/react-query";
import { Boxes, Clock, Gpu, KeyRound, Laptop, Lock, MoreHorizontal, Plus, TriangleAlert, UserRound } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, type KeyboardEvent } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { setAppContext } from "@/app/context";
import { devboxesRoute } from "@/app/router";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { NodeTag } from "@/nodes/parts";
import { SandboxSshHost } from "@/sandboxes/SandboxSsh";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toneText } from "@/ui/status";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Devbox, DevboxLimits } from "./api";
import { CreateDevboxDialog } from "./CreateDevboxDialog";
import { DevboxDetail } from "./DevboxDetail";
import { IdleLine, StateMark } from "./parts";
import { deleteDevbox, devboxMenu, openEditor, rebuildDevbox, startDevbox, stopDevbox, type Me } from "./actions";
import { can, quotaFill, quotaOf, quotaText, stateLabel, stateTone, stepLabel } from "./logic";
import { GitCredentialsSheet } from "./GitCredentialsSheet";
import { PrebuildsSheet } from "./PrebuildsSheet";
import { useDevboxes, useDevboxesLive, useGitCredentialsLive } from "./queries";

/** The list's width: narrower in a small window, so the open dev box keeps its room. */
const LIST = "w-64 shrink-0 lg:w-80";

export type Pane = "overview" | "shell";

export function DevboxesRoute() {
  const { projectId } = devboxesRoute.useParams();
  const search = devboxesRoute.useSearch();
  const navigate = devboxesRoute.useNavigate();
  useEffect(() => setAppContext({ projectId, view: "other", selection: [] }), [projectId]);
  const set = (s: Partial<typeof search>) => void navigate({ search: (cur) => ({ ...cur, ...s }), replace: true });
  return (
    <DevboxesPage
      projectId={projectId}
      selected={search.box}
      pane={search.pane}
      creating={!!search.new}
      prebuilds={!!search.prebuilds}
      git={!!search.git}
      gitHost={search.gitHost}
      who={search.who}
      onWho={(who) => set({ who })}
      onSelect={(box, pane) => set({ box, pane })}
      onCreating={(o) => set({ new: o || undefined })}
      onPrebuilds={(o) => set({ prebuilds: o || undefined })}
      onGit={(o, host) => set({ git: o || undefined, gitHost: o ? host : undefined })}
    />
  );
}

/** You, as the actions see you: the list says whether you manage the project (canManage); the server still decides. */
export function useMe(canManage?: boolean): Me {
  const u = useQuery(sessionQuery).data?.user;
  return { id: u?.id ?? "", manager: canManage ?? (u?.role === "owner" || u?.role === "admin") };
}

function DevboxesPage(p: {
  projectId: string;
  selected?: string;
  pane?: Pane;
  creating: boolean;
  prebuilds: boolean;
  git: boolean;
  gitHost?: string;
  who?: "mine" | "all";
  onWho(who: "mine" | "all"): void;
  onSelect(id: string | undefined, pane?: Pane): void;
  onCreating(o: boolean): void;
  onPrebuilds(o: boolean): void;
  onGit(o: boolean, host?: string): void;
}) {
  useDevboxesLive(p.projectId);
  useGitCredentialsLive();
  const list = useDevboxes(p.projectId);
  const me = useMe(list.data?.canManage);
  const usual = useSetting("ui.devboxes.owner_filter");
  const who = p.who ?? usual;
  const project = useQuery({ ...projectsQuery, select: (d) => d.projects.find((x) => x.id === p.projectId) }).data;
  const all = list.data?.items ?? [];
  const items = who === "mine" ? all.filter((b) => b.ownerId === me.id) : all;
  const current = items.find((b) => b.id === p.selected) ?? (p.selected ? all.find((b) => b.id === p.selected) : items[0]);
  const limits = list.data?.limits;

  return (
    <div className="flex h-full flex-col gap-4 overflow-hidden px-2 pt-5 pb-4">
      <header className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <div className="flex w-72 items-baseline gap-3">
          <h1 className="shrink-0 font-display text-2xl font-semibold">Dev boxes</h1>
          <span className="truncate text-[13px] text-fg-subtle">{project?.name ?? " "}</span>
        </div>
        <div className="flex flex-1 flex-wrap items-center justify-end gap-x-3 gap-y-2">
          {limits ? <Quotas items={all} me={me.id} limits={limits} /> : list.isPending && <Skeleton fixed className="h-5 w-[280px] rounded-sm" /> /* its width decides whether the header has one row or two */}
          <Segmented
            size="sm"
            aria-label="Whose dev boxes"
            value={who}
            onChange={p.onWho}
            items={[
              { value: "mine", label: "Mine", icon: UserRound },
              { value: "all", label: "Everyone", icon: Boxes },
            ]}
          />
          <Tip content="Your own token per git host, so your dev boxes can push">
            <Button size="sm" icon={KeyRound} onClick={() => p.onGit(true)}>
              Git credentials
            </Button>
          </Tip>
          <Button size="sm" icon={Clock} onClick={() => p.onPrebuilds(true)}>
            Prebuilds
          </Button>
          <Tip content={limits && !limits.enabled ? "Dev boxes are off here (devbox.enabled)" : null}>
            <span className="inline-flex">
              <Button variant="primary" size="sm" icon={Plus} disabled={limits && !limits.enabled} onClick={() => p.onCreating(true)}>
                New dev box
              </Button>
            </span>
          </Tip>
        </div>
      </header>

      {list.isPending ? (
        // The same two panes and card size as the loaded page, so nothing moves when it arrives.
        <div className="flex min-h-0 flex-1 gap-4" aria-busy>
          <div className={cn("flex flex-col gap-1.5", LIST)}>
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-[81px] rounded-[12px]" />
            ))}
          </div>
          <Skeleton className="flex-1 rounded-lg" />
        </div>
      ) : list.error ? (
        <EmptyState icon={Laptop} title="Couldn't load dev boxes" body={errText(list.error)} action={<Button size="sm" onClick={() => list.refetch()}>Try again</Button>} />
      ) : limits && !limits.enabled && all.length === 0 ? (
        <EmptyState
          icon={Laptop}
          title="Dev boxes are off here"
          body="devbox.enabled is off for this project. An admin turns it on in Settings → Dev boxes, or on the Flags page."
        />
      ) : items.length === 0 ? (
        <EmptyState
          icon={Laptop}
          title={who === "mine" && all.length ? "None of these are yours" : "No dev boxes yet"}
          body="A dev box is your own development environment: a repository checked out in a sandbox set up from its devcontainer.json, with a browser editor, a shell and SSH for VS Code or JetBrains. It stops when idle and keeps its files."
          action={
            <div className="flex gap-2">
              {who === "mine" && all.length > 0 && (
                <Button size="sm" onClick={() => p.onWho("all")}>
                  Show everyone's
                </Button>
              )}
              <Button variant="primary" size="sm" icon={Plus} onClick={() => p.onCreating(true)}>
                New dev box
              </Button>
            </div>
          }
        />
      ) : (
        <div className="flex min-h-0 flex-1 gap-4">
          <ul className={cn("flex flex-col gap-1.5 overflow-y-auto pb-12", LIST)} aria-label="Dev boxes">
            <AnimatePresence initial={false}>
              {items.map((b) => (
                <Card key={b.id} b={b} me={me} ownerName={list.data?.owners?.[b.ownerId]} active={current?.id === b.id} onOpen={(pane) => p.onSelect(b.id, pane)} onGone={() => p.onSelect(undefined)} />
              ))}
            </AnimatePresence>
          </ul>
          <section className="flex min-w-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
            {current ? (
              <DevboxDetail key={current.id} b={current} me={me} pane={p.pane} onPane={(pane) => p.onSelect(current.id, pane)} onGone={() => p.onSelect(undefined)} onGit={(host) => p.onGit(true, host)} />
            ) : (
              <EmptyState icon={Laptop} title="This dev box is gone" body="It was deleted." action={<Button size="sm" onClick={() => p.onSelect(undefined)}>Show the others</Button>} />
            )}
          </section>
        </div>
      )}

      <CreateDevboxDialog projectId={p.projectId} open={p.creating} onOpenChange={p.onCreating} limits={limits} items={all} me={me.id} onCreated={(b) => p.onSelect(b.id, "overview")} />
      <PrebuildsSheet projectId={p.projectId} open={p.prebuilds} onOpenChange={p.onPrebuilds} />
      <GitCredentialsSheet open={p.git} onOpenChange={(o) => p.onGit(o)} host={p.gitHost} />
      <SandboxSshHost />
    </div>
  );
}

/** Your quotas as small meters: "1 of 2 running", "3 of 10", disk. */
function Quotas({ items, me, limits }: { items: Devbox[]; me: string; limits: DevboxLimits }) {
  const q = quotaOf(items, me);
  return (
    <div className="flex items-center gap-3" aria-label="Your dev box quotas">
      <Meter label={quotaText(q.running, limits.maxRunning, "running")} fill={quotaFill(q.running, limits.maxRunning)} tip="Yours running or starting now (devbox.user.max_running). Stopped ones keep their files and don't count." />
      <Meter label={quotaText(q.total, limits.maxTotal, "dev boxes")} fill={quotaFill(q.total, limits.maxTotal)} tip="All of yours here (devbox.user.max_total)." />
      {limits.maxDiskBytes > 0 && (
        <Meter label={`${bytes(q.diskBytes)} of ${bytes(limits.maxDiskBytes)}`} fill={quotaFill(q.diskBytes, limits.maxDiskBytes)} tip="Disk your dev boxes reserve (devbox.user.max_disk)." />
      )}
    </div>
  );
}

function Meter({ label, fill, tip }: { label: string; fill: number; tip: string }) {
  const full = fill >= 1;
  return (
    <Tip content={tip}>
      <span className="flex flex-col gap-1" aria-label={`${label}. ${tip}`}>
        <span className={cn("text-2xs leading-3 tabular-nums transition-colors duration-[calc(200ms*var(--k-dur,1))]", full ? "text-warning" : "text-fg-subtle")}>{label}</span>
        <span className="block h-1 w-20 overflow-hidden rounded-full bg-surface-3">
          <span
            className={cn("block h-full w-full origin-left rounded-full transition-[scale,background-color] duration-[calc(400ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)]", full ? "bg-warning" : "bg-fg-muted")}
            style={{ scale: `${fill} 1` }}
          />
        </span>
      </span>
    </Tip>
  );
}

function Card({ b, me, ownerName, active, onOpen, onGone }: { b: Devbox; me: Me; ownerName?: string; active: boolean; onOpen(pane?: Pane): void; onGone(): void }) {
  const spring = useSpring("snappy");
  const entries = () => devboxMenu(b, me, () => onOpen("shell"), onGone);
  const menu = useContextMenu(entries);
  const c = can(b, me);
  const mine = b.ownerId === me.id;
  const warn = b.removedAt ? "Its owner left the project: it will be deleted soon." : b.notice;
  const swallow = () => {};
  // Keys act on the focused card; never animated (they repeat).
  const onKey = (e: KeyboardEvent<HTMLButtonElement>) => {
    if (e.altKey || e.nativeEvent.isComposing) return;
    const k = e.key.toLowerCase();
    const run = (why: string | false, f: () => void) => {
      e.preventDefault();
      if (!why) f();
    };
    if ((e.metaKey || e.ctrlKey) && (k === "backspace" || k === "delete")) return run(c.delete, () => void deleteDevbox(b).then((g) => g && onGone(), swallow));
    if (e.metaKey || e.ctrlKey || e.shiftKey) return;
    if (k === "o") run(c.open, () => void openEditor(b));
    else if (k === "t") run(c.shell, () => onOpen("shell"));
    else if (k === "r") run(c.rebuild, () => void rebuildDevbox(b).catch(swallow));
    else if (k === "s" && b.state === "stopped") run(c.start, () => void startDevbox(b).catch(swallow));
    else if (k === "s") run(c.stop, () => void stopDevbox(b, me).catch(swallow));
  };
  const step = b.state === "setting_up" || b.state === "creating" ? stepLabel(b.step) : "";
  return (
    <motion.li layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring} className="group relative">
      <button
        type="button"
        onClick={() => onOpen()}
        onContextMenu={menu}
        onKeyDown={onKey}
        aria-current={active || undefined}
        aria-keyshortcuts="O T S R Meta+Backspace"
        className={cn(
          "flex w-full flex-col gap-1 rounded-[12px] px-3 py-2.5 text-left outline-none transition-[background-color,box-shadow,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.98] focus-visible:ring-2 focus-visible:ring-accent",
          active ? "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]" : "hover:bg-tint/[0.04]",
        )}
      >
        <span className="flex items-center gap-2 pr-7">
          <StateMark b={b} />
          <Truncated className="min-w-0 flex-1 text-[13px] font-medium text-fg">{b.name}</Truncated>
          {b.gpu && (
            <Tip content="It has a GPU for itself until it stops">
              <Gpu size={13} className="shrink-0 text-fg-subtle" aria-label="Has a GPU" />
            </Tip>
          )}
          <NodeTag name={b.nodeName} />
          {warn && (
            <Tip content={warn}>
              <TriangleAlert size={13} className="shrink-0 text-warning" aria-label={warn} />
            </Tip>
          )}
          {!mine && (
            <Tip content={`${ownerName ?? "Someone else"}'s: only they open it`}>
              <Lock size={12} className="shrink-0 text-fg-subtle" aria-label={`${ownerName ?? "Someone else"}'s`} />
            </Tip>
          )}
        </span>
        <Truncated className="ml-[22px] font-mono text-2xs text-fg-subtle">
          {b.repository}
          {b.branch && <span className="text-fg-muted">@{b.branch}</span>}
        </Truncated>
        {/* One reserved line: state, step, countdown and failures swap in place. */}
        <span className="flex h-4 items-center gap-1.5 pl-[22px] text-2xs leading-4">
          <span className={cn("shrink-0", toneText[stateTone(b.state)])}>{stateLabel[b.state]}</span>
          {step ? (
            <span className="truncate text-fg-subtle">· {step}</span>
          ) : b.state === "running" ? (
            <>
              <span className="text-fg-subtle">·</span>
              <IdleLine b={b} className="truncate" />
            </>
          ) : b.state === "setup_failed" || b.state === "failed" ? (
            <Truncated className="min-w-0 text-fg-subtle">· {b.message || "See its log"}</Truncated>
          ) : null}
        </span>
      </button>
      <span className="absolute top-2 right-2 opacity-0 transition-opacity duration-[calc(140ms*var(--k-dur,1))] group-focus-within:opacity-100 group-hover:opacity-100 has-[[aria-expanded=true]]:opacity-100 [@media(hover:none)]:opacity-100">
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label={`More for ${b.name}`} size="icon-sm" icon={MoreHorizontal} />} />
      </span>
    </motion.li>
  );
}
