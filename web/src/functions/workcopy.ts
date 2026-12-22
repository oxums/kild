// Your working copy of a function (D122, core/api/ops_function_editor.go):
// the code you are editing, kept by the server so the Code tab and the VS
// Code editor (/editor/functions/{id}) show the same thing live. The Code tab
// pushes its draft here once typing stops (ui.functions.workcopy.sync_delay)
// and takes a newer one saved elsewhere (VS Code, the agent) unless it has
// unsynced edits of its own; function.workcopy events on env.<id> say when.
import { useEffect, useLayoutEffect, useRef } from "react";
import { ApiError } from "@/api/api";
import { bootMode } from "@/app/boot";
import * as sdk from "@/gen/api/sdk.gen";
import type { FunctionWorkcopy, FunctionWorkcopyPut } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { errorText } from "@/panel/ops";
import { getSetting, useSetting } from "@/settings/store";
import { currentTheme } from "@/theme/theme";
import { toast } from "@/ui/toast";
import { o } from "@/traces/http";
import type { FunctionView, Spec } from "./api";
import { specKey, takesComponent } from "./logic";
import { pushBody, syncStep } from "./workcopy-logic";

export type { FunctionWorkcopy };

export const workcopyApi = {
  get: async (id: string) => (await sdk.getFunctionWorkcopy({ ...o, path: { id } })).data,
  put: async (id: string, body: FunctionWorkcopyPut) => (await sdk.putFunctionWorkcopy({ ...o, path: { id }, body })).data,
  discard: async (id: string) => (await sdk.discardFunctionWorkcopy({ ...o, path: { id } })).data,
};

/** A draft that moves a function of files to a component: it has none to share, so the working copy keeps the files as they were. */
const compiled = (draft: Spec) => takesComponent(undefined, draft);

