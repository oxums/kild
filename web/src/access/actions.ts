// Access actions for the palette, menus and shortcuts (registered from
// shell/actions.ts): Share… opens the share dialog, Access… the service's
// Access tab. accessMenu puts both in a canvas service's context menu.
import { Share2, ShieldCheck } from "lucide-react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { openShare } from "./share-store";

const envOf = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId;

function oneService(c: ActionCtx): string | false {
  if (c.targets.length !== 1) return "Select one service";
  const env = envOf(c);
  const r = env ? resourceOf(env, c.targets[0]!) : undefined;
  return r && r.kind !== "service" ? `Only services have access settings; ${r.name} is a ${r.kind}` : false;
}

registerActions([
  {
    id: "service.share",
    title: "Share…",
    group: "Service",
    icon: Share2,
    keywords: ["share", "link", "temporary", "expiring", "preview", "send", "guest"],
    when: (c) => c.targets.length > 0,
    disabled: oneService,
    run: (c) => {
      const envId = envOf(c);
      if (envId) openShare({ envId, resourceId: c.targets[0]!, port: c.subject?.port ? Number(c.subject.port) : undefined });
    },
  },
  {
    id: "service.access",
    title: "Access…",
    group: "Service",
    icon: ShieldCheck,
    keywords: ["access", "protect", "password", "login", "sign in", "sso", "private", "auth", "token", "allow"],
    when: (c) => c.targets.length > 0,
    disabled: oneService,
    run: (c) => canvasHandle.get()?.openResource(c.targets[0]!, "access"),
  },
]);

/** Share… and Access… for a canvas service; empty for anything else. */
export function accessMenu(envId: string, id: string): MenuEntry[] {
  if (resourceOf(envId, id)?.kind !== "service") return [];
  const t = { targets: [id], envId };
  return [actionItem("service.share", t), actionItem("service.access", t)];
}
