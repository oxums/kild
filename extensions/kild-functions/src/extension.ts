// Kild Functions: VS Code for the Web opened by Kild on one function (D122).
//   - kildfn:/ is the function's working copy (fs.ts): saving writes it to Kild.
//   - The Kild activity-bar container, native first (VS Code UX guidelines:
//     tree views for data, webviews only where native UI can't do it):
//     Changes (SCM-style: changed files → diff; Deploy, Review, Discard as
//     view actions and a status-bar item), Test and Ask agent (webviews,
//     panel.ts), Invocations (live; Replay, Copy as curl, Open logs) and the
//     development copy's Logs. Every action is also a command, an
//     editor-title button or a context-menu entry.
import * as vscode from "vscode";
import { Api, ApiError, type Invocation, type LogLine, type TestBody, type TestResult } from "./api";
import { KildFS, SCHEME, Snapshots } from "./fs";
import { ago, deploySummary, diffFiles, isDev, parseDiag, relPath, tunnelHint, withSettings } from "./logic";
import { PanelProvider } from "./panel";
import type { FromPanel, PanelState } from "./protocol";
import { Session } from "./session";

const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export async function activate(ctx: vscode.ExtensionContext) {
  const cfg = vscode.workspace.getConfiguration("kild");
  const folder = vscode.workspace.workspaceFolders?.find((f) => f.uri.scheme === SCHEME)?.uri;
  const fnId = cfg.get<string>("functionId") || folder?.authority || "";
  if (!fnId) return; // not opened by Kild's editor page
  const server = cfg.get<string>("server") || (globalThis as { location?: { origin: string } }).location?.origin || "";
  const api = new Api(server, fnId);
  const s = new Session(api);
  s.schema = vscode.Uri.joinPath(ctx.extensionUri, "schemas", "function-settings.json").toString();
  const all = (spec?: import("./api").Spec) => withSettings(spec, s.schema); // code files + .kild/function.json
  const root = folder ?? vscode.Uri.from({ scheme: SCHEME, authority: fnId.toLowerCase(), path: "/" });
  const snaps = new Snapshots();
  const fs = new KildFS(s, root, snaps);
  const diags = vscode.languages.createDiagnosticCollection("kild");
  const out = vscode.window.createOutputChannel("Kild", { log: true });
  ctx.subscriptions.push(
    vscode.workspace.registerFileSystemProvider(SCHEME, fs, { isCaseSensitive: true }),
    vscode.workspace.registerTextDocumentContentProvider(Snapshots.SCHEME, snaps),
    diags,
    out,
    { dispose: () => s.dispose() },
  );

  // ---- state the webviews show ----
  const ui = {
    deploying: false,
    test: { busy: false, target: cfg.get<"development" | "deployed">("test.target", "development") } as PanelState["test"],
    agent: { busy: false, items: [], changed: [], canUndo: false } as PanelState["agent"],
    logs: { busy: false, lines: [] } as PanelState["logs"],
    conversation: undefined as string | undefined,
    undo: undefined as { spec: import("./api").Spec; name: string } | undefined,
    logSeq: 0,
  };
  const state = (): PanelState => {
    const fn = s.fn;
    const wc = s.wc;
    const chk = s.check;
    return {
      ready: !!fn && !!wc,
      error: s.error,
      name: fn?.name ?? "Function",
      dirty: !!wc?.dirty,
      stale: !!wc?.stale,
      head: wc?.head ?? 0,
      serving: fn?.serving && { revision: fn.serving.revision, state: fn.serving.state },
      latest: fn?.latest && { revision: fn.latest.revision, state: fn.latest.state },
      changes: diffFiles(all(fn?.spec), all(wc?.spec)),
      deploying: ui.deploying,
      check: { state: chk.state, errors: chk.result?.errors ?? [], warnings: chk.result?.warnings ?? [], error: chk.error },
      invocations: s.invocations.map((i) => ({ ...i, dev: isDev(i) })),
      test: ui.test,
      agent: ui.agent,
      logs: ui.logs,
      spinnerDelay: vscode.workspace.getConfiguration("kild").get<number>("network.spinnerDelay", 300),
    };
  };
  const onPanel = (m: FromPanel) => {
    switch (m.type) {
      case "deploy":
        return void vscode.commands.executeCommand("kild.deploy");
      case "discard":
        return void vscode.commands.executeCommand("kild.discard");
      case "review":
        return void vscode.commands.executeCommand("kild.reviewChanges");
      case "diff":
        return void diffOne(m.path, ui.undo && ui.agent.changed.includes(m.path) ? ui.undo.name : "deployed");
      case "open":
        return void vscode.window.showTextDocument(fs.uri(m.path));
      case "ask":
        return void askAgent(m.text);
      case "undoAgent":
        return void undoAgent();
      case "newConversation":
        return void vscode.commands.executeCommand("kild.newConversation");
      case "test":
        return void test(m.target, m.body);
      case "logs":
        return void loadLogs();
      case "cancelTest":
        return void cancelBuild?.();
      case "dashboard":
        return void vscode.commands.executeCommand("kild.openDashboard");
      case "reload":
        return void vscode.commands.executeCommand("kild.reload");
    }
  };
  let warned = false; // one warning, even when both webviews fail
  const onStuck = () => {
    if (warned) return;
    warned = true;
    const kc = vscode.workspace.getConfiguration("kild");
    const endpoint = kc.get<string>("webviewEndpoint", "");
    const mode = kc.get<string>("webviewMode", "");
    const host = endpoint ? new URL(endpoint.replace("{{uuid}}", "x")).host.replace(/^x\./, "<id>.") : "its own origin";
    out.error(`The Kild webviews did not load from ${endpoint || "VS Code's default webview host"} (${mode || "unknown"} mode)`);
    const [message, detail] =
      mode === "same"
        ? [
            `The Test and Ask agent views didn't load from Kild's own address (${endpoint}).`,
            "Open that address in a new tab: an error there says why. If an admin limited functions.editor.webview_same_origin, it must include kild.kild-functions; if VS Code was changed (functions.editor.vscode.url), set it back to its default. " +
              "Changes, Invocations and Logs still work, and every action is in the command palette: F1 → Kild.",
          ]
        : [
            `The Test and Ask agent views didn't load. VS Code shows them from a separate address (${host}) so they cannot reach your Kild session, and this browser could not load it.`,
            "On a domain, point a wildcard DNS record and certificate *.<Kild's host> at Kild, or set functions.editor.webview_origin (Settings → Function editor → Webview origin) to a wildcard host that reaches Kild, or to same (Kild's own address). " +
              "Changes, Invocations and Logs still work, and every action is in the command palette: F1 → Kild.",
          ];
    void vscode.window.showWarningMessage(message, { modal: false, detail }, "Show commands", "Reload window").then((p) => {
      if (p === "Show commands") void vscode.commands.executeCommand("workbench.action.quickOpen", ">Kild: ");
      if (p === "Reload window") void vscode.commands.executeCommand("workbench.action.reloadWindow");
    });
  };
  // Once per browser and kind of address: webviews run on Kild's own address, with the user's session (D144).
  const sameOriginNotice = (server: string) => {
    const kc = vscode.workspace.getConfiguration("kild");
    if (kc.get<string>("webviewMode", "") !== "same") return;
    const http = server.startsWith("http:");
    const key = http ? "http" : "https";
    if (ctx.globalState.get<string>("kild.sameOriginNotice") === key) return;
    void ctx.globalState.update("kild.sameOriginNotice", key);
    const hint = http ? tunnelHint(server) : { command: "", open: "" };
    const tried = kc.get<string>("webviewTried", "");
    const triedHost = tried ? new URL(tried.replace("{{uuid}}", "x")).host.replace(/^x\./, "<id>.") : "";
    const views = "Webviews (Kild's Test and Ask agent views, Markdown preview, extension pages)";
    const message = http
      ? `${views} run on Kild's own address, with your Kild session, because this editor is on plain HTTP, where browsers give them no isolated address. They work, but they can't show this function's own files (images in a Markdown preview, for example): that needs a service worker, which browsers allow only over HTTPS.`
      : `${views} run on Kild's own address, with your Kild session, ${triedHost ? `because ${triedHost} did not answer (no wildcard DNS record or certificate, or a tunnel that forwards only Kild's own name)` : "as Kild is set up here"}. Everything in them works.`;
    const detail = http
      ? `For full isolation open Kild over HTTPS with a wildcard DNS record *.<its host>, or on localhost: ${hint.command}, then open ${hint.open}. An admin chooses whose views may run like this: functions.editor.webview_same_origin.`
      : "For isolation point a wildcard DNS record and certificate *.<Kild's host> at Kild, or set functions.editor.webview_origin to a wildcard host that reaches Kild. An admin chooses whose views may run like this: functions.editor.webview_same_origin.";
    const actions = http ? ["Copy ssh command", "OK"] : ["OK"];
    void vscode.window.showInformationMessage(message, { modal: false, detail }, ...actions).then((p) => {
      if (p === "Copy ssh command") void vscode.env.clipboard.writeText(hint.command).then(() => vscode.window.showInformationMessage(`Copied: ${hint.command}`));
    });
  };
  const testPanel = new PanelProvider("test", ctx.extensionUri, state, onPanel, onStuck);
  const agentPanel = new PanelProvider("agent", ctx.extensionUri, state, onPanel, onStuck);
  ctx.subscriptions.push(
    vscode.window.registerWebviewViewProvider("kild.test", testPanel, { webviewOptions: { retainContextWhenHidden: true } }),
    vscode.window.registerWebviewViewProvider("kild.agent", agentPanel, { webviewOptions: { retainContextWhenHidden: true } }),
  );

  // ---- native views: Changes, Invocations, Logs ----
  function tree<T>(id: string, list: () => T[], item: (t: T) => vscode.TreeItem) {
    const ev = new vscode.EventEmitter<void>();
    const view = vscode.window.createTreeView<T>(id, { treeDataProvider: { onDidChangeTreeData: ev.event, getChildren: (el?: T) => (el ? [] : list()), getTreeItem: item } });
    ctx.subscriptions.push(view, ev);
    return { view, refresh: () => ev.fire() };
  }

  type Change = { path: string; kind: "modified" | "added" | "deleted" };
  const changeList = (): Change[] => {
    const d = state().changes;
    const l: Change[] = [
      ...d.changed.map((path) => ({ path, kind: "modified" as const })),
      ...d.created.map((path) => ({ path, kind: "added" as const })),
      ...d.deleted.map((path) => ({ path, kind: "deleted" as const })),
    ];
    return l.sort((a, b) => a.path.localeCompare(b.path));
  };
  const LETTER = { modified: "M", added: "A", deleted: "D" } as const;
  const COLOR = { modified: "gitDecoration.modifiedResourceForeground", added: "gitDecoration.addedResourceForeground", deleted: "gitDecoration.deletedResourceForeground" } as const;
  const WORD = { modified: "Modified", added: "Added", deleted: "Deleted" } as const;
  const changes = tree<Change>("kild.changes", () => (s.wc ? changeList() : []), (c) => {
    const it = new vscode.TreeItem(fs.uri(c.path));
    const slash = c.path.lastIndexOf("/");
    it.label = c.path.slice(slash + 1);
    it.description = slash > 0 ? c.path.slice(0, slash) : undefined;
    it.iconPath = vscode.ThemeIcon.File;
    it.tooltip = `${c.path} · ${WORD[c.kind]} since revision ${s.wc?.baseRevision ?? "—"}\nClick for the diff against the deployed code.`;
    it.contextValue = `change.${c.kind}`;
    it.command = { command: "kild.openChange", title: "Open Changes", arguments: [c] };
    return it;
  });
  // M / A / D like Source Control, on the Changes rows and in the Explorer.
  const decoEv = new vscode.EventEmitter<undefined>();
  let decoMap = new Map<string, Change["kind"]>();
  ctx.subscriptions.push(
    decoEv,
    vscode.window.registerFileDecorationProvider({
      onDidChangeFileDecorations: decoEv.event,
      provideFileDecoration: (uri) => {
        const k = uri.scheme === SCHEME ? decoMap.get(relPath(uri.path)) : undefined;
        return k && { badge: LETTER[k], color: new vscode.ThemeColor(COLOR[k]), tooltip: `${WORD[k]} in your working copy` };
      },
    }),
  );

  const statusIcon = (n: number) => (n >= 500 || n === 0 ? "error" : n >= 400 ? "warning" : "pass");
  const statusColor = { error: "testing.iconFailed", warning: "problemsWarningIcon.foreground", pass: "testing.iconPassed" } as const;
  const invocations = tree<Invocation>("kild.invocations", () => s.invocations, (inv) => {
    const icon = inv.error ? "error" : statusIcon(inv.status);
    const what = inv.method ? `${inv.method} ${inv.path || "/"}` : inv.trigger;
    const it = new vscode.TreeItem(what);
    it.iconPath = new vscode.ThemeIcon(icon === "pass" ? "pass-filled" : icon, new vscode.ThemeColor(statusColor[icon]));
    it.description = `${isDev(inv) ? "working copy · " : ""}${inv.status || "—"} · ${inv.durationMs} ms · ${ago(inv.at)}`;
    const md = new vscode.MarkdownString(undefined, true);
    md.appendMarkdown(`**${what}** → ${inv.status || "no status"} in ${inv.durationMs} ms  \n${isDev(inv) ? "Working copy (development)" : "Deployed version"} · ${new Date(inv.at).toLocaleString()}`);
    if (inv.error) md.appendMarkdown("\n\n").appendCodeblock(inv.error, "text");
    md.appendMarkdown("\n\nClick for its logs · right-click to replay or copy as curl");
    it.tooltip = md;
    it.contextValue = inv.method || inv.trigger === "http" ? "invocation.replayable" : "invocation";
    it.command = { command: "kild.invocation.logs", title: "Open Logs", arguments: [inv] };
    return it;
  });
  const clock = setInterval(() => invocations.view.visible && invocations.refresh(), 30_000); // "3m ago" stays true
  ctx.subscriptions.push({ dispose: () => clearInterval(clock) });

  const logs = tree<LogLine>("kild.logs", () => ui.logs.lines, (l) => {
    const text = l.text ?? "";
    const it = new vscode.TreeItem(text.length > 200 ? text.slice(0, 200) + "…" : text || " ");
    const lvl = (l.level ?? "").toLowerCase();
    it.iconPath =
      l.stream === "stderr" || lvl.startsWith("err")
        ? new vscode.ThemeIcon("error", new vscode.ThemeColor("errorForeground"))
        : lvl.startsWith("warn")
          ? new vscode.ThemeIcon("warning", new vscode.ThemeColor("problemsWarningIcon.foreground"))
          : l.stream === "build"
            ? new vscode.ThemeIcon("tools")
            : l.stream === "system"
              ? new vscode.ThemeIcon("info")
              : new vscode.ThemeIcon("debug-stackframe-dot");
    if (l.timeMs) it.description = new Date(Number(l.timeMs)).toLocaleTimeString();
    it.tooltip = `${l.stream ?? "log"}${l.level ? ` · ${l.level}` : ""}\n${text}`;
    return it;
  });
  // While the Logs view is open it follows the development copy (quietly: the progress bar only on Refresh).
  let follow: ReturnType<typeof setInterval> | undefined;
  const followLogs = () => {
    clearInterval(follow);
    follow = undefined;
    if (!logs.view.visible) return;
    void loadLogs();
    follow = setInterval(() => void loadLogs(), Math.max(500, vscode.workspace.getConfiguration("kild").get<number>("dev.pollInterval", 1000)));
  };
  ctx.subscriptions.push(logs.view.onDidChangeVisibility(followLogs), { dispose: () => clearInterval(follow) });

  // ---- status bar: what you are editing, and Deploy when there is something to deploy ----
  const bar = vscode.window.createStatusBarItem("kild.state", vscode.StatusBarAlignment.Left, 100);
  bar.name = "Kild function";
  bar.command = "kild.openPanel";
  const deployBar = vscode.window.createStatusBarItem("kild.deployItem", vscode.StatusBarAlignment.Left, 99);
  deployBar.name = "Kild deploy";
  deployBar.command = "kild.deploy";
  const checkBar = vscode.window.createStatusBarItem("kild.check", vscode.StatusBarAlignment.Left, 98);
  checkBar.name = "Kild check";
  checkBar.command = "workbench.actions.view.problems";
  ctx.subscriptions.push(bar, deployBar, checkBar);
  const deployKey = /mac/i.test(globalThis.navigator?.platform ?? "") ? "⌥⌘↩" : "Ctrl+Alt+Enter";

  const render = () => {
    const st = state();
    const list = changeList();
    const n = list.length;
    void vscode.commands.executeCommand("setContext", "kild.loaded", st.ready);
    void vscode.commands.executeCommand("setContext", "kild.dirty", st.dirty);
    void vscode.commands.executeCommand("setContext", "kild.deploying", st.deploying);
    void vscode.commands.executeCommand("setContext", "kild.testing", ui.test.busy);

    const rev = st.serving ? `Revision ${st.serving.revision}` : "Not deployed";
    bar.text = st.deploying ? `$(loading~spin) Deploying ${st.name}…` : st.dirty ? `$(git-commit) ${st.name} · working copy` : `$(zap) ${st.name} · ${rev}`;
    bar.tooltip = st.error
      ? st.error
      : st.dirty
        ? `Your working copy has ${n || "settings"} change${n === 1 ? "" : "s"} that ${st.serving ? `revision ${st.serving.revision} doesn't` : "aren't deployed"}. Show Kild`
        : st.serving
          ? `Same as the deployed code (revision ${st.serving.revision}). Show Kild`
          : "Not deployed yet. Show Kild";
    bar.backgroundColor = st.stale ? new vscode.ThemeColor("statusBarItem.warningBackground") : undefined;
    bar.show();
    deployBar.text = `$(cloud-upload) Deploy${n ? ` ${n}` : ""}`;
    deployBar.tooltip = `Check and deploy your working copy (${deployKey}). You confirm what changes first.`;
    if (st.dirty && !st.deploying) deployBar.show();
    else deployBar.hide();
    const c = st.check;
    checkBar.text =
      c.state === "checking"
        ? "$(sync~spin) Checking"
        : c.error
          ? "$(warning) Not checked"
          : c.errors.length
            ? `$(error) ${c.errors.length}`
            : c.warnings.length
              ? `$(warning) ${c.warnings.length}`
              : "$(pass) Checked";
    checkBar.tooltip = c.error ?? ([...c.errors, ...c.warnings].join("\n") || "The runner checked your working copy: no problems.");
    if (st.dirty || c.state !== "idle") checkBar.show();
    else checkBar.hide();

    // Changes view: count badge, revision in its header, problems and a stale base as its message.
    changes.view.badge = n ? { value: n, tooltip: `${n} changed file${n === 1 ? "" : "s"}` } : undefined;
    changes.view.description = st.dirty ? `from ${st.serving ? `revision ${s.wc?.baseRevision ?? st.serving.revision}` : "nothing deployed"}` : st.serving ? `revision ${st.serving.revision}` : undefined;
    changes.view.message = st.error
      ? `Couldn't load: ${st.error}`
      : st.stale
        ? `Someone deployed revision ${st.head} after yours started from ${s.wc?.baseRevision}: Deploy replaces it. Review first if unsure.`
        : c.errors.length
          ? `${c.errors.length} problem${c.errors.length === 1 ? "" : "s"} block Deploy: see Problems (${/mac/i.test(globalThis.navigator?.platform ?? "") ? "⇧⌘M" : "Ctrl+Shift+M"}).`
          : undefined;
    decoMap = new Map(list.map((x) => [x.path, x.kind]));
    decoEv.fire(undefined);
    changes.refresh();
    invocations.view.description = s.invocations.length ? `${s.invocations.length} recent` : undefined;
    invocations.refresh();
    logs.view.message = ui.logs.error;
    logs.refresh();

    // Runner diagnostics in the Problems view, on their file and line when the message says.
    diags.clear();
    const byFile = new Map<string, vscode.Diagnostic[]>();
    const add = (m: string, sev: vscode.DiagnosticSeverity) => {
      const d = parseDiag(m);
      const path = d.path && s.files.some((f) => f.path === d.path) ? d.path : (s.wc?.spec.entry ?? s.codeFiles[0]?.path ?? "");
      const line = Math.max(0, (d.line ?? 1) - 1);
      const dg = new vscode.Diagnostic(new vscode.Range(line, Math.max(0, (d.col ?? 1) - 1), line, 1000), d.text, sev);
      dg.source = "Kild runner";
      byFile.set(path, [...(byFile.get(path) ?? []), dg]);
    };
    c.errors.forEach((m) => add(m, vscode.DiagnosticSeverity.Error));
    c.warnings.forEach((m) => add(m, vscode.DiagnosticSeverity.Warning));
    for (const [p, list2] of byFile) diags.set(fs.uri(p), list2);
    testPanel.update();
    agentPanel.update();
  };
  s.onChange(render);

  // ---- actions ----
  const fail = (title: string, e: unknown) => {
    const text = `${title}: ${msg(e)}`;
    out.error(text);
    if (e instanceof ApiError && e.status === 401) {
      void vscode.window.showErrorMessage(text, "Open Kild").then((p) => p && vscode.env.openExternal(vscode.Uri.parse(server + "/signin")));
      return;
    }
    void vscode.window.showErrorMessage(text);
  };

  async function deploy() {
    const fn = s.fn;
    const wc = s.wc;
    if (!fn || !wc) return;
    await vscode.workspace.saveAll(false);
    if (!s.wc?.dirty) {
      void vscode.window.showInformationMessage(`Nothing to deploy: your working copy is the deployed code of ${fn.name}.`);
      return;
    }
    const chk = await vscode.window.withProgress({ location: vscode.ProgressLocation.Window, title: "Kild: checking" }, () => s.runCheck());
    if (chk.result?.errors?.length) {
      void vscode.window.showErrorMessage(`Can't deploy ${fn.name}: the runner found ${chk.result.errors.length} problem${chk.result.errors.length === 1 ? "" : "s"}.`, {
        modal: true,
        detail: chk.result.errors.join("\n") + "\n\nThey are listed in the Problems view (⇧⌘M / Ctrl+Shift+M). Fix them, save, and deploy again.",
      });
      return;
    }
    let base = s.wc!.baseRevision;
    if (s.wc!.stale) {
      const pick = await vscode.window.showWarningMessage(`${fn.name} changed since you started`, {
        modal: true,
        detail: `Someone deployed different code (now revision ${s.wc!.head}) after the revision your working copy started from (${base}). Deploying yours replaces theirs. Review the changes first if unsure.`,
      }, "Replace theirs and deploy", "Review changes");
      if (pick === "Review changes") return void review();
      if (pick !== "Replace theirs and deploy") return;
      base = 0;
    }
    const d = diffFiles(all(fn.spec), all(s.wc!.spec));
    const warns = chk.result?.warnings ?? [];
    const ok = await vscode.window.showWarningMessage(
      `Deploy ${fn.name}?`,
      {
        modal: true,
        detail: `${deploySummary(d)}${warns.length ? `\n\nWarnings:\n${warns.join("\n")}` : ""}\n\nIt goes live as a new revision of its environment, replacing revision ${fn.serving?.revision ?? "—"}. Roll back from its Deployments tab.`,
      },
      "Deploy",
    );
    if (ok !== "Deploy") return;
    ui.deploying = true;
    render();
    try {
      const res = await api.deploy(s.wc!.spec, base, `Edit ${fn.name} in VS Code`);
      out.info(`Deployed ${fn.name} as revision ${res.revision}`);
      s.adopt(await api.discard());
      s.fn = await api.fn();
      for (const w of res.warnings ?? []) void vscode.window.showWarningMessage(`Deployed with a warning: ${w}`);
      void vscode.window.showInformationMessage(`Deploying ${fn.name} as revision ${res.revision}.`, "Open in Kild").then((p) => p && vscode.commands.executeCommand("kild.openDashboard"));
    } catch (e) {
      if (e instanceof ApiError && e.code === "function_changed") {
        const pick = await vscode.window.showWarningMessage(e.detail, { modal: true }, "Replace theirs and deploy");
        if (pick) {
          try {
            await api.deploy(s.wc!.spec, 0, `Edit ${fn.name} in VS Code`);
            s.adopt(await api.discard());
          } catch (e2) {
            fail("Couldn't deploy", e2);
          }
        }
      } else fail("Couldn't deploy", e);
    } finally {
      ui.deploying = false;
      render();
    }
  }

  async function review() {
    const fn = s.fn;
    const wc = s.wc;
    if (!fn || !wc) return;
    snaps.put("deployed", all(fn.spec));
    const d = diffFiles(all(fn.spec), all(wc.spec));
    const paths = [...d.changed, ...d.created, ...d.deleted];
    if (!paths.length) return void vscode.window.showInformationMessage("No file changes: your working copy has the deployed code.");
    const items = paths.map((p) => [fs.uri(p), snaps.uri("deployed", p), d.deleted.includes(p) ? undefined : fs.uri(p)] as const);
    try {
      await vscode.commands.executeCommand("vscode.changes", `${fn.name}: working copy ↔ deployed`, items);
    } catch {
      await diffOne(paths[0]!);
    }
  }

  async function diffOne(p: string, against = "deployed") {
    if (against === "deployed") snaps.put("deployed", all(s.fn?.spec));
    await vscode.commands.executeCommand("vscode.diff", snaps.uri(against, p), fs.uri(p), `${p} (${against === "deployed" ? "deployed" : "before the agent"} ↔ working copy)`);
  }

  // A process runner (f/source, f/oci) builds a container per version: Test first builds and
  // starts a development copy of the working copy (the server reuses one already building the
  // same version, so repeated Tests never pile up builds), showing its build log, then runs it.
  let cancelBuild: (() => void) | undefined;
  async function devReady(): Promise<boolean> {
    const k = vscode.workspace.getConfiguration("kild");
    const every = k.get<number>("dev.pollInterval", 1000);
    const since = Date.now();
    let cancelled = false;
    let after = ui.logSeq;
    ui.test = { ...ui.test, build: { state: "none", lines: [], since } };
    render();
    return vscode.window.withProgress(
      { location: vscode.ProgressLocation.Notification, title: `Kild: building ${s.fn?.name ?? "the function"}'s development copy`, cancellable: true },
      async (progress, token) => {
        const stop = () => {
          if (cancelled) return;
          cancelled = true;
          void api.devStop().catch((e) => out.warn(`Couldn't stop the development copy: ${msg(e)}`));
        };
        cancelBuild = stop;
        token.onCancellationRequested(stop);
        try {
          let dev = await api.devStart();
          for (;;) {
            const r = await api.devLogs(after).catch(() => undefined);
            if (r?.lines?.length) {
              after = Number(r.nextSeq) || after;
              for (const l of r.lines) out.appendLine(`[dev ${l.stream ?? "log"}] ${l.text ?? ""}`);
              ui.test.build = { ...ui.test.build!, lines: [...ui.test.build!.lines, ...r.lines].slice(-300) };
              ui.logs = { ...ui.logs, lines: [...ui.logs.lines, ...r.lines].slice(-500) };
            }
            ui.test.build = { ...ui.test.build!, state: cancelled ? "cancelled" : dev.state, message: dev.message };
            progress.report({ message: dev.message || dev.state });
            render();
            if (cancelled) {
              ui.test.error = "Cancelled: the development copy was stopped. Run the test again to build it again.";
              return false;
            }
            if (dev.state === "ready") return true;
            if (dev.state === "failed" || dev.state === "cancelled" || dev.state === "none") {
              ui.test.error = `The development copy didn't start (${dev.state}${dev.message ? `: ${dev.message}` : ""}). Its build log is above and in Output → Kild; fix the code or its Dockerfile settings, save, and test again.`;
              return false;
            }
            await new Promise((res) => setTimeout(res, every));
            dev = await api.devStatus();
          }
        } finally {
          ui.logSeq = after;
          cancelBuild = undefined;
        }
      },
    );
  }

  async function test(target: "development" | "deployed", body?: TestBody) {
    if (ui.test.busy) return void vscode.window.showInformationMessage("A test is already running: wait for it, or cancel it in the Kild panel.");
    if (!body) {
      const path = await vscode.window.showInputBox({ title: `Test ${target === "development" ? "your working copy" : "the deployed version"}`, prompt: "GET this path (use the Kild panel for other methods, bodies, schedules and queue batches)", value: "/" });
      if (path === undefined) return;
      body = { trigger: "http", method: "GET", path };
    }
    ui.test = { ...ui.test, busy: true, target, error: undefined, build: undefined };
    void vscode.commands.executeCommand("kild.test.focus");
    render();
    try {
      if (target === "development") await vscode.workspace.saveAll(false); // test what you see
      const proc = target === "development" && (s.wc?.spec.tier ?? s.fn?.spec.tier) === "process";
      let res: TestResult | undefined;
      for (let attempt = 0; !res; attempt++) {
        if (proc && !(await devReady())) break;
        try {
          res = target === "development" ? await api.testDev(body) : await api.testDeployed(body);
        } catch (e) {
          // The working copy changed while it built (a save, the agent): build that version, once more.
          if (!(e instanceof ApiError && e.code === "dev_copy_not_ready" && attempt < 1)) throw e;
        }
      }
      if (res) {
        ui.test = { ...ui.test, busy: false, result: res, processTier: proc, build: undefined };
        out.info(`Test (${target}) ${body.method ?? body.trigger} ${body.path ?? ""} → ${res.status} in ${res.invocation.durationMs} ms`);
        s.addInvocation(res.invocation);
      } else ui.test = { ...ui.test, busy: false };
    } catch (e) {
      ui.test = { ...ui.test, busy: false, error: msg(e), build: ui.test.build && { ...ui.test.build, state: "failed" } };
    }
    render();
  }

  async function askAgent(text?: string) {
    if (!s.wc) return;
    const ed = vscode.window.activeTextEditor;
    const file = ed?.document.uri.scheme === SCHEME ? ed.document.uri.path.slice(1) : undefined;
    if (text === undefined) {
      text = await vscode.window.showInputBox({ title: "Ask the agent to edit", prompt: "What should change? The agent edits your working copy; you review and deploy.", placeHolder: "Validate the request body and answer 400 when it is not JSON" });
      if (!text?.trim()) return;
      if (ed && file && !ed.selection.isEmpty) {
        const sel = ed.selection;
        text += `\n\nThe lines I selected (${file}:${sel.start.line + 1}-${sel.end.line + 1}):\n${ed.document.getText(sel)}`;
      }
      void vscode.commands.executeCommand("kild.agent.focus");
    }
    await vscode.workspace.saveAll(false); // the agent sees what you see
    ui.agent = { ...ui.agent, busy: true, error: undefined, items: [...ui.agent.items, { role: "user", text }] };
    render();
    try {
      const res = await vscode.window.withProgress({ location: vscode.ProgressLocation.Window, title: "Kild: the agent is working" }, () => api.ask(text!, ui.conversation, file));
      ui.conversation = res.conversation.id;
      const items = res.conversation.items ?? [];
      const answer = [...items].reverse().find((i) => i.role === "assistant");
      const changed = res.changed ?? [];
      ui.undo = changed.length ? { spec: res.before.spec, name: `agent-${Date.now()}` } : ui.undo;
      if (changed.length) snaps.put(ui.undo!.name, all(res.before.spec));
      ui.agent = { busy: false, items: [...ui.agent.items, { role: "assistant", text: answer?.text ?? "(no answer)" }], changed, canUndo: changed.length > 0 };
      s.adopt(res.after);
      s.scheduleCheck(true);
      if (changed.length && vscode.workspace.getConfiguration("kild").get<boolean>("agent.reviewAfterEdit", true)) {
        const items2 = changed.map((p) => [fs.uri(p), snaps.uri(ui.undo!.name, p), s.files.some((f) => f.path === p) ? fs.uri(p) : undefined] as const);
        await vscode.commands.executeCommand("vscode.changes", `What the agent changed`, items2).then(undefined, () => diffOne(changed[0]!, ui.undo!.name));
      }
    } catch (e) {
      ui.agent = { ...ui.agent, busy: false, error: msg(e) };
      fail("The agent couldn't edit", e);
    }
    render();
  }

  async function undoAgent() {
    if (!ui.undo) return;
    try {
      await s.save({ spec: ui.undo.spec }, true);
      ui.agent = { ...ui.agent, changed: [], canUndo: false };
      ui.undo = undefined;
      void vscode.window.showInformationMessage("Put your working copy back as it was before the agent's edit.");
    } catch (e) {
      fail("Couldn't undo", e);
    }
    render();
  }

  async function loadLogs() {
    if (ui.logs.busy || cancelBuild) return; // one request at a time; a build follows the log itself
    ui.logs = { ...ui.logs, busy: true };
    try {
      const r = await api.devLogs(ui.logSeq);
      const lines = r.lines ?? [];
      for (const l of lines) out.appendLine(`[dev ${l.stream ?? l.level ?? "log"}] ${l.text ?? ""}`);
      ui.logSeq = Number(r.nextSeq) || ui.logSeq;
      const changed = lines.length > 0 || !!ui.logs.error;
      ui.logs = { busy: false, lines: [...ui.logs.lines, ...lines].slice(-500) };
      if (changed) render();
    } catch (e) {
      const error = msg(e);
      const again = ui.logs.error === error;
      ui.logs = { ...ui.logs, busy: false, error };
      if (!again) render();
    }
  }

  const cmd = (id: string, run: (...a: unknown[]) => unknown) => ctx.subscriptions.push(vscode.commands.registerCommand(id, run));
  cmd("kild.deploy", () => deploy().catch((e) => fail("Couldn't deploy", e)));
  cmd("kild.test", () => test(vscode.workspace.getConfiguration("kild").get("test.target", "development")));
  cmd("kild.testDeployed", () => test("deployed"));
  cmd("kild.askAgent", () => askAgent());
  cmd("kild.reviewChanges", () => review());
  cmd("kild.showLogs", async () => {
    await loadLogs();
    out.show(true);
  });
  cmd("kild.refreshLogs", () => vscode.window.withProgress({ location: { viewId: "kild.logs" } }, loadLogs));
  cmd("kild.refreshInvocations", () => vscode.window.withProgress({ location: { viewId: "kild.invocations" } }, () => s.refresh().catch((e) => fail("Couldn't refresh", e))));
  const changeArg = (a: unknown) => (typeof a === "string" ? { path: a, kind: "modified" as const } : (a as Change | undefined));
  cmd("kild.openChange", async (a) => {
    const c = changeArg(a);
    if (!c) return;
    if (c.kind === "deleted") {
      snaps.put("deployed", all(s.fn?.spec));
      return void vscode.window.showTextDocument(snaps.uri("deployed", c.path), { preview: true });
    }
    await diffOne(c.path);
  });
  cmd("kild.openFile", (a) => {
    const c = changeArg(a);
    if (c && c.kind !== "deleted") void vscode.window.showTextDocument(fs.uri(c.path), { preview: false });
  });
  cmd("kild.newConversation", () => {
    ui.conversation = undefined;
    ui.agent = { busy: false, items: [], changed: [], canUndo: false };
    render();
    agentPanel.post({ type: "focus", section: "agent" });
  });
  cmd("kild.cancelTest", () => cancelBuild?.());
  // Invocations: replay the request, copy it as a curl of Kild's test API, read its logs.
  const replayBody = (inv: Invocation): TestBody => {
    const [path, query] = (inv.path || "/").split("?", 2);
    return { trigger: "http", method: inv.method || "GET", path, query };
  };
  cmd("kild.invocation.replay", (a) => {
    const inv = a as Invocation | undefined;
    if (inv) void test(isDev(inv) ? "development" : "deployed", replayBody(inv));
  });
  cmd("kild.invocation.curl", async (a) => {
    const inv = a as Invocation | undefined;
    if (!inv) return;
    const url = `${server}/v1/functions/${encodeURIComponent(fnId)}/${isDev(inv) ? "workcopy/test" : "test"}`;
    const body = JSON.stringify(replayBody(inv)).replace(/'/g, "'\\''");
    await vscode.env.clipboard.writeText(`curl -X POST '${url}' \\\n  -H "Authorization: Bearer $KILD_TOKEN" \\\n  -H 'Content-Type: application/json' \\\n  -d '${body}'`);
    void vscode.window.showInformationMessage("Copied as curl. It calls Kild's test API: set KILD_TOKEN to an API token first (kild tokens create, or the dashboard's API tokens settings).");
  });
  cmd("kild.invocation.logs", async (a) => {
    const inv = a as Invocation | undefined;
    if (!inv) return;
    const name = `invocation-${inv.id}`;
    const what = inv.method ? `${inv.method} ${inv.path || "/"}` : inv.trigger;
    const text = [
      `${what} → ${inv.status || "no status"} in ${inv.durationMs} ms · ${isDev(inv) ? "working copy" : "deployed"} · ${new Date(inv.at).toLocaleString()}`,
      ...(inv.error ? ["", `Error: ${inv.error}`] : []),
      "",
      ...(inv.logs?.length ? inv.logs : ["(This invocation printed nothing.)"]),
    ].join("\n");
    snaps.put(name, [{ path: "invocation.log", content: text }]);
    await vscode.window.showTextDocument(snaps.uri(name, "invocation.log"), { preview: true });
  });
  cmd("kild.reload", () => s.refresh().catch((e) => fail("Couldn't reload", e)));
  cmd("kild.openPanel", () => vscode.commands.executeCommand("kild.changes.focus"));
  cmd("kild.openDashboard", () => s.fn && vscode.env.openExternal(vscode.Uri.parse(api.dashboardURL(s.fn))));
  cmd("kild.discard", async () => {
    if (!s.wc?.dirty) return void vscode.window.showInformationMessage("Nothing to discard: your working copy is the deployed code.");
    const ok = await vscode.window.showWarningMessage("Discard your working copy?", {
      modal: true,
      detail: `Every change you saved since revision ${s.wc.baseRevision} goes away and the files show the deployed code again. This can't be undone.`,
    }, "Discard");
    if (ok !== "Discard") return;
    try {
      s.adopt(await api.discard());
    } catch (e) {
      fail("Couldn't discard", e);
    }
  });

  try {
    await s.load();
    out.info(`Opened ${s.fn?.name} (${fnId}) on ${server}`);
    // ?file= from the dashboard (untrusted: only a file this function has), else the entry file.
    const asked = relPath(cfg.get<string>("openFile", ""));
    const first = (asked && s.files.some((f) => f.path === asked) ? asked : undefined) ?? s.wc?.spec.entry ?? s.codeFiles[0]?.path;
    if (asked && first !== asked) out.warn(`Asked to open ${asked}, which this function does not have: opened ${first ?? "nothing"} instead`);
    if (first && !vscode.window.activeTextEditor) void vscode.window.showTextDocument(fs.uri(first), { preview: false });
    if (cfg.get<boolean>("galleryEnabled", false) && !ctx.globalState.get<boolean>("kild.galleryNotice")) {
      void ctx.globalState.update("kild.galleryNotice", true);
      void vscode.window
        .showInformationMessage(
          "Extensions you install here run in your browser as you: they can read and change what your Kild account can. Install only extensions you trust.",
          "Browse extensions",
          "OK",
        )
        .then((p) => p === "Browse extensions" && vscode.commands.executeCommand("workbench.view.extensions"));
    }
    sameOriginNotice(server);
  } catch (e) {
    fail("Couldn't open the function", e);
  }
  render();
}

export function deactivate() {}
