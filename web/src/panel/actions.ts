// Actions for the service panel, deployment cards and variable rows. Context
// menus build their entries from these (actionItem), so the palette, menus and
// buttons run the same code (docs/12-ui-ux.md principle 2).
import {
  Activity,
  ArrowUpRight,
  Asterisk,
  Ban,
  ChartNoAxesColumnIncreasing,
  Copy,
  Eye,
  FileText,
  FolderOpen,
  GitCommitHorizontal,
  GitCompare,
  Hammer,
  Hash,
  History,
  Layers,
  Link,
  Lock,
  PanelRightClose,
  Pencil,
  Plus,
  RefreshCwOff,
  RotateCcw,
  RotateCw,
  ScrollText,
  Settings,
  Smile,
  SquareTerminal,
  Trash2,
} from "lucide-react";
import { actionCtx, getAction, registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView, Variable } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { offers } from "@/buildlists/api";
import { openElsewhere } from "@/buildlists/Elsewhere";
import { askCache, builds } from "@/cache/service";
import { bindingOf } from "@/lib/binding";
import type { SettingKey } from "@/settings/defs.gen";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { cardLinks, openUrl } from "@/canvas/domains";
import { copy, errorText, stage } from "./ops";
import { getPanel, openDeployment, signal } from "./panel-store";

const noPanel = () => (getPanel() ? false : "Open a service first");

/** The service's first applied web domain (D75), or its legacy url. */
const publicUrl = (c: ActionCtx) => cardLinks(resource(c))[0]?.url;

function resource(c?: ActionCtx) {
  const p = getPanel();
  const envId = c?.subject?.envId ?? p?.envId;
  const id = c?.subject?.resourceId ?? p?.resourceId;
  if (!envId || !id) return undefined;
  return queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === id);
}

/** A machine's own Restart, for its deployment: it asks when the system inside ignores it. */
function vmRestart(c: ActionCtx) {
  const r = resource(c);
  return r?.kind === "vm" ? { action: getAction("vm.restart")!, ctx: actionCtx({ envId: r.environmentId, targets: [r.id] }) } : undefined;
}

function deployment(c: ActionCtx): Deployment | undefined {
  const rid = c.subject?.resourceId;
  const did = c.subject?.deploymentId;
  if (!rid || !did) return undefined;
  return queryClient.getQueryData<Deployment[]>(qk.deployments(rid))?.find((d) => d.id === did);
}

/** Deploys the service of a deployment again; `fresh`: without the build cache. When the build of this one failed it asks. */
async function redeploy(c: ActionCtx, fresh?: boolean) {
  const id = c.subject!.resourceId!;
  const without = fresh ? [id] : await askCache(resource(c)?.environmentId ?? "", [id], deployment(c));
  if (!without) return;
  try {
    await api.redeploy(id, without.length > 0);
    toast({ title: without.length ? "Redeploy started without the cache" : "Redeploy started", tone: "success" });
  } catch (e) {
    toast({ title: "Couldn't redeploy", description: errorText(e), tone: "danger" });
  }
}

/** The service's live deployment, other than the subject. */
function liveOf(c: ActionCtx): Deployment | undefined {
  const rid = c.subject?.resourceId;
  return rid ? queryClient.getQueryData<Deployment[]>(qk.deployments(rid))?.find((d) => d.id !== c.subject?.deploymentId && d.state === "active") : undefined;
}

function variable(c: ActionCtx): Variable | undefined {
  const rid = c.subject?.resourceId;
  const name = c.subject?.name;
  if (!rid || !name) return undefined;
  return queryClient.getQueryData<Variable[]>(qk.variables(rid))?.find((v) => v.name === name);
}

/** Service panel tabs in panel order; Alt+Shift+1…5 by default (ui.shortcuts.panel_tab_N). */
export const panelTabs = [
  { tab: "deployments", title: "Show deployments", icon: Layers },
  { tab: "variables", title: "Show variables", icon: Asterisk },
  { tab: "metrics", title: "Show metrics", icon: Activity },
  { tab: "shell", title: "Show shell", icon: SquareTerminal },
  { tab: "settings", title: "Show service settings", icon: Settings },
] as const;

const tabKey = (n: number) => `ui.shortcuts.panel_tab_${n}` as SettingKey;

