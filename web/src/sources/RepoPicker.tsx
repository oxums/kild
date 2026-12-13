// The repo picker under Add → GitHub repository: every repository the
// instance's GitHub App can see, across its installations, filtered by what is
// typed in the Repository field. The field stays the combobox (focus never
// leaves it, aria-activedescendant points at the active row), so pasting a URL
// still works and typing always filters.
//
// Research: WAI-ARIA APG "Combobox" pattern with a listbox popup (focus stays
// in the input; ↑/↓ move, Enter accepts; Home/End only once the list is in
// use, so they still move the caret otherwise); Vercel's import list (search,
// owner avatars, "Adjust GitHub App permissions" in the list's footer, search
// again after granting — done here on window focus); Railway's repo list
// ("Configure GitHub App"); Coolify's "Update Repositories"; NN/g "Skeleton
// Screens 101" (fixed-height rows, the box keeps its size while loading).
import { useVirtualizer } from "@tanstack/react-virtual";
import { AlertCircle, Check, Copy, ExternalLink, GitBranch, Info, Lock, Plus, SearchX } from "lucide-react";
import { motion } from "motion/react";
import { Link } from "@tanstack/react-router";
import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent, type ReactNode, type RefObject } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Kbd } from "@/ui/kbd";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { addRepositories, openOnGitHub } from "./actions";
import { filterRepos, moveActive, pickerQuery, pickerState, repoRef, reposLabel, scrollFor, since, sortRepos, type PickerState } from "./logic";
import { AccountChip, Avatar, CreateAppButton, GitHubMark } from "./parts";
import { useGitHubRepos, useGitHubSources } from "./queries";
import type { GitHubAccount, GitHubApp, GitHubRepo } from "./types";

/** Row height in px: fixed, so skeletons, real rows and the virtual list line up exactly. */
const ROW = 34;
const HEAD = 32;

interface Options {
  enabled: boolean;
  /** The Repository field's text. */
  value: string;
  projectId: string;
  onPick(r: GitHubRepo): void;
}

/** State for the picker plus the props that make the Repository field its combobox. */
export function useRepoPicker({ enabled, value, projectId, onPick }: Options) {
  const listId = useId();
  const src = useGitHubSources();
  const s = enabled ? src.data : undefined;
  // canUse is the instance-wide answer; a workspace can override sources.github.share, so the
  // project-scoped repository list decides (403 source_not_shared below).
  let state: PickerState = enabled ? pickerState(s && { ...s, canUse: true }, src.isLoading, !!src.error) : "error";
  const every = useSetting("ui.sources.refresh_interval");
  const repos = useGitHubRepos(projectId, enabled && state === "ready", every);
  const code = repos.error instanceof ApiError ? repos.error.code : undefined;
  // 403 source_not_shared: sources.github.share (instance-wide or per workspace) keeps this user out.
  const notShared = code === "source_not_shared";
  if (state === "ready" && notShared) state = "not-shared";
  else if (state === "ready" && code === "no_github_app") state = "no-app";
  // A failed background refresh keeps the list it had; only a list that never loaded is an error.
  else if (state === "ready" && repos.error && !repos.data) state = "error";
  const yoursFirst = useSetting("ui.sources.yours_first");
  const { filter, selected } = pickerQuery(value);
  const items = repos.data?.items;
  const rows = useMemo(() => filterRepos(sortRepos(items ?? [], yoursFirst), filter), [items, yoursFirst, filter]);

  // The active row resets whenever the filter changes: the best match when filtering, none otherwise.
  const [cursor, setCursor] = useState({ filter, i: -1 });
  const active = cursor.filter === filter ? Math.min(cursor.i, rows.length - 1) : filter ? 0 : -1;
  const setActive = (i: number) => setCursor({ filter, i });
  const scrollRef = useRef<HTMLDivElement>(null);
  const reveal = (i: number) => {
    const el = scrollRef.current;
    if (el && i >= 0) el.scrollTop = scrollFor(i, ROW, el.scrollTop, el.clientHeight);
  };
  const visible = useSetting("ui.sources.picker_rows");
  const ready = state === "ready" && !!repos.data;

  const pick = (r: GitHubRepo) => {
    onPick(r);
    setCursor({ filter: "", i: -1 });
  };

  const onKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (!ready || !rows.length || e.altKey || e.metaKey || e.ctrlKey) return;
    // Home/End belong to the caret until the list is in use (APG combobox).
    if ((e.key === "Home" || e.key === "End") && active < 0) return;
    const next = moveActive(e.key, active, rows.length, visible);
    if (next !== undefined) {
      e.preventDefault();
      setActive(next);
      reveal(next);
      return;
    }
    // Enter picks the active row; on a row already in the field it falls through and adds (Enter, Enter).
    const r = rows[active];
    if (e.key === "Enter" && !e.shiftKey && r && repoRef(r) !== value.trim()) {
      e.preventDefault();
      e.stopPropagation();
      pick(r);
    }
  };

  const activeRow = ready && active >= 0 ? rows[active] : undefined;
  const inputProps = enabled
    ? {
        role: "combobox" as const,
        "aria-expanded": ready,
        "aria-controls": ready ? listId : undefined,
        "aria-autocomplete": "list" as const,
        "aria-activedescendant": activeRow ? `${listId}-${activeRow.id}` : undefined,
        onKeyDown,
      }
    : {};

  const app = s?.apps[0];
  const element = enabled ? (
    <PickerBox
      state={state}
      loading={src.isLoading || repos.isLoading}
      error={src.error ?? (notShared || code === "no_github_app" ? null : repos.error)}
      notShared={notShared ? repos.error : null}
      canManage={!!s?.canManage}
      app={app}
      apps={s?.apps ?? []}
      account={s?.account ?? null}
      connectUrl={s?.connectUrl ?? ""}
      problems={repos.data?.problems ?? []}
      rows={rows}
      total={items?.length ?? 0}
      filter={filter}
      selected={selected}
      active={active}
      setActive={setActive}
      pick={pick}
      listId={listId}
      scrollRef={scrollRef}
      visible={visible}
      projectId={projectId}
      retry={() => void (src.error ? src.refetch() : repos.refetch())}
    />
  ) : null;
  return { inputProps, element };
}