/** Keeps the Code tab's draft and the server's working copy in step. Returns flush(): push now. */
export function useWorkcopySync(envId: string, fn: FunctionView, draft: Spec, setDraft: (s: Spec) => void) {
  const live = bootMode() !== "mock" && !fn.spec.artifact; // mock mode has no functions backend; a compiled component has no files to share
  const delay = useSetting("ui.functions.workcopy.sync_delay");
  const synced = useRef<string | null>(null); // null until the first read
  const syncedSpec = useRef<Spec | null>(null); // the spec behind synced: pushes send only what changed since
  const version = useRef(0);
  // This tab's id on its saves: never a conflict with itself, and its own events are skipped (not randomUUID: it needs HTTPS).
  const session = useRef(Array.from(crypto.getRandomValues(new Uint8Array(12)), (b) => b.toString(16).padStart(2, "0")).join(""));
  const latest = useRef({ draft, fn, setDraft });
  useLayoutEffect(() => {
    latest.current = { draft, fn, setDraft };
  });
  const pending = useRef<Promise<void> | null>(null);

  const take = (wc: FunctionWorkcopy) => {
    version.current = wc.version;
    synced.current = specKey(wc.spec);
    syncedSpec.current = wc.spec;
  };
  const reconcile = async (remote?: FunctionWorkcopy) => {
    const { draft: d, fn: f, setDraft: set } = latest.current;
    if (synced.current === null || compiled(d)) return;
    if (remote && specKey(remote.spec) === synced.current) version.current = remote.version; // same code, newer version
    const step = syncStep(d, synced.current, f.spec, remote);
    try {
      if (step === "adopt" && remote) {
        take(remote);
        set(remote.spec);
      } else if (step === "push")
        take(await workcopyApi.put(f.id, { ...pushBody(d, syncedSpec.current ?? f.spec), baseVersion: version.current, client: "dashboard", session: session.current }));
      else if (step === "discard" && version.current) take(await workcopyApi.discard(f.id));
      else if (step === "discard") {
        synced.current = specKey(d);
        syncedSpec.current = d;
      }
    } catch (e) {
      if (e instanceof ApiError && e.code === "workcopy_changed") {
        const theirs = await workcopyApi.get(f.id);
        toast({
          title: "Changed in two places",
          description: `${e.detail ?? "The same file changed in another editor while you typed here."} The Code tab now shows theirs; Use mine puts yours back.`,
          tone: "info",
          duration: Infinity,
          action: {
            label: "Use mine",
            onClick: () =>
              void workcopyApi.put(f.id, { spec: d, client: "dashboard", session: session.current }).then(
                (wc) => (take(wc), latest.current.setDraft(wc.spec)),
                (x) => toast({ title: "Couldn't save", description: errorText(x), tone: "danger" }),
              ),
          },
        });
        take(theirs);
        set(theirs.spec);
      } else if (!(e instanceof ApiError && (e.code === "function_fetched" || e.code === "function_compiled"))) {
        toast({ title: "Couldn't sync with the VS Code editor", description: `${errorText(e)} Your edits are still here; they sync on your next change.`, tone: "danger" });
      }
    }
  };
  const run = (remote?: FunctionWorkcopy) => (pending.current = (pending.current ?? Promise.resolve()).then(() => reconcile(remote)));

  // First read: a working copy saved elsewhere wins over the Code tab, but not over a component just uploaded here.
  useEffect(() => {
    if (!live) return;
    let gone = false;
    workcopyApi.get(fn.id).then(
      (wc) => {
        if (gone) return;
        take(wc);
        if (wc.version) {
          if (!compiled(latest.current.draft) && specKey(wc.spec) !== specKey(latest.current.draft)) latest.current.setDraft(wc.spec); // the shared copy is the truth
        } else void run(); // no working copy yet: push this tab's unsaved edits, if any
      },
      () => undefined, // no rights to stage: the tab works as before, without sync
    );
    return () => void (gone = true);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once per function
  }, [fn.id, live]);

  // Push once typing stops.
  useEffect(() => {
    if (!live || synced.current === null || specKey(draft) === synced.current) return;
    const t = setTimeout(() => void run(), delay);
    return () => clearTimeout(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- run reads the latest values
  }, [draft, delay, live]);

  // Saved elsewhere (VS Code, the agent, another tab).
  useTopic(live ? `env.${envId}` : null, (ev) => {
    if (ev.kind !== "function.workcopy" || ev.payload.case !== "json") return;
    const p = parseJsonBytes<{ functionId: string; version: number; session?: string }>(ev.payload.value);
    if (p.functionId !== fn.id || p.version === version.current || p.session === session.current) return; // nothing new, or our own save
    void workcopyApi.get(fn.id).then((wc) => (wc.version !== version.current ? run(wc) : undefined), () => undefined);
  });

  return { flush: () => (live ? run() : Promise.resolve()) };
}

/** Opens the VS Code editor on a function (a new tab unless ui.functions.vscode.new_tab is off), after flush. */
export async function openFunctionEditor(id: string, flush?: () => Promise<void>, file?: string) {
  if (bootMode() === "mock")
    return void toast({
      title: "VS Code needs a Kild server",
      description: "The demo (?mock=1) runs in your browser with no functions backend, so there is no code to open. Start Kild (just dev-real) and open the function there.",
      tone: "info",
    });
  const theme = currentTheme() === "light" ? "light" : "dark";
  const url = `/editor/functions/${encodeURIComponent(id)}?theme=${theme}${file ? `&file=${encodeURIComponent(file)}` : ""}`;
  const newTab = getSetting("ui.functions.vscode.new_tab");
  const win = newTab ? window.open("about:blank", "_blank") : null; // opened in the click, so popup blockers allow it
  try {
    await flush?.();
  } catch {
    // the toast from the sync already explained it; open anyway with what the server has
  }
  if (win) {
    win.opener = null;
    win.location.href = url;
  } else if (newTab) toast({ title: "The browser blocked the new tab", description: "Allow pop-ups for this site, or turn off ui.functions.vscode.new_tab to open VS Code in this tab.", tone: "info" });
  else window.location.href = url;
}