/** The live binding of a panel tab, for its tooltip (in render pass `get` from useSettingReader). */
export const panelTabShortcut = (tab: string, get = getSetting) => {
  const i = panelTabs.findIndex((t) => t.tab === tab);
  return i < 0 ? undefined : bindingOf(tabKey(i + 1), get);
};

const tabActions: Action[] = panelTabs.map((t, i) => ({
  id: `panel.tab.${i + 1}`,
  title: t.title,
  group: "Panel",
  icon: t.icon,
  get shortcut() {
    return bindingOf(tabKey(i + 1));
  },
  when: () => !!getPanel(),
  disabled: () => noPanel(),
  run: () => getPanel()?.setTab(t.tab),
}));

const isBuilding = (d?: Deployment) => !!d && ["queued", "waiting", "building", "deploying"].includes(d.state);
const commitUrl = (d?: Deployment) => (d?.repoUrl && d.commitSha ? `${d.repoUrl.replace(/\.git$/, "").replace(/\/$/, "")}/commit/${d.commitSha}` : undefined);

registerActions([
  // ---- panel ----
  ...tabActions,
  // shortcut: no Alt+Shift+N slot (ui.shortcuts.panel_tab_1..5 are taken; a panel_tab_6 needs a Go config key). Palette only.
  {
    id: "panel.tab.analytics",
    title: "Show analytics",
    group: "Panel",
    icon: ChartNoAxesColumnIncreasing,
    keywords: ["visitors", "pageviews", "traffic", "referrers", "bots", "filters", "countries"],
    when: () => !!getPanel(),
    disabled: () => noPanel(),
    run: () => getPanel()?.setTab("analytics"),
  },
  {
    id: "panel.tab.files",
    title: "Show files",
    group: "Panel",
    icon: FolderOpen,
    keywords: ["volumes", "storage", "config files", "mounts", "shared files", "browse"],
    when: () => !!getPanel(),
    disabled: () => noPanel(),
    run: () => getPanel()?.setTab("files"),
  },
  {
    id: "panel.close",
    title: "Close service panel",
    group: "Service",
    icon: PanelRightClose,
    when: () => !!getPanel(),
    disabled: noPanel,
    run: () => getPanel()?.close(),
  },
  {
    id: "panel.rename",
    title: (c) => `Rename ${resource(c)?.name ?? "service"}`,
    group: "Service",
    icon: Pencil,
    when: () => !!getPanel(),
    disabled: noPanel,
    run: () => signal("panel.rename"),
  },
  {
    id: "panel.icon",
    title: "Change icon",
    group: "Service",
    icon: Smile,
    when: () => !!getPanel(),
    disabled: noPanel,
    run: () => signal("panel.icon"),
  },
  {
    id: "panel.copy_id",
    title: "Copy service id",
    group: "Service",
    icon: Hash,
    when: () => !!getPanel(),
    disabled: noPanel,
    run: (c) => {
      const r = resource(c);
      if (r) return copy(r.id, "id");
    },
  },
  {
    id: "panel.copy_host",
    title: "Copy internal hostname",
    group: "Service",
    icon: Copy,
    when: () => !!getPanel(),
    disabled: (c) => noPanel() || (resource(c)?.internalHost ? false : "No private hostname"),
    run: (c) => {
      const r = resource(c);
      if (r) return copy(r.internalHost, "hostname");
    },
  },
  {
    id: "panel.open_url",
    title: "Open public URL",
    group: "Service",
    icon: ArrowUpRight,
    when: () => !!getPanel(),
    disabled: (c) => noPanel() || (publicUrl(c) ? false : "This service has no applied public domain: add one in Settings › Networking and apply it"),
    run: (c) => openUrl(publicUrl(c)!),
  },
  {
    id: "panel.copy_url",
    title: "Copy public URL",
    group: "Service",
    icon: Link,
    when: () => !!getPanel(),
    disabled: (c) => noPanel() || (publicUrl(c) ? false : "This service has no applied public domain: add one in Settings › Networking and apply it"),
    run: (c) => copy(publicUrl(c) ?? "", "URL"),
  },

  // ---- deployments (subject: resourceId, deploymentId) ----
  {
    id: "deployment.open",
    title: "Open deployment",
    group: "Deployment",
    icon: ArrowUpRight,
    shortcut: ["enter"],
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => (c.subject?.deploymentId ? false : "No deployment is chosen"), // the keyboard asks this, not `when`
    run: (c) => openDeployment(c.subject!.resourceId!, c.subject!.deploymentId!),
  },
  {
    id: "deployment.build_logs",
    title: "Build logs",
    group: "Deployment",
    icon: ScrollText,
    when: (c) => !!c.subject?.deploymentId,
    run: (c) => openDeployment(c.subject!.resourceId!, c.subject!.deploymentId!, "build"),
  },
  {
    id: "deployment.runtime_logs",
    title: "Runtime logs",
    group: "Deployment",
    icon: FileText,
    when: (c) => !!c.subject?.deploymentId,
    run: (c) => openDeployment(c.subject!.resourceId!, c.subject!.deploymentId!, "runtime"),
  },
  {
    id: "deployment.redeploy",
    title: "Redeploy",
    group: "Deployment",
    icon: RotateCw,
    when: (c) => !!c.subject?.resourceId,
    run: (c) => redeploy(c),
  },
  {
    id: "deployment.redeploy_fresh",
    title: "Redeploy without the cache",
    keywords: ["no-cache", "build cache", "rebuild", "from scratch", "clean build"],
    group: "Deployment",
    icon: RefreshCwOff,
    when: (c) => !!c.subject?.resourceId,
    disabled: (c) => (builds(resource(c)) ? false : "Kild does not build this service"),
    run: (c) => redeploy(c, true),
  },
  {
    id: "deployment.build_elsewhere",
    title: "Build elsewhere…",
    keywords: ["machine", "node", "build server", "builder", "another machine", "where"],
    group: "Deployment",
    icon: Hammer,
    when: (c) => !!c.subject?.resourceId && !!offers(),
    disabled: (c) => (!offers() ? "There is only one machine that builds" : builds(resource(c)) ? false : "Kild does not build this service"),
    run: (c) => openElsewhere(resource(c)?.environmentId ?? "", c.subject!.resourceId!, deployment(c)),
  },
  {
    id: "deployment.rollback",
    title: "Rollback to this",
    group: "Deployment",
    icon: History,
    danger: true,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => {
      const d = deployment(c);
      if (!d) return "Not found";
      if (d.state === "active") return "This deployment is live";
      if (isBuilding(d)) return "Still in progress";
      if (!d.imageDigest && d.state !== "removed" && d.state !== "draining") return "No image to roll back to";
      return false;
    },
    run: async (c) => {
      const d = deployment(c);
      if (!d) return;
      const ok = await confirm({
        title: "Roll back to this deployment?",
        body: `“${d.title}” goes live again with the variables and config it was deployed with. The current deployment is replaced.`,
        confirmLabel: "Hold to roll back",
        hold: true,
        danger: true,
      });
      if (!ok) return;
      try {
        await api.rollback(d.id);
        toast({ title: "Rolling back", description: d.title, tone: "success" });
      } catch (e) {
        toast({ title: "Couldn't roll back", description: errorText(e), tone: "danger" });
      }
    },
  },
  {
    id: "deployment.abort",
    title: "Abort",
    group: "Deployment",
    icon: Ban,
    danger: true,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => (isBuilding(deployment(c)) ? false : "Only a running build can be aborted"),
    run: async (c) => {
      const d = deployment(c);
      if (!d) return;
      const ok = await confirm({ title: "Abort this build?", body: `“${d.title}” stops now. The live deployment keeps running.`, confirmLabel: "Abort build", danger: true });
      if (!ok) return;
      try {
        await api.abort(d.id);
        toast({ title: "Build aborted", description: d.title });
      } catch (e) {
        toast({ title: "Couldn't abort", description: errorText(e), tone: "danger" });
      }
    },
  },
  {
    id: "deployment.copy_sha",
    title: "Copy commit SHA",
    group: "Deployment",
    icon: GitCommitHorizontal,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => (deployment(c)?.commitSha ? false : "Not deployed from a commit"),
    run: (c) => copy(deployment(c)?.commitSha ?? "", "commit SHA"),
  },
  {
    id: "deployment.open_commit",
    title: "Open commit on GitHub",
    group: "Deployment",
    icon: ArrowUpRight,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => (commitUrl(deployment(c)) ? false : "No repository linked"),
    run: (c) => void window.open(commitUrl(deployment(c)), "_blank", "noopener"),
  },
  {
    id: "deployment.diff",
    title: "Diff with live",
    group: "Deployment",
    icon: GitCompare,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => {
      const d = deployment(c);
      if (!d) return "Not found";
      if (d.state === "active") return "This deployment is live";
      return liveOf(c) ? false : "Nothing is live for this service";
    },
    run: (c) => openDeployment(c.subject!.resourceId!, c.subject!.deploymentId!, "diff-live"),
  },
  {
    id: "deployment.restart",
    title: "Restart",
    group: "Deployment",
    icon: RotateCcw,
    when: (c) => !!c.subject?.deploymentId,
    disabled: (c) => {
      if (deployment(c)?.state !== "active") return "Only the live deployment can be restarted";
      const vm = vmRestart(c);
      return vm?.action.disabled?.(vm.ctx) || false;
    },
    run: async (c) => {
      const vm = vmRestart(c);
      if (vm) {
        await vm.action.run(vm.ctx); // not runAction, which says nothing when the button was drawn too long ago
        return;
      }
      try {
        await api.restart(c.subject!.resourceId!);
        toast({ title: "Restarting", description: "The same image and config start again; no rebuild.", tone: "success" });
      } catch (e) {
        toast({ title: "Couldn't restart", description: errorText(e), tone: "danger" });
      }
    },
  },

  // ---- variables (subject: envId, resourceId, name) ----
  {
    id: "variable.add",
    title: "Add variable",
    group: "Service",
    icon: Plus,
    when: () => !!getPanel(),
    disabled: noPanel,
    run: () => {
      getPanel()?.setTab("variables");
      signal("variable.add");
    },
  },
  {
    id: "variable.copy_name",
    title: "Copy name",
    group: "Variable",
    icon: Copy,
    when: (c) => !!c.subject?.name,
    run: (c) => copy(c.subject!.name!, "name"),
  },
  {
    id: "variable.copy_value",
    title: "Copy value",
    group: "Variable",
    icon: Copy,
    when: (c) => !!c.subject?.name,
    disabled: (c) => (variable(c)?.sealed ? "Sealed values can't be read" : false),
    run: (c) => copy(c.subject?.value ?? variable(c)?.value ?? "", "value"),
  },
  {
    id: "variable.reveal",
    title: "Reveal",
    group: "Variable",
    icon: Eye,
    when: (c) => !!c.subject?.name,
    disabled: (c) => (variable(c)?.sealed ? "Sealed values can't be read" : false),
    run: (c) => signal(`variable.reveal.${c.subject!.name}`),
  },
  {
    id: "variable.reference",
    title: "Copy reference",
    group: "Variable",
    icon: Asterisk,
    when: (c) => !!c.subject?.name,
    run: (c) => copy(`\${{ ${c.subject!.name} }}`, "reference"),
  },
  {
    id: "variable.seal",
    title: "Seal…",
    group: "Variable",
    icon: Lock,
    when: (c) => !!c.subject?.name,
    disabled: (c) => {
      const v = variable(c);
      return v?.sealed ? "Already sealed" : v?.platform ? "Added by Kild" : v?.shared ? "Seal it in the environment's shared variables" : false;
    },
    run: async (c) => {
      const { envId, resourceId, name, value } = c.subject!;
      const ok = await confirm({
        title: `Seal ${name}?`,
        body: "Its value is encrypted and never shown again, not to you, not in the API, not in logs. The service still gets it. To change it later, type a new value. Staged, so you can undo it in Review.",
        confirmLabel: "Seal",
      });
      if (ok) await stage(envId!, resourceId!, { sealedVariables: { [name!]: value ?? variable(c)?.value ?? "" } }, "variable");
    },
  },
  {
    id: "variable.delete",
    title: "Delete",
    group: "Variable",
    icon: Trash2,
    danger: true,
    when: (c) => !!c.subject?.name,
    disabled: (c) => (variable(c)?.platform ? "Added by Kild" : false),
    run: (c) => stage(c.subject!.envId!, c.subject!.resourceId!, { variables: { [c.subject!.name!]: null } }, "variable"),
  },
]);
