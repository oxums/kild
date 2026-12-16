// Coding task operations shared by the context menus, the header buttons and
// the palette (coding.*, nav.coding): each confirms what is dangerous,
// updates the cache from the answer and explains failures (what/why/fix).
import { Ban, Code2, Copy, ExternalLink, GitPullRequest, Plus, Trash2 } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";
import { copy } from "@/sandboxes/actions";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { codingApi, type CodingTask } from "./api";
import { busy, can } from "./logic";
import { dropTask, putTask } from "./queries";

export async function cancelTask(t: CodingTask) {
  const ok = await confirm({
    title: `Stop "${t.title}"?`,
    body: "The agent stops at once. Its changes stay in the paused sandbox until you delete the task; no pull request is opened.",
    confirmLabel: "Stop task",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(codingApi.cancel(t.id), {
    loading: "Stopping…",
    success: (x) => (putTask(x), { title: "Task stopped" }),
    error: "Couldn't stop the task",
  });
}

export async function deleteTask(t: CodingTask): Promise<boolean> {
  const ok = await confirm({
    title: `Delete "${t.title}"?`,
    body: busy(t.state)
      ? "It is still running: the agent stops, and its sandbox and transcript are deleted for good. An open pull request stays open."
      : "Its sandbox and transcript are deleted for good. An open pull request stays open on the forge.",
    confirmLabel: "Delete task",
    danger: true,
    hold: busy(t.state),
  });
  if (!ok) return false;
  await toast.promise(codingApi.remove(t.id), {
    loading: "Deleting…",
    success: () => (dropTask(t.environmentId, t.id), { title: "Task deleted" }),
    error: "Couldn't delete the task",
  });
  return true;
}

export async function proposeTask(t: CodingTask) {
  await toast.promise(codingApi.propose(t.id), {
    loading: "Opening the pull request…",
    success: (x) => (putTask(x), { title: "Opening the pull request", description: `${t.changed?.length ?? 0} changed files go to ${t.branch} on ${t.repository}.` }),
    error: "Couldn't open the pull request",
  });
}

export function openPR(t: CodingTask) {
  if (t.pullRequest) window.open(t.pullRequest.url, "_blank", "noopener");
}

/** The task's context menu: the same actions as its header buttons. */
export function taskMenu(t: CodingTask, onGone?: () => void): MenuEntry[] {
  const c = can(t);
  return [
    { kind: "item", label: "Open pull request", icon: ExternalLink, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => openPR(t) },
    { kind: "item", label: "Open pull request now", icon: GitPullRequest, disabled: c.propose, onSelect: () => void proposeTask(t).catch(() => {}) },
    { kind: "separator" },
    { kind: "item", label: "Copy branch", icon: Copy, onSelect: () => copy(t.branch, "Branch") },
    { kind: "item", label: "Copy prompt", icon: Copy, onSelect: () => copy(t.prompt, "Prompt") },
    { kind: "item", label: "Copy pull request link", icon: Copy, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => copy(t.pullRequest!.url, "Link") },
    { kind: "separator" },
    { kind: "item", label: "Stop", icon: Ban, disabled: c.cancel, onSelect: () => void cancelTask(t).catch(() => {}) },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteTask(t).then((gone) => gone && onGone?.(), () => {}) },
  ];
}

const needEnv = (c: { projectId?: string; envId?: string }) => (c.projectId && c.envId ? false : "Open a project first");

registerActions([
  {
    id: "nav.coding",
    title: "Go to coding tasks",
    group: "Navigate",
    icon: Code2,
    shortcut: ["g", "t"],
    keywords: ["agent", "ai", "pull request", "pr", "workspace", "claude", "code"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: c.projectId!, envId: c.envId! } }),
  },
  {
    id: "coding.new",
    title: "New coding task…",
    group: "Coding",
    icon: Plus,
    keywords: ["agent", "ai", "pull request", "pr", "fix", "implement"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: c.projectId!, envId: c.envId! }, search: { new: true } }),
  },
]);
