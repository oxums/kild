// Webhook actions for the palette, the canvas menu and shortcuts. Registered
// from shell/actions.ts. On the webhooks screen, the selected webhook's own
// actions (test, pause, rotate…) are in the palette too.
import { KeyRound, Pause, Pencil, Plus, Send, Webhook } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { usesSecret } from "./logic";
import { cachedWebhook, resumeWebhook, rotateSecret, sendTest } from "./queries";
import { openEditor, setHookUi } from "./store";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const go = (projectId: string) => router.navigate({ to: "/p/$projectId/webhooks", params: { projectId } });

/** The webhook selected on the webhooks screen, if that's where we are. */
function selected() {
  const loc = router.state.location;
  const m = /^\/p\/([^/]+)\/webhooks$/.exec(loc.pathname);
  const id = (loc.search as { webhook?: string }).webhook;
  return m && id ? cachedWebhook(queryClient, m[1]!, id) : undefined;
}
const onSelected = () => !!selected();

registerActions([
  { id: "nav.webhooks", title: "Webhooks", group: "Navigate", icon: Webhook, keywords: ["outgoing", "callbacks", "slack", "discord", "deliveries", "events", "standard webhooks"], disabled: needProject, run: (c) => void go(c.projectId!) },
  {
    id: "webhooks.new",
    title: "Add webhook…",
    group: "Webhooks",
    icon: Plus,
    keywords: ["create", "endpoint", "slack", "discord", "notify"],
    disabled: needProject,
    run: async (c) => {
      await go(c.projectId!);
      openEditor("new");
    },
  },
  { id: "webhooks.test", title: () => `Send test to “${selected()?.name ?? "webhook"}”`, group: "Webhooks", icon: Send, when: onSelected, run: () => void (selected() && sendTest(queryClient, selected()!)) },
  {
    id: "webhooks.pause",
    title: () => (selected()?.paused ? `Resume “${selected()?.name}”` : `Pause “${selected()?.name}”…`),
    group: "Webhooks",
    icon: Pause,
    when: onSelected,
    run: () => {
      const w = selected();
      if (!w) return;
      if (w.paused) void resumeWebhook(queryClient, w);
      else setHookUi({ pausing: w });
    },
  },
  { id: "webhooks.edit", title: () => `Edit “${selected()?.name ?? "webhook"}”…`, group: "Webhooks", icon: Pencil, when: onSelected, run: () => void (selected() && openEditor(selected()!)) },
  { id: "webhooks.rotate", title: () => `Rotate secret of “${selected()?.name ?? "webhook"}”…`, group: "Webhooks", icon: KeyRound, when: () => { const w = selected(); return !!w && usesSecret(w); }, run: () => void (selected() && rotateSecret(queryClient, selected()!)) },
]);
