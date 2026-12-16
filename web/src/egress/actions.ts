// Egress actions for the palette (registered from shell/actions.ts): open the
// project's Egress page (D89).
import { ArrowUpFromLine } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.egress",
    title: "Egress: outbound traffic",
    group: "Navigate",
    icon: ArrowUpFromLine,
    keywords: ["egress", "outbound", "allow-list", "allowlist", "firewall", "static ip", "fixed address", "gateway", "exit node", "tailscale", "wireguard", "bandwidth", "bytes out"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/egress", params: { projectId: c.projectId! } }),
  },
]);
