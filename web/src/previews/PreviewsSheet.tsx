// PR environments of a project: one per open pull request, with its URLs.
// Same-repo PRs deploy on every push and go away on merge or close (Railway PR
// environments, Render preview environments); fork PRs wait here until a
// maintainer approves a commit, then build without secrets or build cache
// (GitHub's "approve workflows from public forks").
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, Check, Copy, ExternalLink, GitFork, GitPullRequest, Trash2 } from "lucide-react";
import { useState } from "react";
import { hereMention, mentionItem } from "@/assistant/mention-menu";
import { previewsKey } from "@/envs/api";
import { ErrorNote } from "@/envs/parts";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { copy, errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { previewsApi, type Preview, type PreviewList, type PreviewState } from "./api";

const chip: Record<PreviewState, { label: string; cls: string }> = {
  awaiting_approval: { label: "Needs approval", cls: "bg-warning/15 text-warning" },
  active: { label: "Live", cls: "bg-live/15 text-live" },
  closing: { label: "Removing", cls: "bg-tint/[0.07] text-fg-muted" },
};

const short = (sha?: string) => (sha ?? "").slice(0, 7);

export function PreviewsSheet({ projectId, focus, open, onClose }: { projectId: string; focus?: string; open: boolean; onClose: () => void }) {
  const q = useQuery({ queryKey: previewsKey(projectId), queryFn: () => previewsApi.list(projectId), enabled: open });
  const qc = useQueryClient();
  const [error, setError] = useState<string | null>(null);
  const enabled = q.data?.settings.enabled ?? false;
  const list = [...(q.data?.previews ?? [])].sort((a, b) => Number(b.state === "awaiting_approval") - Number(a.state === "awaiting_approval") || b.number - a.number);

  const toggle = async (on: boolean) => {
    setError(null);
    qc.setQueryData<PreviewList>(previewsKey(projectId), (d) => (d ? { ...d, settings: { ...d.settings, enabled: on } } : d));
    try {
      await previewsApi.setEnabled(projectId, on);
    } catch (e) {
      qc.setQueryData<PreviewList>(previewsKey(projectId), (d) => (d ? { ...d, settings: { ...d.settings, enabled: !on } } : d));
      setError(errorText(e));
    }
  };

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="PR environments"
      description={q.data ? `Copies of “${q.data.settings.baseEnvironment}” for each open pull request.` : "A preview environment for each open pull request."}
    >
      <div className="flex flex-col gap-4">
        <label htmlFor="previews-enabled" className="flex items-center gap-3 rounded-md bg-surface-2/60 px-3 py-2.5">
          <GitPullRequest size={16} className={enabled ? "text-live" : "text-fg-subtle"} aria-hidden />
          <div className="min-w-0 flex-1">
            <div className="text-fg">Create for new pull requests</div>
            <div className="text-xs text-pretty text-fg-muted">Services that follow the pull request's repository build its branch. Existing previews stay until their PR closes.</div>
          </div>
          <Switch id="previews-enabled" checked={enabled} disabled={!q.data} onCheckedChange={(v) => void toggle(v)} aria-label="Create PR environments" />
        </label>
        <ErrorNote text={error} />
        {q.isPending ? (
          <div className="flex flex-col gap-2">
            {[0, 1].map((i) => (
              <Skeleton key={i} className="h-24 w-full" />
            ))}
          </div>
        ) : q.error ? (
          <ErrorNote text={errorText(q.error)} />
        ) : list.length === 0 ? (
          <EmptyState
            icon={GitPullRequest}
            title="No PR environments"
            body={
              enabled
                ? "Open a pull request on a repository a service here deploys from. Its environment appears here within seconds."
                : "Turn this on, connect the repository through a GitHub source, and every pull request gets its own environment and URL."
            }
          />
        ) : (
          <ul className="flex flex-col gap-2">
            {list.map((p, i) => (
              <Card key={p.environmentId} p={p} index={i} focused={p.environmentId === focus} onNavigate={onClose} />
            ))}
          </ul>
        )}
      </div>
    </Sheet>
  );
}

