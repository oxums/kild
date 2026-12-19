// The Kild webviews: the Test view in the Kild activity-bar container, beside
// its native tree views, and the Kild Agent chat, an editor tab of its own
// (a WebviewPanel, like the chat tabs of Kilo Code and Copilot). One page
// (src/webview/main.ts → media/panel.js) draws PanelState and posts actions
// back; the extension does the work, so commands and the webviews behave alike.
import * as vscode from "vscode";
import type { FromPanel, PanelState, ToPanel } from "./protocol";

type Kind = "test" | "agent";

/** The page of a Kild webview; onStuck runs when its script did not say it loaded within kild.panel.loadTimeout. */
function page(webview: vscode.Webview, ext: vscode.Uri, kind: Kind, onStuck: () => void, isLoaded: () => boolean) {
  const wait = vscode.workspace.getConfiguration("kild").get<number>("panel.loadTimeout", 8000);
  const timer = setTimeout(() => !isLoaded() && onStuck(), wait);
  const media = vscode.Uri.joinPath(ext, "media");
  webview.options = { enableScripts: true, localResourceRoots: [media] };
  const nonce = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
  const js = webview.asWebviewUri(vscode.Uri.joinPath(media, "panel.js"));
  const css = webview.asWebviewUri(vscode.Uri.joinPath(media, "panel.css"));
  // On the web the extension's files are http(s) URLs, which asWebviewUri keeps: allow their origin, whatever origin the webview has (D144).
  const own = /^https?$/.test(ext.scheme) ? ` ${ext.scheme}://${ext.authority}` : "";
  const bg = kind === "agent" ? "var(--vscode-editor-background)" : "var(--vscode-sideBar-background,var(--vscode-editor-background))";
  webview.html = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${webview.cspSource}${own} 'nonce-${nonce}'; script-src 'nonce-${nonce}'; img-src ${webview.cspSource}${own} data:;">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="stylesheet" href="${css}">
<style nonce="${nonce}">html,body{background:${bg};color:var(--vscode-foreground)}</style>
</head>
<body data-view="${kind}">
<div id="app" aria-live="polite"><div class="boot" id="boot"><strong>Loading…</strong></div></div>
<script nonce="${nonce}">
setTimeout(function () {
  if (window.kildPanel) return;
  var b = document.getElementById("boot");
  if (!b) return;
  b.className = "boot failed";
  b.innerHTML = "<strong>This Kild view's script didn't load.</strong>Reload the window (F1 → Developer: Reload Window). Everything here is also in the command palette: F1 → Kild.";
}, ${Math.max(1000, wait - 1000)});
</script>
<script nonce="${nonce}" src="${js}"></script>
</body>
</html>`;
  return timer;
}

export class PanelProvider implements vscode.WebviewViewProvider {
  private view?: vscode.WebviewView;

  /** Set once the page's script ran and said so. */
  loaded = false;

  constructor(
    private readonly kind: Kind,
    private readonly ext: vscode.Uri,
    private readonly state: () => PanelState,
    private readonly onMessage: (m: FromPanel) => void,
    private readonly onStuck: () => void,
  ) {}

  resolveWebviewView(view: vscode.WebviewView) {
    this.view = view;
    this.loaded = false;
    const timer = page(view.webview, this.ext, this.kind, this.onStuck, () => this.loaded);
    view.onDidDispose(() => clearTimeout(timer));
    view.webview.onDidReceiveMessage((m: FromPanel) => {
      if (m.type !== "ready") return this.onMessage(m);
      this.loaded = true;
      this.update();
    });
    view.onDidChangeVisibility(() => view.visible && this.update());
  }

  update() {
    void this.view?.webview.postMessage({ type: "state", state: this.state() } satisfies ToPanel);
  }

  post(m: ToPanel) {
    void this.view?.webview.postMessage(m);
  }
}

/** The Kild Agent chat: an editor tab that opens beside the code, restored after a reload. */
export class AgentTab {
  static readonly type = "kild.agent";
  private panel?: vscode.WebviewPanel;
  /** Messages for a page that has not said it loaded yet. */
  private pending: ToPanel[] = [];
  loaded = false;

  constructor(
    private readonly ext: vscode.Uri,
    private readonly state: () => PanelState,
    private readonly onMessage: (m: FromPanel) => void,
    private readonly onStuck: () => void,
  ) {}

  get visible() {
    return !!this.panel?.visible;
  }

  /** The editor group it is in (undefined: closed). */
  get column() {
    return this.panel?.viewColumn;
  }

  /** Open the tab, or bring it forward. */
  show(preserveFocus = false) {
    if (this.panel) return this.panel.reveal(undefined, preserveFocus);
    const where = vscode.workspace.getConfiguration("kild").get<string>("agent.openIn", "beside");
    const column = where === "active" || !vscode.window.activeTextEditor ? vscode.ViewColumn.Active : vscode.ViewColumn.Beside;
    this.attach(vscode.window.createWebviewPanel(AgentTab.type, "Kild Agent", { viewColumn: column, preserveFocus }, { retainContextWhenHidden: true }));
  }

  /** Take over a tab VS Code restored after a reload (registerWebviewPanelSerializer). */
  attach(panel: vscode.WebviewPanel) {
    this.panel = panel;
    this.loaded = false;
    panel.iconPath = { light: vscode.Uri.joinPath(this.ext, "media", "agent-light.svg"), dark: vscode.Uri.joinPath(this.ext, "media", "agent-dark.svg") };
    const timer = page(panel.webview, this.ext, "agent", this.onStuck, () => this.loaded);
    panel.webview.onDidReceiveMessage((m: FromPanel) => {
      if (m.type !== "ready") return this.onMessage(m);
      this.loaded = true;
      this.update();
      for (const p of this.pending.splice(0)) void panel.webview.postMessage(p);
    });
    panel.onDidChangeViewState(() => panel.visible && this.update());
    panel.onDidDispose(() => {
      clearTimeout(timer);
      if (this.panel === panel) this.panel = undefined;
      this.pending = [];
    });
  }

  update() {
    if (this.loaded) void this.panel?.webview.postMessage({ type: "state", state: this.state() } satisfies ToPanel);
  }

  post(m: ToPanel) {
    if (!this.panel) return;
    if (this.loaded) void this.panel.webview.postMessage(m);
    else this.pending.push(m);
  }
}
