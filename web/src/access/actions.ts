// Access actions for the palette, menus and shortcuts (registered from
// shell/actions.ts): Share… opens the share dialog, Access… the service's
// Access tab, Default access policies… Settings at the open project's scope
// (everywhere without one). accessMenu puts the first two in a canvas service's context menu.
import { Layers, Share2, ShieldCheck, UserRoundPlus } from "lucide-react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { openTermShare } from "@/termshare/store";
import { openShare } from "./share-store";

const envOf = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId;

function only(c: ActionCtx, kinds: string[], what: string): string | false {
  if (c.targets.length !== 1) return "Select one service";
  const env = envOf(c);
  const r = env ? resourceOf(env, c.targets[0]!) : undefined;
  return r && !kinds.includes(r.kind) ? `Only ${what}; ${r.name} is a ${r.kind}` : false;
}

registerActions([
  {
    id: "service.share",
    title: "Share…",
    group: "Service",
    icon: Share2,
    keywords: ["share", "link", "temporary", "expiring", "preview", "send", "guest"],
    when: (c) => c.targets.length > 0,
    disabled: (c) => only(c, ["service"], "services have share links"),
    run: (c) => {
      const envId = envOf(c);
      if (envId) openShare({ envId, resourceId: c.targets[0]!, port: c.subject?.port ? Number(c.subject.port) : undefined });
    },
  },
  {
    id: "service.share_terminal",
    title: "Share terminal…",
    group: "Service",
    icon: UserRoundPlus,
    keywords: ["share", "terminal", "shell", "guest", "invite", "ssh", "support", "tmate", "link"],
    when: (c) => c.targets.length > 0,
    disabled: (c) => only(c, ["service", "database"], "services and databases have a terminal to share"),
    run: (c) => {
      const envId = envOf(c);
      const r = envId ? resourceOf(envId, c.targets[0]!) : undefined;
      if (r) openTermShare({ envId: r.environmentId, resourceId: r.id, name: r.name });
    },
  },
  {
    id: "service.access",
    title: "Access…",
    group: "Service",
    icon: ShieldCheck,
    keywords: ["access", "protect", "password", "login", "sign in", "sso", "private", "auth", "token", "allow"],
    when: (c) => c.targets.length > 0,
    disabled: (c) => only(c, ["service", "database"], "services and databases have access settings"),
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "access"),
  },
  {
    id: "access.defaults",
    title: "Default access policies…",
    group: "Navigate",
    icon: Layers,
    keywords: ["access", "default", "protect", "previews", "login", "workspace", "instance", "policy", "settings"],
    run: (c) => void router.navigate({ to: "/settings", search: { section: "Access", scope: c.projectId ? `project:${c.projectId}` : undefined } }),
  },
]);

/** Share… and Access… for a canvas service, Access… for a database; empty for anything else. */
export function accessMenu(envId: string, id: string): MenuEntry[] {
  const kind = resourceOf(envId, id)?.kind;
  if (kind !== "service" && kind !== "database") return [];
  const t = { targets: [id], envId };
  return [...(kind === "service" ? [actionItem("service.share", t)] : []), actionItem("service.access", t)];
}
