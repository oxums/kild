// The Kild webview views (Test, Ask agent) in the Kild activity-bar container,
// beside its native tree views. The page (src/webview/main.ts → media/panel.js)
// draws PanelState and posts actions back; the extension does the work, so
// commands and the panel behave alike.
import * as vscode from "vscode";
import type { FromPanel, PanelState, ToPanel } from "./protocol";

export class PanelProvider implements vscode.WebviewViewProvider {
  private view?: vscode.WebviewView;

  /** Set once the page's script ran and said so. */
  loaded = false;

  constructor(
    private readonly kind: "test" | "agent",
    private readonly ext: vscode.Uri,
    private readonly state: () => PanelState,
    private readonly onMessage: (m: FromPanel) => void,
    /** Called when the page did not say it loaded within kild.panel.loadTimeout. */
    private readonly onStuck: () => void,
  ) {}

  resolveWebviewView(view: vscode.WebviewView) {
    this.view = view;
    this.loaded = false;
    const wait = vscode.workspace.getConfiguration("kild").get<number>("panel.loadTimeout", 8000);
    const timer = setTimeout(() => !this.loaded && this.onStuck(), wait);
    view.onDidDispose(() => clearTimeout(timer));
    const media = vscode.Uri.joinPath(this.ext, "media");
    view.webview.options = { enableScripts: true, localResourceRoots: [media] };
    const nonce = Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
    const js = view.webview.asWebviewUri(vscode.Uri.joinPath(media, "panel.js"));
    const css = view.webview.asWebviewUri(vscode.Uri.joinPath(media, "panel.css"));
    // On the web the extension's files are http(s) URLs, which asWebviewUri keeps: allow their origin, whatever origin the webview has (D144).
    const own = /^https?$/.test(this.ext.scheme) ? ` ${this.ext.scheme}://${this.ext.authority}` : "";
    view.webview.html = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${view.webview.cspSource}${own} 'nonce-${nonce}'; script-src 'nonce-${nonce}'; img-src ${view.webview.cspSource}${own} data:;">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="stylesheet" href="${css}">
<style nonce="${nonce}">html,body{background:var(--vscode-sideBar-background,var(--vscode-editor-background));color:var(--vscode-foreground)}</style>
</head>
<body data-view="${this.kind}">
<div id="app" aria-live="polite"><div class="boot" id="boot"><strong>Loading…</strong></div></div>
<script nonce="${nonce}">
setTimeout(function () {
  if (window.kildPanel) return;
  var b = document.getElementById("boot");
  if (!b) return;
  b.className = "boot failed";
  b.innerHTML = "<strong>The Kild panel's script didn't load.</strong>Reload the window (F1 → Developer: Reload Window). Everything here is also in the command palette: F1 → Kild.";
}, ${Math.max(1000, wait - 1000)});
</script>
<script nonce="${nonce}" src="${js}"></script>
</body>
</html>`;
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