function Card({ p, index, focused, onNavigate }: { p: Preview; index: number; focused: boolean; onNavigate: () => void }) {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const waiting = p.state === "awaiting_approval";
  const prUrl = p.repository && p.source.includes("github") ? `https://github.com/${p.repository}/pull/${p.number}` : undefined;

  const openEnv = () => {
    onNavigate();
    void navigate({ to: "/p/$projectId/e/$envId", params: { projectId: p.projectId, envId: p.environmentId } });
  };
  const approve = async () => {
    const ok = await confirm({
      title: `Build commit ${short(p.headSha)} from ${p.author ?? "a fork"}?`,
      body: "Code from forks is untrusted. It builds without the environment's secrets and without build cache, but it runs and is reachable at its URL. Read the changes first. Each later push needs a new approval.",
      confirmLabel: "Approve and build",
    });
    if (!ok) return;
    try {
      await previewsApi.approve(p.environmentId, p.headSha ?? "");
      void qc.invalidateQueries({ queryKey: previewsKey(p.projectId) });
      toast({ title: `Building PR #${p.number}`, tone: "success" });
    } catch (e) {
      toast({ title: "Couldn't approve", description: errorText(e), tone: "danger" });
    }
  };
  const remove = async () => {
    const ok = await confirm({
      title: `Remove the environment of PR #${p.number}?`,
      body: "Its services stop now and the environment and its data are deleted shortly after. A later push to the pull request creates it again.",
      confirmLabel: "Remove",
      danger: true,
      typeToConfirm: p.name,
    });
    if (!ok) return;
    try {
      await previewsApi.remove(p.environmentId, p.name);
      void qc.invalidateQueries({ queryKey: previewsKey(p.projectId) });
    } catch (e) {
      toast({ title: "Couldn't remove it", description: errorText(e), tone: "danger" });
    }
  };

  const menu = useContextMenu(() => [
    { kind: "item", label: "Open environment", icon: ArrowUpRight, onSelect: openEnv },
    mentionItem(hereMention(p.environmentId)),
    ...(p.urls[0] ? [{ kind: "item" as const, label: "Open URL", icon: ExternalLink, onSelect: () => void window.open(p.urls[0]!.url, "_blank", "noopener") }] : []),
    ...(p.urls[0] ? [{ kind: "item" as const, label: "Copy URL", icon: Copy, onSelect: () => void copy(p.urls[0]!.url, "URL") }] : []),
    ...(prUrl ? [{ kind: "item" as const, label: "Open pull request", icon: GitPullRequest, onSelect: () => void window.open(prUrl, "_blank", "noopener") }] : []),
    { kind: "separator" },
    { kind: "item", label: `Approve ${short(p.headSha)}…`, icon: Check, disabled: !waiting ? "Only fork PRs wait for approval" : !p.canAct ? "Needs deploy rights on the project" : false, onSelect: () => void approve() },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: p.state === "closing" ? "Already being removed" : !p.canAct ? "Needs deploy rights on the project" : false, onSelect: () => void remove() },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every entry has a button or link
    <li
      onContextMenu={menu}
      className={cn("k-rise rounded-lg bg-surface-2/50 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]", focused && "shadow-[0_0_0_1.5px_var(--color-accent)]", p.state === "closing" && "opacity-60")}
      style={{ animationDelay: `${Math.min(index, 8) * 30}ms` }}
    >
      <div className="flex items-center gap-2 text-[13px]">
        <span className="shrink-0 font-mono text-fg-subtle tabular-nums">#{p.number}</span>
        <span className="truncate text-fg">{p.title || p.headRef || p.name}</span>
        {p.fork && (
          <span className="flex shrink-0 items-center gap-1 rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">
            <GitFork size={10} aria-hidden /> fork
          </span>
        )}
        <span className={cn("ml-auto shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium", chip[p.state].cls)}>{chip[p.state].label}</span>
      </div>
      <div className="mt-0.5 truncate text-2xs text-fg-subtle">
        {p.author ?? "someone"} · {p.headRef ?? "?"} @ <span className="font-mono">{short(p.headSha)}</span> · {p.name} · updated {ago(p.updatedAt)}
      </div>
      {p.urls.length > 0 && !waiting && (
        <div className="mt-1.5 flex flex-wrap gap-1.5">
          {p.urls.map((u) => (
            <a
              key={u.url}
              href={u.url}
              target="_blank"
              rel="noopener noreferrer"
              className="k-ring inline-flex h-6 max-w-full items-center gap-1 rounded-sm bg-surface-3 px-2 font-mono text-2xs text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97]"
            >
              <span className="truncate">{u.url.replace(/^https?:\/\//, "")}</span>
              <ExternalLink size={10} aria-hidden className="shrink-0" />
            </a>
          ))}
        </div>
      )}
      {p.note && <p className="mt-1.5 text-xs text-pretty text-fg-muted">{p.note}</p>}
      <div className="mt-2 flex items-center gap-1.5">
        <Button size="sm" variant="ghost" icon={ArrowUpRight} onClick={openEnv}>
          Open
        </Button>
        <span className="ml-auto" />
        {p.canAct && p.state !== "closing" && (
          <Button size="sm" variant="ghost" icon={Trash2} onClick={remove}>
            Remove
          </Button>
        )}
        {waiting && p.canAct && (
          <Button size="sm" variant="primary" icon={Check} onClick={approve}>
            Approve {short(p.headSha)}
          </Button>
        )}
      </div>
    </li>
  );
}
