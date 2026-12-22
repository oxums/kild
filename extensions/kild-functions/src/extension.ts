// Kild Functions: VS Code for the Web opened by Kild on one function (D122).
//   - kildfn:/ is the function's working copy (fs.ts): saving writes it to Kild.
//   - The Kild activity-bar container, native first (VS Code UX guidelines:
//     tree views for data, webviews only where native UI can't do it):
//     Changes (SCM-style: changed files → diff; Deploy, Review, Discard as
//     view actions and a status-bar item), Test (a webview, panel.ts),
//     Invocations (live; Replay, Copy as curl, Open logs) and the
//     development copy's Logs. Every action is also a command, an
//     editor-title button or a context-menu entry.
//   - The Kild Agent chat, an editor tab of its own (panel.ts AgentTab): Ask
//     Agent opens it with the selection or file as context. It asks the
//     coding tasks' model (ai.coding.*) and keeps its conversations per
//     function in workspace state, so they survive closing the tab.
import * as vscode from "vscode";
import { Api, ApiError, type Invocation, type LogLine, type TestBody, type TestResult } from "./api";
import { type CompileResult, diagnosticText, failedResult, filesNow, isCompiled, megabytes, placeProblems, resultLine, runningText } from "./compile";
import { KildFS, SCHEME, Snapshots } from "./fs";
import { type AgentContext, agentPrompt, ago, deploySummary, diffFiles, isDev, lineStats, type PastConversation, parseDiag, relPath, remember, tunnelHint, withSettings } from "./logic";
import { AgentTab, PanelProvider } from "./panel";
import type { AgentItem, AgentState, ChangedFile, FromPanel, PanelState } from "./protocol";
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
  // The agent's conversation and its past ones, per function, in workspace state: closing the tab or reloading keeps them.
  type Saved = { conversation?: string; title?: string; items: AgentItem[]; history: PastConversation[] };
  const agentKey = `kild.agent.${fnId}`;
  const saved = ctx.workspaceState.get<Saved>(agentKey);
  const ui = {
    deploying: false,
    test: { busy: false, target: cfg.get<"development" | "deployed">("test.target", "development") } as PanelState["test"],
    agent: {
      busy: false,
      since: undefined as number | undefined,
      title: saved?.title,
      items: (saved?.items ?? []).map(({ undo: _, ...i }) => i) as AgentItem[], // the undo snapshot is not kept
      model: undefined as AgentState["model"],
      history: saved?.history ?? [],
    },
    logs: { busy: false, lines: [] } as PanelState["logs"],
    conversation: saved?.conversation,
    undo: undefined as { spec: import("./api").Spec; name: string } | undefined,
    logSeq: 0,
  };
  const persist = () =>
    void ctx.workspaceState.update(agentKey, {
      conversation: ui.conversation,
      title: ui.agent.title,
      items: ui.agent.items.filter((i) => i.role !== "error"),
      history: ui.agent.history,
    } satisfies Saved);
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
      agent: {
        busy: ui.agent.busy,
        since: ui.agent.since,
        title: ui.agent.title,
        items: ui.agent.items,
        history: ui.agent.history.map((h) => ({ id: h.id, title: h.title, at: h.at, count: h.items.length })),
        model: ui.agent.model,
        files: s.files.map((f) => f.path),
        sendOnEnter: vscode.workspace.getConfiguration("kild").get<boolean>("agent.sendOnEnter", true),
        promptHistory: vscode.workspace.getConfiguration("kild").get<number>("agent.promptHistory", 50),
      },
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
        // The latest edit's files diff against before the agent; older ones against the deployed code.
        return void lastFirstGroup().then(() => diffOne(m.path, ui.undo && ui.agent.items.some((i) => i.undo && i.changed?.some((c) => c.path === m.path)) ? ui.undo.name : "deployed"));
      case "open":
        return void vscode.window.showTextDocument(fs.uri(m.path));
      case "ask":
        return void askAgent(m.text, m.context);
      case "retry":
        return void retryAgent();
      case "undoAgent":
        return void undoAgent();
      case "reviewAgent":
        return void reviewAgent();
      case "newConversation":
        return void vscode.commands.executeCommand("kild.newConversation");
      case "history":
        return void vscode.commands.executeCommand("kild.agent.history");
      case "resume":
        return void resumeConversation(m.id);
      case "copy":
        return void vscode.env.clipboard.writeText(m.text);
      case "openAt":
        return void openAt(m.path, m.line);
      case "aiSettings":
        return void vscode.env.openExternal(vscode.Uri.parse(api.settingsURL("ai.coding")));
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
            `The Test view and the Kild Agent tab didn't load from Kild's own address (${endpoint}).`,
            "Open that address in a new tab: an error there says why. If an admin limited functions.editor.webview_same_origin, it must include kild.kild-functions; if VS Code was changed (functions.editor.vscode.url), set it back to its default. " +
              "Changes, Invocations and Logs still work, and every action is in the command palette: F1 → Kild.",
          ]
        : [
            `The Test view and the Kild Agent tab didn't load. VS Code shows them from a separate address (${host}) so they cannot reach your Kild session, and this browser could not load it.`,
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
    const views = "Webviews (Kild's Test view and Agent tab, Markdown preview, extension pages)";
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
  const agentTab = new AgentTab(ctx.extensionUri, state, onPanel, onStuck);
  ctx.subscriptions.push(
    vscode.window.registerWebviewViewProvider("kild.test", testPanel, { webviewOptions: { retainContextWhenHidden: true } }),
    // A Kild Agent tab left open comes back after a reload.
    vscode.window.registerWebviewPanelSerializer(AgentTab.type, { deserializeWebviewPanel: async (panel) => agentTab.attach(panel) }),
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
  // A Deploy row above the files, like Source Control's Commit button (a tree cannot draw a real button).
  const changes = tree<Change | "deploy">("kild.changes", () => (s.wc ? ((l) => (l.length ? ["deploy" as const, ...l] : l))(changeList()) : []), (c) => {
    if (c === "deploy") {
      const busy = state().deploying;
      const n = changeList().length;
      const it = new vscode.TreeItem(busy ? "Deploying…" : `Deploy ${n} change${n === 1 ? "" : "s"}`);
      it.iconPath = new vscode.ThemeIcon(busy ? "loading~spin" : "rocket", busy ? undefined : new vscode.ThemeColor("button.background"));
      it.tooltip = busy ? "The working copy is being deployed." : `Deploy the working copy as a new revision (${deployKey})`;
      it.contextValue = "deploy";
      if (!busy) it.command = { command: "kild.deploy", title: "Deploy" };
      return it;
    }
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
  const compileBar = vscode.window.createStatusBarItem("kild.compileItem", vscode.StatusBarAlignment.Left, 97);
  compileBar.name = "Kild compile";
  ctx.subscriptions.push(bar, deployBar, checkBar, compileBar);
  const deployKey = /mac/i.test(globalThis.navigator?.platform ?? "") ? "⌥⌘↩" : "Ctrl+Alt+Enter";

  const render = () => {
    const st = state();
    const list = changeList();
    const n = list.length;
    void vscode.commands.executeCommand("setContext", "kild.loaded", st.ready);
    void vscode.commands.executeCommand("setContext", "kild.dirty", st.dirty);
    void vscode.commands.executeCommand("setContext", "kild.deploying", st.deploying);
    void vscode.commands.executeCommand("setContext", "kild.testing", ui.test.busy);
    void vscode.commands.executeCommand("setContext", "kild.compiled", isCompiled(s.wc?.spec));
    renderCompile();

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
    agentTab.update();
  };
  s.onChange(render);

  // ---- compile: source that Kild turns into one component (f/wasm, D363) ----
  // Progress and the result are in the status bar, the errors in Problems and on
  // their lines, what the compiler printed in its own output channel. Only a
  // compile that failed as such raises a message
  // (https://code.visualstudio.com/api/ux-guidelines/notifications).
  const compileDiags = vscode.languages.createDiagnosticCollection("kild.compile");
  const compileOut = vscode.window.createOutputChannel("Kild Compile");
  const compiling = {
    run: undefined as { ac: AbortController; since: number; text?: string; done?: number; total?: number } | undefined,
    last: undefined as CompileResult | undefined,
    tick: undefined as ReturnType<typeof setInterval> | undefined,
  };
  ctx.subscriptions.push(compileDiags, compileOut, { dispose: () => (compiling.run?.ac.abort(), clearInterval(compiling.tick)) });
  const compileKey = /mac/i.test(globalThis.navigator?.platform ?? "") ? "⇧⌘B" : "Ctrl+Shift+B";

  function renderCompile() {
    if (!isCompiled(s.wc?.spec)) return compileBar.hide();
    const { run, last } = compiling;
    const ms = run ? Date.now() - run.since : 0;
    // A quick one goes from result to result without a flicker.
    if (run && ms >= vscode.workspace.getConfiguration("kild").get<number>("network.spinnerDelay", 300)) {
      compileBar.text = `$(loading~spin) ${runningText(run, ms)}`;
      compileBar.tooltip = "Click to stop this compile";
      compileBar.command = "kild.cancelCompile";
    } else if (last) {
      const line = resultLine(last, megabytes);
      const failed = last.outcome === "failed";
      compileBar.text = failed ? "$(error) Compile failed" : `$(${line.tone === "error" ? "error" : line.tone === "warning" ? "warning" : "pass"}) ${line.text}`;
      compileBar.tooltip = failed ? `${line.text}\nClick to compile again (${compileKey})` : last.diagnostics.length ? "Click to see the problems" : `Click to compile again (${compileKey})`;
      compileBar.command = last.diagnostics.length ? "workbench.actions.view.problems" : "kild.compile";
    } else {
      compileBar.text = "$(tools) Compile";
      compileBar.tooltip = `Compile the files as they are here, saved or not (${compileKey})`;
      compileBar.command = "kild.compile";
    }
    compileBar.show();
  }

  function showProblems(r: CompileResult) {
    compileDiags.clear();
    const entry = s.wc?.spec.entry ?? s.codeFiles[0]?.path ?? "";
    for (const [path, list] of placeProblems(r.diagnostics, s.codeFiles.map((f) => f.path), entry)) {
      const uri = fs.uri(path);
      compileDiags.set(
        uri,
        list.map(({ range: at, message, of }) => {
          const range = new vscode.Range(...at);
          const d = new vscode.Diagnostic(range, message, of.severity === "error" ? vscode.DiagnosticSeverity.Error : vscode.DiagnosticSeverity.Warning);
          d.source = "Kild";
          d.code = of.code;
          if (of.hint) d.relatedInformation = [new vscode.DiagnosticRelatedInformation(new vscode.Location(uri, range), of.hint)];
          return d;
        }),
      );
    }
  }

  /** Compiles what the editors hold now. A new one stops the one before.
   *  shortcut: problems are placed in the text that was sent, so lines typed while it compiles shift them until the next one; map them through the edits if compiles get slow. */
  async function compile() {
    const spec = s.wc?.spec;
    if (!spec || !isCompiled(spec))
      return void vscode.window.showInformationMessage("This function has nothing to compile: its runner runs the files as they are. Save, then test or deploy it.");
    compiling.run?.ac.abort();
    const ac = new AbortController();
    const run: NonNullable<typeof compiling.run> = { ac, since: Date.now() };
    compiling.run = run;
    clearInterval(compiling.tick);
    compiling.tick = setInterval(renderCompile, 250);
    const unsaved = new Map(vscode.workspace.textDocuments.filter((d) => d.isDirty && d.uri.scheme === SCHEME).map((d) => [relPath(d.uri.path), d.getText()]));
    compileOut.clear();
    let r: CompileResult;
    try {
      r = await api.compile(
        { language: spec.preset, entry: spec.entry, files: filesNow(s.codeFiles, unsaved) },
        (e) => {
          if (compiling.run !== run) return;
          if (e.type === "state") Object.assign(run, { text: e.text, done: undefined, total: undefined });
          else if (e.type === "progress") Object.assign(run, { done: e.doneBytes, total: e.totalBytes });
          else if (e.type === "log") compileOut.append(e.text.endsWith("\n") ? e.text : `${e.text}\n`);
        },
        ac.signal,
      );
    } catch (e) {
      r = ac.signal.aborted ? { ...failedResult(""), outcome: "cancelled" } : failedResult(msg(e));
    }
    if (compiling.run !== run) return; // a newer one took over
    compiling.run = undefined;
    clearInterval(compiling.tick);
    if (r.outcome !== "superseded" && r.outcome !== "cancelled") {
      compiling.last = r;
      showProblems(r);
      compileOut.appendLine([...r.diagnostics.map(diagnosticText), resultLine(r, megabytes).text].join("\n"));
    }
    renderCompile();
    if (r.outcome === "failed")
      void vscode.window.showErrorMessage(`Couldn't compile: ${r.message}`, "Compile again", "Show output").then((p) => {
        if (p === "Compile again") void compile();
        if (p === "Show output") compileOut.show(true);
      });
  }
  ctx.subscriptions.push(
    vscode.workspace.onDidSaveTextDocument((d) => {
      const path = relPath(d.uri.path);
      if (d.uri.scheme !== SCHEME || !s.codeFiles.some((f) => f.path === path) || !isCompiled(s.wc?.spec)) return;
      if (vscode.workspace.getConfiguration("kild").get<boolean>("compile.onSave", true)) void compile();
    }),
  );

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

  // ---- the Kild Agent tab ----
  const MAX_ASK = 20000; // the server's limit on one request (FunctionAgentAsk.text)
  const lastFirstGroup = async () => {
    // Diffs open beside the chat, not over it.
    if (agentTab.column && agentTab.column !== vscode.ViewColumn.One) await vscode.commands.executeCommand("workbench.action.focusFirstEditorGroup");
  };

  /** Ask Agent: open the tab with the selection (or the file) as a context chip. */
  async function openAgent(arg?: unknown) {
    const ed = vscode.window.activeTextEditor;
    const uri = arg instanceof vscode.Uri ? arg : undefined;
    let add: AgentContext | undefined;
    if (ed?.document.uri.scheme === SCHEME && (!uri || uri.toString() === ed.document.uri.toString())) {
      const path = relPath(ed.document.uri.path);
      const sel = ed.selection;
      // A selection ending at column 0 of a line does not take that line.
      const end = sel.end.character === 0 && sel.end.line > sel.start.line ? sel.end.line : sel.end.line + 1;
      add = sel.isEmpty ? { path } : { path, start: sel.start.line + 1, end, text: ed.document.getText(sel) };
    } else if (uri?.scheme === SCHEME && s.files.some((f) => f.path === relPath(uri.path))) add = { path: relPath(uri.path) }; // a file, not a folder
    agentTab.show();
    if (add) agentTab.post({ type: "context", add });
    agentTab.post({ type: "focus", section: "agent" });
    void loadModel();
  }

  /** Which model the agent asks (the coding tasks' choice), for the tab's header. */
  async function loadModel() {
    if (!s.fn) return;
    const fix = "The agent asks the coding tasks' provider: set ai.coding.instance (Settings → AI → Coding tasks: provider).";
    try {
      const r = await api.aiChoice(s.fn.environmentId);
      const c = r.coding;
      const p = r.items?.find((i) => i.id === c.provider);
      const who = p?.displayName || p?.name || c.provider || "";
      ui.agent.model = c.problem
        ? { label: "No model", detail: `${c.problem}. ${fix}`, problem: `${c.problem}. ${fix}` }
        : {
            label: c.model || "Default model",
            detail: `${[who, c.model, c.effort && `${c.effort} effort`].filter(Boolean).join(" · ")}\nThe coding tasks' model (ai.coding.instance, ai.coding.model, ai.coding.effort; empty ones follow the assistant's). Click to change it in Settings → AI.`,
          };
    } catch (e) {
      ui.agent.model = { label: "Model unknown", detail: `Couldn't read the AI settings (${msg(e)}). The agent still asks the coding tasks' model; reopen the tab to try again.` };
    }
    render();
  }

  async function askAgent(text: string, context: AgentContext[] = []) {
    if (!s.wc || ui.agent.busy || !text.trim()) return;
    const ed = vscode.window.activeTextEditor;
    const file = context[0]?.path ?? (ed?.document.uri.scheme === SCHEME ? relPath(ed.document.uri.path) : undefined);
    const prompt = agentPrompt(text, context);
    const items = ui.agent.items.filter((i) => i.role !== "error");
    if (prompt.length > MAX_ASK) {
      ui.agent.items = [...items, { role: "error", at: Date.now(), text: `This request is ${prompt.length.toLocaleString()} characters with its selections; Kild takes up to ${MAX_ASK.toLocaleString()} in one. Remove a selection chip or select fewer lines, then send again.` }];
      agentTab.post({ type: "prefill", text });
      return render();
    }
    await vscode.workspace.saveAll(false); // the agent sees what you see
    ui.agent = { ...ui.agent, busy: true, since: Date.now(), items: [...items, { role: "user", text: text.trim(), context: context.length ? context : undefined, at: Date.now() }] };
    render();
    try {
      const res = await vscode.window.withProgress({ location: vscode.ProgressLocation.Window, title: "Kild: the agent is working" }, () => api.ask(prompt, ui.conversation, file));
      ui.conversation = res.conversation.id;
      const answer = [...(res.conversation.items ?? [])].reverse().find((i) => i.role === "assistant");
      const changed = res.changed ?? [];
      const before = all(res.before.spec);
      const after = all(res.after.spec);
      const stats: ChangedFile[] = changed.map((p) => {
        const b = before.find((f) => f.path === p)?.content;
        const a = after.find((f) => f.path === p)?.content;
        return { path: p, kind: b === undefined ? "added" : a === undefined ? "deleted" : "modified", ...lineStats(b, a) };
      });
      if (changed.length) {
        ui.undo = { spec: res.before.spec, name: `agent-${Date.now()}` };
        snaps.put(ui.undo.name, before);
      }
      const prev = changed.length ? ui.agent.items.map((i) => (i.undo ? { ...i, undo: false } : i)) : ui.agent.items; // only the latest edit can be undone
      ui.agent = {
        ...ui.agent,
        busy: false,
        since: undefined,
        title: res.conversation.title || ui.agent.title,
        items: [...prev, { role: "assistant", text: answer?.text || "(The agent gave no answer.)", at: Date.now(), changed: stats.length ? stats : undefined, undo: changed.length > 0 }],
      };
      if (answer?.model && ui.agent.model && !ui.agent.model.problem) ui.agent.model = { ...ui.agent.model, label: answer.model };
      persist();
      s.adopt(res.after);
      s.scheduleCheck(true);
      if (changed.length && vscode.workspace.getConfiguration("kild").get<boolean>("agent.reviewAfterEdit", true)) await reviewAgent();
      if (!agentTab.visible)
        void vscode.window
          .showInformationMessage(changed.length ? `The agent changed ${changed.length} file${changed.length === 1 ? "" : "s"} of your working copy.` : "The agent answered.", "Show")
          .then((p) => p && agentTab.show());
    } catch (e) {
      const why = msg(e);
      const hint = /provider|model/i.test(why) ? " The agent asks the coding tasks' model: check ai.coding.instance and ai.coding.model in Settings → AI." : "";
      ui.agent = { ...ui.agent, busy: false, since: undefined, items: [...ui.agent.items, { role: "error", text: `${why}${hint}`, at: Date.now() }] };
      if (e instanceof ApiError && e.status === 401) fail("The agent couldn't edit", e);
      else if (!agentTab.visible) fail("The agent couldn't edit", e);
      else out.error(`The agent couldn't edit: ${why}`);
    }
    render();
  }

  /** Send the last request again, after an error. */
  function retryAgent() {
    const items = ui.agent.items.filter((i) => i.role !== "error");
    const last = items[items.length - 1];
    if (last?.role !== "user" || ui.agent.busy) return;
    ui.agent.items = items.slice(0, -1);
    void askAgent(last.text, last.context);
  }

  /** What the latest edit changed (else everything against the deployed code). */
  async function reviewAgent() {
    const last = [...ui.agent.items].reverse().find((i) => i.changed?.length && !i.undone);
    if (!ui.undo || !last?.undo) return review();
    const name = ui.undo.name;
    const items = last.changed!.map((c) => [fs.uri(c.path), snaps.uri(name, c.path), s.files.some((f) => f.path === c.path) ? fs.uri(c.path) : undefined] as const);
    await lastFirstGroup();
    await vscode.commands.executeCommand("vscode.changes", "What the agent changed", items).then(undefined, () => diffOne(last.changed![0]!.path, name));
  }

  async function openAt(path: string, line?: number) {
    if (!s.files.some((f) => f.path === path)) return void vscode.window.showInformationMessage(`${path} is not in your working copy any more.`);
    await lastFirstGroup();
    const ed = await vscode.window.showTextDocument(fs.uri(path), { preview: true });
    if (line) {
      const pos = new vscode.Position(Math.max(0, line - 1), 0);
      ed.selection = new vscode.Selection(pos, pos);
      ed.revealRange(new vscode.Range(pos, pos), vscode.TextEditorRevealType.InCenterIfOutsideViewport);
    }
  }

  async function undoAgent() {
    if (!ui.undo) return;
    const ok = await vscode.window.showWarningMessage("Undo the agent's edit?", { modal: true, detail: "The files it changed go back to how they were before it. Changes you saved since then in those files go too." }, "Undo edit");
    if (ok !== "Undo edit") return;
    try {
      await s.save({ spec: ui.undo.spec }, true);
      ui.agent.items = ui.agent.items.map((i) => (i.undo ? { ...i, undo: false, undone: true } : i));
      ui.undo = undefined;
      persist();
    } catch (e) {
      fail("Couldn't undo", e);
    }
    render();
  }

  /** Put the current conversation in history (if it has one) and start a new one. */
  function shelve() {
    if (ui.conversation && ui.agent.items.some((i) => i.role === "user")) {
      const limit = vscode.workspace.getConfiguration("kild").get<number>("agent.historyLimit", 20);
      const first = ui.agent.items.find((i) => i.role === "user")!.text;
      const title = ui.agent.title || (first.length > 60 ? `${first.slice(0, 60)}…` : first);
      ui.agent.history = remember(ui.agent.history, { id: ui.conversation, title, at: Date.now(), items: ui.agent.items.filter((i) => i.role !== "error") }, limit);
    }
    ui.conversation = undefined;
    ui.agent.title = undefined;
    ui.agent.items = [];
    ui.undo = undefined;
  }

  function resumeConversation(id: string) {
    const h = ui.agent.history.find((x) => x.id === id);
    if (!h) return;
    if (ui.agent.busy) return void vscode.window.showInformationMessage("The agent is still answering: open another conversation once it is done.");
    shelve();
    ui.conversation = h.id;
    ui.agent.title = h.title;
    ui.agent.items = h.items as AgentItem[];
    ui.agent.history = ui.agent.history.filter((x) => x.id !== id);
    persist();
    render();
    agentTab.show();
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
  cmd("kild.compile", () => compile());
  cmd("kild.cancelCompile", () => compiling.run?.ac.abort());
  cmd("kild.compileOutput", () => compileOut.show(true));
  cmd("kild.test", () => test(vscode.workspace.getConfiguration("kild").get("test.target", "development")));
  cmd("kild.testDeployed", () => test("deployed"));
  cmd("kild.askAgent", (a) => openAgent(a));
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
    if (ui.agent.busy) return void vscode.window.showInformationMessage("The agent is still answering: start a new conversation once it is done.");
    shelve();
    persist();
    render();
    agentTab.show();
    agentTab.post({ type: "focus", section: "agent" });
  });
  cmd("kild.agent.history", async () => {
    type Item = vscode.QuickPickItem & { id: string };
    const qp = vscode.window.createQuickPick<Item>();
    const forget = { iconPath: new vscode.ThemeIcon("trash"), tooltip: "Forget this conversation" };
    const fill = () =>
      (qp.items = ui.agent.history.map((h) => ({ id: h.id, label: h.title, description: `${h.items.length} message${h.items.length === 1 ? "" : "s"}`, detail: ago(new Date(h.at).toISOString()), buttons: [forget] })));
    fill();
    qp.title = "Kild Agent: past conversations";
    qp.placeholder = ui.agent.history.length ? "Pick one to continue it" : "No past conversations yet: New Conversation keeps the current one here.";
    qp.matchOnDescription = true;
    qp.onDidTriggerItemButton((e) => {
      ui.agent.history = ui.agent.history.filter((h) => h.id !== e.item.id);
      persist();
      fill();
      render();
    });
    qp.onDidAccept(() => {
      const id = qp.selectedItems[0]?.id;
      qp.hide();
      if (id) resumeConversation(id);
    });
    qp.onDidHide(() => qp.dispose());
    qp.show();
  });
  // The tab's context menu (webview/context in package.json): the clicked row's data-vscode-context.
  type Row = { text?: string };
  cmd("kild.agent.copyMessage", (a) => (a as Row | undefined)?.text !== undefined && vscode.env.clipboard.writeText((a as Row).text!));
  cmd("kild.agent.editMessage", (a) => (a as Row | undefined)?.text !== undefined && agentTab.post({ type: "prefill", text: (a as Row).text! }));
  cmd("kild.agent.review", () => reviewAgent());
  cmd("kild.agent.undo", () => undoAgent());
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
    void loadModel();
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
