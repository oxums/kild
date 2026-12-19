// Package fneditor serves the function editor (D122): VS Code for the Web,
// opened on one function, with Kild's own extension (extensions/kild-functions,
// built into ext/) that reads and saves the function's working copy through
// the API and adds a Kild sidebar (Deploy, Test) and the Kild Agent chat tab.
//
// VS Code itself is not in the repository or the binary: on first use Kild
// downloads a pinned, MIT-licensed build of VS Code OSS for the web
// (functions.editor.vscode.url), checks it against its Subresource Integrity
// hash (functions.editor.vscode.integrity) and unpacks it under the data
// directory, where it is served as static files. Everything runs in the
// browser: there is no VS Code server, and the files are virtual (a
// FileSystemProvider over the API), so saving writes the working copy.
package fneditor

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

var group = config.GroupOf("Function editor")

var (
	SetEnabled = config.NewBool("functions.editor.enabled", true, config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), group,
		config.Desc("VS Code editor for functions", "Open in editor on a function's Code tab opens VS Code for the Web on its code, with a Kild sidebar to deploy, test and ask the assistant. Off hides it here."))
	SetURL = config.NewString("functions.editor.vscode.url", "https://registry.npmjs.org/vscode-web/-/vscode-web-1.91.1.tgz", group, config.IsAdvanced(),
		config.Desc("VS Code for the Web download", "Where Kild downloads the browser build of VS Code OSS (MIT) on first use: an https:// URL, or file:///path/to/build.tar.gz for servers without internet. "+
			"A .tar.gz with the build under functions.editor.vscode.root. Kild's own builds of microsoft/vscode release tags (ES modules, VS Code 1.94 and later) come from the vscode-web workflow: "+
			"https://github.com/lu2000luk/kild/releases/download/vscode-web-<tag>/vscode-web-<tag>.tar.gz with root vscode-web. Changing it downloads again."))
	SetIntegrity = config.NewString("functions.editor.vscode.integrity", "sha512-kzrbnxxmAmBDBLcTXQBM5Ehucdf35MI4pX1DHMPa6SFFg4IVKd18Qn6TrdG+VT4O4fk6nySovNP22GHky3nD8Q==", group, config.IsAdvanced(),
		config.Desc("VS Code download checksum", "The download's Subresource Integrity hash (sha256-…, sha384-… or sha512-…, base64). A file that does not match is refused and nothing is installed. "+
			"Empty: the checksum published next to the archive, <url>.sri (the vscode-web workflow writes it). Pinning it here means a changed release can never be installed."))
	SetRoot = config.NewString("functions.editor.vscode.root", "package/dist", group, config.IsAdvanced(),
		config.Desc("VS Code folder in the download", "The folder inside the archive that holds out/ and extensions/ (vscode-web for Kild's build, package/dist for the old vscode-web npm package)."))
	SetMaxBytes = config.NewInt("functions.editor.vscode.max_bytes", 256<<20, config.UnitOf("B"), config.Range(1<<20, 4<<30), group, config.IsAdvanced(),
		config.Desc("Largest VS Code download", "A download larger than this is stopped and refused."))
	SetMaxUnpacked = config.NewInt("functions.editor.vscode.max_unpacked_bytes", 1<<30, config.UnitOf("B"), config.Range(1<<20, 16<<30), group, config.IsAdvanced(),
		config.Desc("Largest unpacked VS Code", "Unpacking stops and is refused past this size (an archive bomb guard)."))
	SetTimeout = config.NewDuration("functions.editor.vscode.timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(10_000, 6*3_600_000), group, config.IsAdvanced(),
		config.Desc("VS Code download timeout", "How long the first-use download and unpacking may take."))
	SetGallery = config.NewString("functions.editor.extensions_gallery", "https://open-vsx.org/vscode/gallery", group, config.IsAdvanced(), config.IsDangerous(),
		config.Desc("Extension marketplace", "The Open VSX gallery editor users install extensions from (open-vsx.org, or your own Open VSX server's /vscode/gallery). Empty: no marketplace. "+
			"Extensions run in the browser as the signed-in user, with their access to Kild; the editor says so once to each user. Turn it off when you do not trust what your users install. "+
			"(Microsoft's marketplace may not be used by VS Code OSS builds.)"))
	SetGalleryItem = config.NewString("functions.editor.extensions_item_url", "https://open-vsx.org/vscode/item", group, config.IsAdvanced(),
		config.Desc("Extension page URL", "With an extension marketplace: where an extension's page is (Open VSX: https://open-vsx.org/vscode/item)."))
	SetWebview = config.NewString("functions.editor.webview_origin", "", group, config.IsAdvanced(),
		config.Desc("Webview origin", "Where VS Code loads webviews (the Kild Test view and Agent tab, Markdown preview, extension pages) from. VS Code wants each webview on an origin of its own, <hash>.<host>, so it cannot reach the editor's cookies or storage. "+
			"Empty: Kild serves them on <hash>.<the editor's host> when the page is HTTPS (or localhost) and that address answers (on localhost this needs nothing; on a domain, point a wildcard DNS record and certificate *.<host> at Kild), and otherwise on its own address (see Same-origin webviews). "+
			"An origin with {{uuid}} (https://{{uuid}}.webview.example.com) to serve them from another wildcard host that reaches Kild (it must answer, or Kild's own address is used), "+
			"same to always use Kild's own address, or cdn for Microsoft's vscode-cdn.net (only for builds of a Microsoft release tag, only over HTTPS; the browser then fetches those files from Microsoft)."))
	SetSameOrigin = config.NewString("functions.editor.webview_same_origin", "all", group, config.IsAdvanced(), config.IsDangerous(),
		config.Desc("Same-origin webviews", "Whose webviews may run on Kild's own address when no isolated webview origin can be had (plain HTTP, a tunnel, an IP address, a domain without a wildcard record). "+
			"Such a webview runs with the signed-in Kild session, like the editor's extensions themselves. all (the default), or extension ids separated by commas (kild.kild-functions, vscode.markdown-language-features) and vscode for VS Code's own views (extension pages, release notes). "+
			"Empty: none; their views then say how to get an isolated origin (HTTPS with a wildcard DNS record, or ssh -L <port>:localhost:<port> to open Kild on localhost)."))
	SetProbeTimeout = config.NewDuration("functions.editor.webview_probe_timeout", 2*time.Second, config.UnitOf("ms"), config.Range(200, 30_000), group, config.IsAdvanced(),
		config.Desc("Webview origin check timeout", "How long the editor page waits for the isolated webview origin to answer before it uses Kild's own address instead."))
)
