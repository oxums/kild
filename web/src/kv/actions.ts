// Key-value actions (canvas.addKV, kv.*, service.connectKV), registered once
// at import. The store's context menu, its panel and the palette all run
// these, so every surface does the same thing (docs/12-ui-ux.md principle 2).
import { AppWindow, Cable, Download, Eraser, KeyRound, Link2, Plug, Plus, Settings, Upload } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { resourceOf } from "@/canvas/ops";
import { openContextMenu } from "@/ui/context-menu";
import { connectKVItems, isKVClient } from "./connect";
import { addKV, copyToken, copyUrl, exportKeys, openKV } from "./ops";
import { kvOf } from "./queries";
import { openKVDialog } from "./store";

const canvas = () => canvasHandle.get();
const env = (c: ActionCtx) => c.envId ?? canvas()?.envId ?? "";
const id = (c: ActionCtx) => c.targets[0] ?? "";
const kindOf = (c: ActionCtx) => (c.targets.length === 1 ? resourceOf(env(c), id(c))?.kind : undefined);
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvas() ? "Open the canvas first" : false);
const needKV = (c: ActionCtx) => needCanvas(c) || (kindOf(c) === "kv" ? false : "Select a key-value store first");
/** Needs the store to exist on the server (deployed); its card has loaded the view by then. */
const needLive = (c: ActionCtx) => needKV(c) || (kvOf(id(c)) ? false : "Deploy the key-value store first");
/** Opens the panel (selecting the store) and the dialog, which shows once the panel renders. */
const dialog = (c: ActionCtx, kind: "new" | "import" | "clear" | "rotate", tab = "keys") => {
  openKV(id(c), tab);
  openKVDialog({ kind, kvId: id(c) });
};

const actions: Action[] = [
  { id: "canvas.addKV", title: "Add key-value store", group: "Canvas", icon: KeyRound, keywords: ["kv", "key-value", "key value", "cache", "store", "redis", "sessions", "new"], disabled: needCanvas, run: (c) => addKV(env(c)) },
  { id: "kv.open", title: "Open", group: "Key-value", icon: AppWindow, when: () => false, disabled: needKV, run: (c) => openKV(id(c)) },
  { id: "kv.addKey", title: "Add a key…", group: "Key-value", icon: Plus, keywords: ["new key", "put", "set", "write", "value"], disabled: needLive, run: (c) => dialog(c, "new") },
  { id: "kv.copyUrl", title: "Copy KV_URL", group: "Key-value", icon: Link2, keywords: ["address", "endpoint"], disabled: needLive, run: (c) => copyUrl(env(c), id(c)) },
  { id: "kv.copyToken", title: "Copy KV_TOKEN", group: "Key-value", icon: KeyRound, keywords: ["secret", "credentials", "auth"], disabled: needLive, run: (c) => copyToken(env(c), id(c)) },
  { id: "kv.copyReadToken", title: "Copy KV_READ_TOKEN", group: "Key-value", icon: KeyRound, keywords: ["secret", "read only"], disabled: needLive, run: (c) => copyToken(env(c), id(c), "readToken") },
  { id: "kv.export", title: "Export keys (NDJSON)", group: "Key-value", icon: Download, keywords: ["download", "backup", "dump", "ndjson"], disabled: needLive, run: (c) => exportKeys(env(c), id(c)) },
  { id: "kv.import", title: "Import keys…", group: "Key-value", icon: Upload, keywords: ["upload", "restore", "load", "ndjson"], disabled: needLive, run: (c) => dialog(c, "import") },
  { id: "kv.connect", title: "Key-value connection", group: "Key-value", icon: Plug, keywords: ["url", "token", "sdk", "snippet", "client"], disabled: needKV, run: (c) => openKV(id(c), "connect") },
  { id: "kv.settings", title: "Key-value settings", group: "Key-value", icon: Settings, keywords: ["value size", "ttl", "expiry", "default"], disabled: needKV, run: (c) => openKV(id(c), "settings") },
  { id: "kv.rotate", title: "Rotate key-value tokens…", group: "Key-value", icon: KeyRound, danger: true, keywords: ["revoke", "secret", "leak"], disabled: needLive, run: (c) => dialog(c, "rotate", "connect") },
  { id: "kv.clear", title: "Clear a namespace…", group: "Key-value", icon: Eraser, danger: true, keywords: ["delete keys", "empty", "flush", "purge"], disabled: needLive, run: (c) => dialog(c, "clear") },
  {
    id: "service.connectKV",
    title: (c) => (kindOf(c) && isKVClient(resourceOf(env(c), id(c))) ? `Connect “${resourceOf(env(c), id(c))!.name}” to a key-value store…` : "Connect to a key-value store…"),
    group: "Service",
    icon: Cable,
    keywords: ["kv", "key-value", "kv_url", "kv_token", "wire", "reference", "cache"],
    when: (c) => isKVClient(resourceOf(env(c), id(c))),
    disabled: (c) => needCanvas(c) || (isKVClient(resourceOf(env(c), id(c))) ? false : "Select a service or function first"),
    run: (c) => openContextMenu({ clientX: Math.round(innerWidth / 2), clientY: Math.round(innerHeight / 3) }, [{ kind: "label", label: "Connect to key-value" }, ...connectKVItems(env(c), id(c))]),
  },
];

registerActions(actions);
