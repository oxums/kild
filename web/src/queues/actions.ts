// Queue actions (canvas.addQueue, queue.*, service.connectQueue), registered
// once at import. The queue's context menu, its panel and the palette all run
// these, so every surface does the same thing (docs/12-ui-ux.md principle 2).
import { Activity, AppWindow, Cable, Eraser, Inbox, KeyRound, Link2, RotateCcw, Send, Settings, Users } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import { openContextMenu } from "@/ui/context-menu";
import { compact } from "./logic";
import { connectQueueItems } from "./connect";
import { addQueue, copyToken, copyUrl, openQueue, requeue } from "./ops";
import { queueOf } from "./queries";
import { openQueueDialog } from "./store";

const canvas = () => canvasHandle.get();
const env = (c: ActionCtx) => c.envId ?? canvas()?.envId ?? "";
const id = (c: ActionCtx) => c.targets[0] ?? "";
const kindOf = (c: ActionCtx) => (c.targets.length === 1 ? resourceOf(env(c), id(c))?.kind : undefined);
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvas() ? "Open the canvas first" : false);
const needQueue = (c: ActionCtx) => needCanvas(c) || (kindOf(c) === "queue" ? false : "Select a queue first");
/** Needs the queue to exist on the server (deployed); its card has loaded the view by then. */
const needLive = (c: ActionCtx) => needQueue(c) || (queueOf(id(c)) ? false : "Deploy the queue first");
/** Opens the panel (selecting the queue) and the dialog, which shows once the panel renders. */
const dialog = (c: ActionCtx, kind: "send" | "purge" | "rotate", tab = "messages") => {
  openQueue(id(c), tab);
  openQueueDialog({ kind, queueId: id(c) });
};
const isClient = (k?: string) => k === "service" || k === "function" || k === "cron";

const actions: Action[] = [
  { id: "canvas.addQueue", title: "Add queue", group: "Canvas", icon: Inbox, keywords: ["queue", "jobs", "messages", "sqs", "pubsub", "background", "worker", "new"], disabled: needCanvas, run: (c) => addQueue(env(c)) },
  { id: "queue.open", title: "Open", group: "Queue", icon: AppWindow, when: () => false, disabled: needQueue, run: (c) => openQueue(id(c)) },
  { id: "queue.send", title: "Send a test message…", group: "Queue", icon: Send, keywords: ["publish", "enqueue", "test", "message"], disabled: needLive, run: (c) => dialog(c, "send") },
  { id: "queue.peek", title: "Peek messages", group: "Queue", icon: Inbox, keywords: ["browse", "messages", "view", "list"], disabled: needQueue, run: (c) => openQueue(id(c), "messages") },
  {
    id: "queue.requeueAll",
    title: (c) => {
      const n = queueOf(id(c))?.stats.dead;
      return n ? `Retry ${compact(n)} dead ${n === 1 ? "letter" : "letters"}…` : "Retry dead letters…";
    },
    group: "Queue",
    icon: RotateCcw,
    keywords: ["requeue", "redrive", "dlq", "dead letter", "retry"],
    disabled: (c) => needLive(c) || (queueOf(id(c))?.stats.dead === 0 ? "No dead letters" : false),
    run: (c) => requeue(env(c), id(c)),
  },
  { id: "queue.copyUrl", title: "Copy QUEUE_URL", group: "Queue", icon: Link2, keywords: ["address", "endpoint"], disabled: needLive, run: (c) => copyUrl(env(c), id(c)) },
  { id: "queue.copyToken", title: "Copy QUEUE_TOKEN", group: "Queue", icon: KeyRound, keywords: ["secret", "credentials", "auth"], disabled: needLive, run: (c) => copyToken(env(c), id(c)) },
  { id: "queue.copyPublishToken", title: "Copy QUEUE_PUBLISH_TOKEN", group: "Queue", icon: KeyRound, keywords: ["secret", "publish only"], disabled: needLive, run: (c) => copyToken(env(c), id(c), "publishToken") },
  { id: "queue.metrics", title: "Queue metrics", group: "Queue", icon: Activity, keywords: ["depth", "rates", "age", "chart"], disabled: needQueue, run: (c) => openQueue(id(c), "metrics") },
  { id: "queue.consumers", title: "Queue consumers", group: "Queue", icon: Users, keywords: ["push", "pull", "subscribers", "workers"], disabled: needQueue, run: (c) => openQueue(id(c), "consumers") },
  { id: "queue.settings", title: "Queue settings", group: "Queue", icon: Settings, keywords: ["visibility", "retry", "attempts", "push", "delay", "connection"], disabled: needQueue, run: (c) => openQueue(id(c), "settings") },
  { id: "queue.rotate", title: "Rotate queue tokens…", group: "Queue", icon: KeyRound, danger: true, keywords: ["revoke", "secret", "leak"], disabled: needLive, run: (c) => dialog(c, "rotate", "settings") },
  { id: "queue.purge", title: "Purge queue…", group: "Queue", icon: Eraser, danger: true, keywords: ["delete messages", "clear", "empty"], disabled: needLive, run: (c) => dialog(c, "purge") },
  {
    id: "service.connectQueue",
    title: (c) => (kindOf(c) && isClient(kindOf(c)) ? `Connect “${resourceOf(env(c), id(c))!.name}” to a queue…` : "Connect to a queue…"),
    group: "Service",
    icon: Cable,
    keywords: ["queue", "queue_url", "queue_token", "wire", "reference", "publish", "consume"],
    when: (c) => isClient(kindOf(c)),
    disabled: (c) => needCanvas(c) || (isClient(kindOf(c)) ? false : "Select a service or function first"),
    run: (c) => openContextMenu({ clientX: Math.round(innerWidth / 2), clientY: Math.round(innerHeight / 3) }, [{ kind: "label", label: "Connect to queue" }, ...connectQueueItems(env(c), id(c))]),
  },
];

registerActions(actions);
