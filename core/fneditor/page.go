package fneditor

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Ext is the built Kild extension (extensions/kild-functions; rebuild with
// `just vscode-ext`). VS Code loads it as an additional built-in extension.
//
//go:embed all:ext
var extFS embed.FS

var extOnce = sync.OnceValues(func() (fs.FS, string) {
	sub, err := fs.Sub(extFS, "ext")
	if err != nil {
		panic(err)
	}
	h := sha256.New()
	var names []string
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	for _, n := range names {
		b, _ := fs.ReadFile(sub, n)
		h.Write([]byte(n + "\x00"))
		h.Write(b)
	}
	return sub, hex.EncodeToString(h.Sum(nil))[:12]
})

// Ext is the extension's files and their content hash (its URL path segment, for caching).
func Ext() (fs.FS, string) { return extOnce() }

// Workbench is what the editor page needs to start VS Code on one function.
type Workbench struct {
	Base       string // the build's URL path, /editor/vscode/<key>
	ESM        bool   // the build's loader: ES modules (VS Code 1.94 and later) or AMD (older builds)
	ExtPath    string // URL path of the extension folder, /editor/ext/<hash>
	FunctionID string
	Name       string // the function's name (window title)
	Dashboard  string // URL back to the function in the dashboard
	Dark       bool
	Gallery    string // Open VSX gallery URL (…/vscode/gallery), or empty
	ItemURL    string
	Webview    string // functions.editor.webview_origin: empty (Kild, on <hash>.<host>), an origin with {{uuid}}, same, or cdn
	SamePath   string // the same-origin webview host, /editor/webview/<key> (D144)
	ProbeMs    int    // functions.editor.webview_probe_timeout

	CompileOnSave bool // ui.functions.compile_on_save
}

// product is VS Code's construction options (IWorkbenchConstructionOptions
// plus the folder). The page completes what depends on its own URL.
func (w Workbench) product() map[string]any {
	theme, kind := "Default Light Modern", "light"
	if w.Dark {
		theme, kind = "Default Dark Modern", "dark"
	}
	pc := map[string]any{"nameShort": "Kild", "nameLong": "Kild · " + w.Name, "applicationName": "kild-functions", "dataFolderName": ".kild-functions", "enableTelemetry": false}
	if w.Gallery != "" {
		pc["extensionsGallery"] = gallery(w.Gallery, w.ItemURL)
		pc["linkProtectionTrustedDomains"] = []string{originOf(w.Gallery)}
	}
	return map[string]any{
		"productConfiguration": pc,
		"folderUri":            map[string]string{"scheme": "kildfn", "authority": strings.ToLower(w.FunctionID), "path": "/"},
		"initialColorTheme":    map[string]string{"themeType": kind},
		"windowIndicator":      map[string]string{"label": "$(zap) " + w.Name, "tooltip": "Kild function " + w.Name + ": saving updates its working copy; deploy from the Kild sidebar", "command": "kild.openPanel"},
		"homeIndicator":        map[string]string{"href": w.Dashboard, "icon": "arrow-left", "title": "Back to Kild"},
		"configurationDefaults": map[string]any{
			"kild.functionId":                                  w.FunctionID,
			"kild.galleryEnabled":                              w.Gallery != "",
			"kild.compile.onSave":                              w.CompileOnSave,
			"workbench.colorTheme":                             theme,
			"workbench.startupEditor":                          "none",
			"workbench.tips.enabled":                           false,
			"security.workspace.trust.enabled":                 false,
			"telemetry.telemetryLevel":                         "off",
			"files.autoSave":                                   "off",
			"window.commandCenter":                             true,
			"workbench.layoutControl.enabled":                  false,
			"extensions.ignoreRecommendations":                 true,
			"workbench.welcomePage.walkthroughs.openOnInstall": false,
		},
	}
}

// gallery is an Open VSX server's extension gallery as VS Code's product
// configuration names it (the layout VSCodium and the vscode-web sample use):
// the web needs resourceUrlTemplate to load a web extension's files.
func gallery(service, item string) map[string]string {
	base := strings.TrimSuffix(strings.TrimRight(service, "/"), "/gallery")
	return map[string]string{
		"serviceUrl":          service,
		"itemUrl":             item,
		"resourceUrlTemplate": base + "/unpkg/{publisher}/{name}/{version}/{path}",
		"latestUrlTemplate":   base + "/gallery/{publisher}/{name}/latest",
	}
}

func originOf(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		if j := strings.IndexByte(u[i+3:], '/'); j >= 0 {
			return u[:i+3+j]
		}
	}
	return u
}

// WebviewPre is where a build keeps the webview host (index.html, service-worker.js, fake.html).
const WebviewPre = "out/vs/workbench/contrib/webview/browser/pre/"