interface BoxProps {
  state: PickerState;
  loading: boolean;
  error: unknown;
  notShared: unknown;
  canManage: boolean;
  app?: GitHubApp;
  apps: GitHubApp[];
  account: GitHubAccount | null;
  connectUrl: string;
  problems: string[];
  rows: GitHubRepo[];
  total: number;
  filter: string;
  selected?: string;
  active: number;
  setActive(i: number): void;
  pick(r: GitHubRepo): void;
  listId: string;
  scrollRef: RefObject<HTMLDivElement | null>;
  visible: number;
  projectId: string;
  retry(): void;
}

function Note({ icon: I, tone, children }: { icon: typeof Info; tone?: "danger"; children: ReactNode }) {
  return (
    <div className={cn("k-rise mb-3 flex gap-2 rounded-md px-3 py-2.5 text-xs text-pretty shadow-[0_0_0_1px_var(--color-line)]", tone === "danger" ? "text-danger" : "text-fg-subtle")}>
      <I size={13} aria-hidden className="mt-px shrink-0" />
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

function PickerBox(p: BoxProps) {
  const paste = "Public repositories still work by pasting their URL above.";
  if (p.state === "error" && !p.loading)
    return (
      <Note icon={AlertCircle} tone="danger">
        Couldn't list GitHub repositories. {p.error ? errorText(p.error) : ""}{" "}
        <button type="button" className="text-accent hover:underline" onClick={p.retry}>
          Try again
        </button>
        <span className="text-fg-subtle"> · {paste}</span>
      </Note>
    );
  if (p.state === "no-app")
    return p.canManage ? (
      <div className="k-rise mb-3 flex items-start gap-3 rounded-md px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <GitHubMark size={18} className="mt-0.5 text-fg" />
        <div className="flex min-w-0 flex-1 flex-col gap-2">
          <p className="text-xs text-pretty text-fg-subtle">
            <span className="text-fg">Connect GitHub</span> to pick from your repositories, deploy private ones and redeploy on every push. One click: GitHub asks you to confirm, then
            where to install it.
          </p>
          <CreateAppButton size="xs" />
        </div>
      </div>
    ) : (
      <Note icon={Info}>Ask an admin to connect GitHub (Settings → Sources) to pick from private repositories. {paste}</Note>
    );
  if (p.state === "not-shared")
    return (
      <Note icon={Lock}>
        {p.notShared ? errorText(p.notShared) : "GitHub repositories aren't shared with you."} The setting is{" "}
        <Link to="/settings" search={{ q: "sources.github.share" }} className="font-mono text-[11px] text-accent hover:underline">
          sources.github.share
        </Link>
        , set for the whole instance or per workspace by an admin. {paste}
      </Note>
    );
  if (p.state === "no-install" && p.app)
    return (
      <div className="k-rise mb-3 flex items-center gap-3 rounded-md px-3 py-2.5 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
        <GitHubMark size={16} className="text-fg" />
        <span className="flex-1 text-pretty">The GitHub App isn't installed on any account yet, so it can't see repositories.</span>
        <Button size="xs" variant="primary" onClick={() => addRepositories(p.app!, p.projectId)}>
          Install it on an account
        </Button>
      </div>
    );
  return <ReadyBox {...p} />;
}

function ReadyBox(p: BoxProps) {
  const loading = p.loading && !p.total;
  const height = p.visible * ROW;
  return (
    <div className="mb-3 overflow-hidden rounded-md bg-canvas/40 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2 border-b border-line px-2.5 text-xs text-fg-subtle" style={{ height: HEAD }}>
        <GitHubMark size={13} className="text-fg-muted" />
        {loading ? <Skeleton className="h-3 w-40" /> : <span className="truncate tabular">{p.filter ? `${p.rows.length} of ${reposLabel(p.apps)}` : reposLabel(p.apps)}</span>}
        <span className="ml-auto flex min-w-0 items-center">
          <AccountChip account={p.account} connectUrl={p.connectUrl} compact />
        </span>
      </div>
      {loading ? (
        <div aria-hidden style={{ height }} className="overflow-hidden">
          {Array.from({ length: p.visible }, (_, i) => (
            <div key={i} className="flex items-center gap-2.5 px-2.5" style={{ height: ROW }}>
              <Skeleton className="size-[18px] rounded-full" />
              <Skeleton className={cn("h-3", ["w-1/3", "w-1/2", "w-2/5", "w-1/4"][i % 4])} />
              <Skeleton className="ml-auto h-3 w-20" />
            </div>
          ))}
        </div>
      ) : (
        <List {...p} height={height} />
      )}
      <div className="flex h-8 items-center gap-2 border-t border-line pr-2.5 pl-1">
        {p.app && (
          <Tip content="Opens GitHub in a new tab: install the app on another account or organization, or grant it more repositories. The list updates when you come back.">
            <Button size="xs" variant="ghost" icon={Plus} onClick={() => addRepositories(p.app!, p.projectId)}>
              Add repositories…
            </Button>
          </Tip>
        )}
        {p.problems.length > 0 && (
          <Tip content={p.problems.join(" · ")}>
            <span className="inline-flex min-w-0 items-center gap-1 text-2xs text-warning">
              <Info size={11} aria-hidden className="shrink-0" />
              <span className="truncate">
                {p.problems.length === 1 ? "1 account couldn't be read" : `${p.problems.length} accounts couldn't be read`}: the rest are listed
              </span>
            </span>
          </Tip>
        )}
        <span className="ml-auto flex shrink-0 items-center gap-1.5 text-2xs text-fg-subtle">
          <Kbd keys={["up"]} />
          <Kbd keys={["down"]} />
          <Kbd keys={["enter"]} /> pick
        </span>
      </div>
    </div>
  );
}

function List(p: BoxProps & { height: number }) {
  const threshold = useSetting("ui.sources.virtualize_after");
  const virtual = p.rows.length > threshold;
  // oxlint-disable-next-line react-hooks/incompatible-library -- the virtualizer is read during render only
  const v = useVirtualizer({ count: p.rows.length, getScrollElement: () => p.scrollRef.current, estimateSize: () => ROW, overscan: 8, enabled: virtual });
  const indexes = virtual ? v.getVirtualItems().map((x) => x.index) : p.rows.map((_, i) => i);
  const spring = useSpring("snappy");

  // Rows that appear after the first load (granted on GitHub, picked up by a refresh) slide in.
  const seen = useRef<Set<string> | null>(null);
  const [fresh, setFresh] = useState<Set<string>>(() => new Set());
  const ids = p.rows.map((r) => r.id).join(",");
  useEffect(() => {
    const all = ids ? ids.split(",") : [];
    if (!seen.current) {
      seen.current = new Set(all);
      return;
    }
    const added = all.filter((id) => !seen.current!.has(id));
    for (const id of added) seen.current.add(id);
    if (added.length) setFresh(new Set(added));
  }, [ids]);

  // Keep the picked repository in view when the list shows everything.
  const selIndex = p.selected && !p.filter ? p.rows.findIndex((r) => r.fullName.toLowerCase() === p.selected) : -1;
  useEffect(() => {
    const el = p.scrollRef.current;
    if (el && selIndex >= 0) el.scrollTop = scrollFor(selIndex, ROW, el.scrollTop, el.clientHeight);
  }, [selIndex, p.scrollRef]);

  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the popup of the Repository combobox; <select> can't hold rows like these
    <div ref={p.scrollRef} id={p.listId} role="listbox" aria-label="GitHub repositories" style={{ height: p.height }} className="relative overflow-y-auto overscroll-contain">
      {p.rows.length === 0 ? (
        <div className="k-rise flex h-full flex-col items-center justify-center gap-1.5 px-6 text-center text-xs text-fg-subtle">
          <SearchX size={16} aria-hidden />
          <span>
            {p.total ? (
              <>
                No repository matches “<span className="text-fg-muted">{p.filter}</span>”.
              </>
            ) : (
              "The GitHub App can't see any repositories yet."
            )}{" "}
            Paste its URL, or grant the app access with Add repositories.
          </span>
        </div>
      ) : (
        <div style={{ height: p.rows.length * ROW }} className="relative">
          {indexes.map((i) => {
            const r = p.rows[i]!;
            return (
              <RepoRow
                key={r.id}
                r={r}
                top={i * ROW}
                id={`${p.listId}-${r.id}`}
                active={i === p.active}
                selected={r.fullName.toLowerCase() === p.selected}
                fresh={fresh.has(r.id)}
                spring={spring}
                onHover={() => i !== p.active && p.setActive(i)}
                onPick={() => p.pick(r)}
                app={p.app}
                projectId={p.projectId}
              />
            );
          })}
        </div>
      )}
    </div>
  );
}

function RepoRow({
  r,
  top,
  id,
  active,
  selected,
  fresh,
  spring,
  onHover,
  onPick,
  app,
  projectId,
}: {
  r: GitHubRepo;
  top: number;
  id: string;
  active: boolean;
  selected: boolean;
  fresh: boolean;
  spring: ReturnType<typeof useSpring>;
  onHover(): void;
  onPick(): void;
  app?: GitHubApp;
  projectId: string;
}) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Use this repository", icon: Check, onSelect: onPick },
    { kind: "item", label: "Open on GitHub", icon: ExternalLink, onSelect: () => openOnGitHub(r.webUrl || `https://github.com/${r.fullName}`) },
    { kind: "item", label: "Copy owner/name", icon: Copy, onSelect: () => void copy(r.fullName, "owner/name") },
    { kind: "separator" },
    { kind: "item", label: "Add repositories…", icon: Plus, disabled: app ? false : "No GitHub App", onSelect: () => app && addRepositories(app, projectId) },
  ]);
  const pushed = since(r.pushedAt);
  return (
    <motion.div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rows of a virtualised listbox; <option> can't hold this layout
      role="option"
      id={id}
      aria-selected={active}
      initial={fresh ? { opacity: 0, x: -8 } : false}
      animate={{ opacity: 1, x: 0 }}
      transition={spring}
      onMouseMove={onHover}
      // Keeps focus in the Repository field: it is the combobox.
      onMouseDown={(e) => e.preventDefault()}
      onClick={onPick}
      onContextMenu={menu}
      style={{ top, height: ROW }}
      className="absolute inset-x-0 flex cursor-default items-center gap-2.5 px-2.5 text-xs select-none"
    >
      {active && <motion.span layoutId="k-repo-active" transition={spring} className="absolute inset-x-1 inset-y-0.5 rounded-sm bg-white/[0.06]" />}
      {fresh && <span aria-hidden className="k-menu-flash absolute inset-x-1 inset-y-0.5 rounded-sm bg-accent/10" />}
      <span className="relative flex min-w-0 flex-1 items-center gap-2">
        <Avatar src={r.ownerAvatarUrl} login={r.owner} />
        <span className="min-w-0 shrink truncate text-[13px]">
          <span className="text-fg-subtle">{r.owner}/</span>
          <span className={selected ? "text-accent" : "text-fg"}>{r.name}</span>
          {selected && <span className="sr-only"> (in the field)</span>}
        </span>
        {r.private && <Lock size={11} aria-label="Private" className="shrink-0 text-fg-subtle" />}
        {r.yours && (
          <Tip content="You can push to it (your connected GitHub account)">
            <span className="size-1.5 shrink-0 rounded-full bg-accent" aria-label="Yours" />
          </Tip>
        )}
        {r.description && <span className="min-w-0 flex-1 truncate text-fg-subtle">{r.description}</span>}
      </span>
      <span className="relative flex shrink-0 items-center gap-1 font-mono text-2xs text-fg-subtle">
        <GitBranch size={10} aria-hidden />
        {r.defaultBranch}
      </span>
      {pushed && <span className="relative w-16 shrink-0 text-right text-2xs text-fg-subtle tabular">{pushed}</span>}
      <Check size={13} aria-hidden className={cn("relative shrink-0 text-accent transition-[opacity,scale] duration-150 ease-out", selected ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
    </motion.div>
  );
}
