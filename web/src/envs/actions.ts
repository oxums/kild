// Environment actions (env.*) and PR environments (previews.open): one
// behaviour for the palette, the project/environment pill's context menu and
// buttons. Imported once by shell/actions.ts; the dialogs load lazily.
import { ArrowDownToLine, Copy, GitPullRequest, GitPullRequestArrow, Pencil, Plus, ShieldCheck, Trash2 } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Environment } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { envsApi } from "./api";
import { setEnvsUi } from "./store";
// envlife: history, lifetime, sleep schedule, branching (env.history, env.lifetime, env.sleep*, env.branch, project.branching).
import "./life/actions";

const envsOf = (projectId?: string) => queryClient.getQueryData<{ environments: Environment[] }>(qk.projects)?.environments.filter((e) => e.projectId === projectId) ?? [];
const envOf = (c: ActionCtx) => envsOf(c.projectId).find((e) => e.id === c.envId);
const needEnv = (c: ActionCtx) => (envOf(c) ? false : "Open an environment first");
const named = (c: ActionCtx, f: (n: string) => string, plain: string) => {
  const e = envOf(c);
  return e ? f(e.name) : plain;
};

async function deleteEnv(c: ActionCtx) {
  const e = envOf(c);
  if (!e) return;
  const ok = await confirm({
    title: `Delete environment “${e.name}”?`,
    body: "Its services stop, and its revisions, deployments, variables, volume data and points in time are deleted for good. Points you keep stay on the disk, out of reach: delete them first. Other environments are not touched.",
    confirmLabel: "Delete environment",
    danger: true,
    typeToConfirm: e.name,
  });
  if (!ok) return;
  try {
    await envsApi.remove(e.id, e.name);
    const next = envsOf(c.projectId).find((x) => x.id !== e.id);
    await queryClient.invalidateQueries({ queryKey: qk.projects });
    if (next) void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: next.projectId, envId: next.id } });
    toast({ title: `Deleted “${e.name}”`, tone: "success" });
  } catch (err) {
    toast({ title: "Couldn't delete the environment", description: errorText(err), tone: "danger" });
  }
}

registerActions([
  {
    id: "env.new",
    title: "New environment…",
    group: "Environment",
    icon: Plus,
    keywords: ["create", "add", "staging"],
    disabled: (c) => (c.projectId ? false : "Open a project first"),
    run: (c) => setEnvsUi({ name: { projectId: c.projectId! } }),
  },
  {
    id: "env.duplicate",
    title: (c) => named(c, (n) => `Duplicate “${n}”…`, "Duplicate environment…"),
    group: "Environment",
    icon: Copy,
    keywords: ["copy", "clone", "fork", "staging"],
    disabled: needEnv,
    run: (c) => setEnvsUi({ duplicate: { envId: c.envId! } }),
  },
  {
    id: "env.sync",
    title: (c) => named(c, (n) => `Sync into “${n}”…`, "Sync from another environment…"),
    group: "Environment",
    icon: ArrowDownToLine,
    keywords: ["sync", "promote", "copy changes", "compare", "diff"],
    disabled: (c) => needEnv(c) || (envsOf(c.projectId).length < 2 ? "There is no other environment to sync from" : false),
    run: (c) => setEnvsUi({ sync: { envId: c.envId! } }),
  },
  {
    id: "env.protection",
    title: (c) => named(c, (n) => `Protect “${n}”…`, "Environment protection…"),
    group: "Environment",
    icon: ShieldCheck,
    keywords: ["protect", "lock", "approval", "reviewers", "permissions"],
    disabled: needEnv,
    run: (c) => setEnvsUi({ protection: { envId: c.envId! } }),
  },
  {
    id: "env.requests",
    title: "Change requests…",
    group: "Environment",
    icon: GitPullRequestArrow,
    keywords: ["approve", "approval", "review", "pending"],
    disabled: needEnv,
    run: (c) => setEnvsUi({ requests: { envId: c.envId! } }),
  },
  {
    id: "env.rename",
    title: (c) => named(c, (n) => `Rename “${n}”…`, "Rename environment…"),
    group: "Environment",
    icon: Pencil,
    disabled: needEnv,
    run: (c) => setEnvsUi({ name: { projectId: c.projectId!, envId: c.envId! } }),
  },
  {
    id: "previews.open",
    title: "PR environments…",
    group: "Environment",
    icon: GitPullRequest,
    keywords: ["preview", "pull request", "review apps", "branch"],
    disabled: (c) => (c.projectId ? false : "Open a project first"),
    run: (c) => setEnvsUi({ previews: { projectId: c.projectId! } }),
  },
  {
    id: "env.delete",
    title: (c) => named(c, (n) => `Delete “${n}”…`, "Delete environment…"),
    group: "Environment",
    icon: Trash2,
    danger: true,
    keywords: ["remove", "destroy"],
    disabled: (c) => needEnv(c) || (envsOf(c.projectId).length < 2 ? "A project keeps at least one environment. Delete the project instead." : false),
    run: deleteEnv,
  },
]);