// IsWebviewHost reports a request to a webview origin: the first DNS label
// is the 52-character base-32 hash VS Code puts there (parentOriginHash).
func IsWebviewHost(host string) bool {
	label, _, _ := strings.Cut(host, ".")
	if len(label) != 52 {
		return false
	}
	for _, c := range label {
		if (c < '0' || c > '9') && (c < 'a' || c > 'v') {
			return false
		}
	}
	return true
}

// The page: VS Code's own web embedding (vscode-test-web's workbench-esm.html
// and main.ts; the vscode-web package's index.html for AMD builds).
var workbenchTpl = template.Must(template.New("wb").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0, maximum-scale=1.0, minimum-scale=1.0, user-scalable=no">
<meta name="color-scheme" content="{{if .Dark}}dark{{else}}light{{end}}">
<title>{{.Name}} · Kild</title>
<link rel="icon" href="{{.Base}}/favicon.ico" type="image/x-icon">
{{if .ESM}}<link data-name="vs/workbench/workbench.web.main" rel="stylesheet" href="{{.Base}}/out/vs/workbench/workbench.web.main.internal.css">
<style id="vscode-css-modules" type="text/css" media="screen"></style>{{else}}<link data-name="vs/workbench/workbench.web.main" rel="stylesheet" href="{{.Base}}/out/vs/workbench/workbench.web.main.css">{{end}}
<style>html,body{height:100%;margin:0;background:{{if .Dark}}#1f1f1f{{else}}#f8f8f8{{end}}}</style>
</head>
<body aria-label="">
<script src="{{.ExtPath}}/media/boot.js"></script>
<script>
(function () {
	const product = {{.Product}}, base = {{.Base}}, webview = {{.Webview}}, boot = globalThis.kildBoot;
	const q = new URLSearchParams(location.search);
	// The page's own origin, so a proxy in front of Kild needs no setting.
	product.additionalBuiltinExtensions = [{ scheme: location.protocol.slice(0, -1), authority: location.host, path: {{.ExtPath}} }];
	product.configurationDefaults["kild.server"] = location.origin;
	// ?file=: the file to open first (the extension checks it exists).
	if (q.get("file")) product.configurationDefaults["kild.openFile"] = q.get("file").slice(0, 1024);
	// VS Code names webview origins with crypto.subtle, which plain HTTP lacks (D144).
	boot.installSubtle();
	// Webviews: an origin of their own (<hash>.<host>) when the page is secure and it answers, else Kild's own address (D144).
	const cfg = product.configurationDefaults;
	window.kildWebview = boot.resolveWebview({ location: location, secure: window.isSecureContext, setting: webview, pre: new URL(base + "/{{.Pre}}", location.origin).pathname, same: {{.SamePath}},
		cdn: {{if eq .Webview "cdn"}}"https://{{"{{"}}uuid{{"}}"}}.vscode-cdn.net/stable/{{"{{"}}commit{{"}}"}}/{{.Pre}}"{{else}}""{{end}} }, {{.ProbeMs}}, fetch).then(function (p) {
		product.webviewEndpoint = p.endpoint;
		cfg["kild.webviewEndpoint"] = p.endpoint;
		cfg["kild.webviewMode"] = p.mode;
		cfg["kild.webviewTried"] = p.tried || "";
	});
	globalThis._VSCODE_FILE_ROOT = new URL(base + "/out/", location.origin).toString();
	window.product = product;
})();
</script>
{{if .ESM}}<script src="{{.Base}}/out/nls.messages.js"></script>
<script type="module">
const base = new URL({{.Base}}, location.origin).toString();
const { create, URI } = await import(base + "/out/vs/workbench/workbench.web.main.internal.js");
await window.kildWebview;
const config = window.product;
create(document.body, {
	...config,
	workspaceProvider: { trusted: true, payload: Object.create(null), workspace: { folderUri: URI.revive(config.folderUri) }, open: async () => false },
});
</script>{{else}}<script src="{{.Base}}/out/vs/loader.js"></script>
<script src="{{.Base}}/out/vs/webPackagePaths.js"></script>
<script>
(function () {
	const baseUrl = new URL({{.Base}}, window.location.origin).toString();
	Object.keys(self.webPackagePaths).forEach(function (key) {
		self.webPackagePaths[key] = baseUrl + "/node_modules/" + key + "/" + self.webPackagePaths[key];
	});
	require.config({
		baseUrl: baseUrl + "/out",
		recordStats: false,
		trustedTypesPolicy: window.trustedTypes && window.trustedTypes.createPolicy("amdLoader", {
			createScriptURL(value) {
				if (value.startsWith(window.location.origin)) return value;
				throw new Error("Invalid script url: " + value);
			}
		}),
		paths: self.webPackagePaths
	});
})();
</script>
<script src="{{.Base}}/out/vs/workbench/workbench.web.main.nls.js"></script>
<script src="{{.Base}}/out/vs/workbench/workbench.web.main.js"></script>
<script>
window.kildWebview.then(function () {
	const s = document.createElement("script");
	s.src = {{.Base}} + "/out/vs/code/browser/workbench/workbench.js";
	document.body.appendChild(s);
});
</script>{{end}}
</body>
</html>`))

// WriteWorkbench writes the editor page.
func WriteWorkbench(w io.Writer, wb Workbench) error {
	prod, err := json.Marshal(wb.product()) // json.Marshal escapes <, > and &: safe inside <script>
	if err != nil {
		return err
	}
	return workbenchTpl.Execute(w, struct {
		Workbench
		Product template.JS
		Pre     string
	}{wb, template.JS(prod), WebviewPre}) //nolint:gosec // JSON from json.Marshal, HTML-escaped
}

// Notice is the page shown while VS Code is being prepared, or when it cannot be.
type Notice struct {
	Title    string
	Body     string // what happened and why
	Fix      string // what to do (a command or setting), optional
	Error    bool   // a failure: an error icon and Copy error
	Status   string // the status endpoint to poll; empty: no polling (a final error)
	Retry    string // the endpoint that starts the download again, optional
	Back     string // the dashboard URL; empty: no Back to Kild (inside a webview)
	Dark     bool
	HTTPCode int
}

// DownloadFix is what to do when VS Code cannot be downloaded or checked.
const DownloadFix = "To fix it, an admin opens Settings → Function editor and checks VS Code for the Web download (functions.editor.vscode.url) and " +
	"VS Code download checksum (functions.editor.vscode.integrity), or runs: kild config set functions.editor.vscode.url <url>. " +
	"Without internet, download the archive on another machine and set the URL to file:///path/to/the/archive. Then press Try again."

var noticeTpl = template.Must(template.New("notice").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="{{if .Dark}}dark{{else}}light{{end}}">
<title>{{.Title}} · Kild</title>
<style>
:root{--bg:{{if .Dark}}#141416{{else}}#f6f6f7{{end}};--card:{{if .Dark}}#1c1c1f{{else}}#fff{{end}};--fg:{{if .Dark}}#ededf0{{else}}#18181b{{end}};--muted:{{if .Dark}}#a1a1aa{{else}}#5f5f6b{{end}};--line:{{if .Dark}}#2c2c31{{else}}#e4e4e7{{end}};--accent:#0a84ff;--danger:#ff453a;--ease-out:cubic-bezier(0.23,1,0.32,1)}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--fg);font:14px/1.5 -apple-system,BlinkMacSystemFont,"SF Pro Text","Segoe UI",system-ui,sans-serif;-webkit-font-smoothing:antialiased}
.card{width:min(32rem,calc(100vw - 2rem));background:var(--card);border-radius:16px;padding:22px 24px;box-shadow:0 0 0 1px var(--line),0 12px 40px -12px rgba(0,0,0,.25);animation:in 420ms var(--ease-out) both}
@keyframes in{from{opacity:0;transform:translateY(6px) scale(.98)}}
h1{font-size:15px;font-weight:600;margin:0 0 6px;display:flex;align-items:center;gap:10px}
p{margin:0 0 10px;color:var(--muted)}
.errtext{color:var(--fg);font:12px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace;background:var(--bg);border-radius:8px;padding:8px 10px;white-space:pre-wrap;word-break:break-word}
.bar{height:4px;border-radius:4px;background:var(--line);overflow:hidden;margin:14px 0 6px}
.bar i{display:block;height:100%;width:0;background:var(--accent);border-radius:4px;transition:width 300ms var(--ease-out)}
.meta{font-size:12px;color:var(--muted);font-variant-numeric:tabular-nums;min-height:18px}
.row{display:flex;gap:8px;margin-top:14px;flex-wrap:wrap}
a.btn,button{appearance:none;border:0;cursor:pointer;font:inherit;font-weight:500;font-size:13px;border-radius:8px;padding:6px 12px;text-decoration:none;color:var(--fg);background:var(--bg);box-shadow:0 0 0 1px var(--line);transition:transform 160ms var(--ease-out)}
button.primary{background:var(--accent);color:#fff;box-shadow:none}
a.btn:active,button:active{transform:scale(.97)}
[hidden]{display:none!important}
.ic{width:16px;height:16px;flex-shrink:0;display:grid;place-items:center}
.ic svg{width:16px;height:16px;color:var(--danger);animation:pop 420ms cubic-bezier(.34,1.56,.64,1) both}
@keyframes pop{from{transform:scale(.4);opacity:0}}
/* loading.dev "classic" (building) */
.ld{position:relative;width:16px;height:16px}
.ld span{position:absolute;top:calc(50% - 4%);left:calc(50% - 12%);width:24%;height:8%;background:currentColor;border-radius:6px;transform:rotate(calc(var(--i)*30deg)) translate(146%);animation:f 1.2s linear infinite;animation-delay:calc(1.2s*(var(--i) - 12)/12)}
@keyframes f{from{opacity:1}to{opacity:.15}}
@media (prefers-reduced-motion:reduce){.ld span{animation:none;opacity:.5}.card,.ic svg{animation:none}}
</style>
</head>
<body>
<template id="erricon"><svg viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="7" fill="currentColor"/><path d="M8 4.5v4.2" stroke="#fff" stroke-width="1.6" stroke-linecap="round"/><circle cx="8" cy="11.3" r=".95" fill="#fff"/></svg></template>
<main class="card" role="status" aria-live="polite">
<h1>{{if or .Status .Error}}<span class="ic" id="ic">{{if .Error}}<svg viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="7" fill="currentColor"/><path d="M8 4.5v4.2" stroke="#fff" stroke-width="1.6" stroke-linecap="round"/><circle cx="8" cy="11.3" r=".95" fill="#fff"/></svg>{{else}}<span class="ld" aria-hidden="true">{{range $i := 12}}<span style="--i:{{$i}}"></span>{{end}}</span>{{end}}</span>{{end}}<span id="t">{{.Title}}</span></h1>
{{if .Error}}<p>Kild could not set up the editor:</p><p class="errtext" id="e">{{.Body}}</p>{{else}}<p id="b">{{.Body}}</p><p class="errtext" id="e" hidden></p>{{end}}
<p id="fix"{{if not .Fix}} hidden{{end}}>{{.Fix}}</p>
{{if and .Status (not .Error)}}<div id="prog"><div class="bar"><i id="p"></i></div><div class="meta" id="m"></div></div>{{end}}
<div class="row">{{if .Retry}}<button class="primary" id="r" type="button"{{if and .Status (not .Error)}} hidden{{end}}>Try again</button>{{end}}<button type="button" id="c"{{if not .Error}} hidden{{end}}>Copy error</button>{{if .Back}}<a class="btn" href="{{.Back}}">Back to Kild</a>{{end}}</div>
</main>
<script>
(function () {
	const status = {{.Status}}, retry = {{.Retry}}, failed = {{.Error}}, fix = {{.DownloadFix}};
	const $ = (id) => document.getElementById(id);
	const mb = (n) => (n / 1048576).toFixed(1) + " MB";
	$("c").onclick = async () => {
		const text = $("t").textContent + "\n" + $("e").textContent + ($("fix").hidden ? "" : "\n" + $("fix").textContent);
		try { await navigator.clipboard.writeText(text); $("c").textContent = "Copied"; } catch (e) { $("c").textContent = "Select the text to copy it"; }
		setTimeout(() => ($("c").textContent = "Copy error"), 1600);
	};
	function fail(msg) {
		$("t").textContent = "Couldn't prepare the editor";
		if ($("b")) $("b").textContent = "Kild could not set up the editor:";
		$("e").textContent = msg; $("e").hidden = false;
		if (!$("fix").textContent) $("fix").textContent = fix;
		$("fix").hidden = false;
		if ($("prog")) $("prog").hidden = true;
		$("ic").replaceChildren($("erricon").content.cloneNode(true));
		if ($("r")) $("r").hidden = false;
		$("c").hidden = false;
	}
	async function poll() {
		try {
			const r = await fetch(status, { credentials: "same-origin" });
			const s = await r.json();
			if (s.state === "ready") return location.reload();
			if (s.state === "failed") return fail(s.error || "The download failed.");
			if ($("p") && s.totalBytes) $("p").style.width = Math.min(100, (100 * s.doneBytes) / s.totalBytes) + "%";
			if ($("m")) $("m").textContent = s.doneBytes ? mb(s.doneBytes) + (s.totalBytes ? " of " + mb(s.totalBytes) : "") : "Connecting…";
		} catch (e) {
			if ($("m")) $("m").textContent = "Kild is not answering: retrying…";
		}
		setTimeout(poll, 700);
	}
	if ($("r")) $("r").onclick = async () => {
		$("r").hidden = true;
		await fetch(retry, { method: "POST", credentials: "same-origin" });
		location.reload();
	};
	if (status && !failed) poll();
})();
</script>
</body>
</html>`))

// WriteNotice writes a notice page with its status code.
func WriteNotice(w http.ResponseWriter, n Notice) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if n.HTTPCode == 0 {
		n.HTTPCode = http.StatusOK
	}
	w.WriteHeader(n.HTTPCode)
	_ = noticeTpl.Execute(w, struct {
		Notice
		DownloadFix string
	}{n, DownloadFix})
}
