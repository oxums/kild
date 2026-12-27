// How each agent connects to Kild's MCP server (/mcp): its command, one-click
// link and configuration file, for each system and each way to hand it the token.
// Every format is from the client's own documentation, opened 2026-12-27; the
// page is noted at the client, and clients.test.ts pins what comes out.
//
// The token (docs: smallstep.com/blog/command-line-secrets, AWS "Mitigate the
// risks of using the AWS CLI to store your secrets"): text typed at a prompt is
// in no shell history, so "ask" comes first where a client has a command. A link
// never carries the token: it only names the variable.

export type System = "mac" | "linux" | "powershell" | "cmd";
export const SYSTEMS: { value: System; label: string }[] = [
  { value: "mac", label: "macOS" },
  { value: "linux", label: "Linux" },
  { value: "powershell", label: "PowerShell" },
  { value: "cmd", label: "cmd" },
];
const windows = (s: System) => s === "powershell" || s === "cmd";

/** ask: the command prompts for the token. env: it names a variable. inline: the token is in what is copied. */
export type Secret = "ask" | "env" | "inline";
export type Access = "read" | "stage" | "all";

export interface McpOptions {
  /** Where Kild is served, e.g. https://kild.example.com. */
  origin: string;
  system: System;
  secret: Secret;
  projectId?: string;
  readOnly?: boolean;
  /** Every operation as its own tool instead of the short set. */
  allOperations?: boolean;
  /** Kild's name in the client. */
  name: string;
  /** The environment variable that holds the token. */
  envVar: string;
  /** The token just created, for "inline"; without it a placeholder goes in. */
  token?: string;
}

export const PLACEHOLDER = "<your Kild token>";

/**
 * The endpoint with these choices. Windows gets several of them as one
 * ?options=: an & breaks a command that ends in a .cmd shim (npm's claude,
 * codex, npx…), quoted or not, because the shim runs it through cmd again.
 */
export function mcpUrl(o: Pick<McpOptions, "origin" | "system" | "projectId" | "readOnly" | "allOperations">): string {
  const base = `${o.origin.replace(/\/+$/, "")}/mcp`;
  const id = encodeURIComponent(o.projectId ?? "");
  const parts = [o.projectId && [`project=${id}`, `project:${id}`], o.readOnly && ["read_only=1", "read_only"], o.allOperations && ["tools=operations", "operations"]].filter((x) => !!x) as [string, string][];
  if (!parts.length) return base;
  return windows(o.system) && parts.length > 1 ? `${base}?options=${parts.map((p) => p[1]).join(",")}` : `${base}?${parts.map((p) => p[0]).join("&")}`;
}

/** One argument as the shell takes it literally: ' in bash, zsh and PowerShell, " in cmd (which leaves ${} alone). */
export function quote(system: System, s: string): string {
  if (system === "cmd") return `"${s.replaceAll('"', '""')}"`;
  return `'${s.replaceAll("'", system === "powershell" ? "''" : "'\\''")}'`;
}

/**
 * What was pasted is checked before it is used: whoever copied this very
 * command last has it on the clipboard, not the token.
 */
const NOT_A_TOKEN = "That is not a Kild token (it starts with kild_). Copy the token, then run this again.";
const ifTokenSh = (then: string) => `case "$T" in kild_*) ${then};; *) echo '${NOT_A_TOKEN}';; esac`;
const ifTokenPs = (then: string) => `if ($t -like 'kild_*') { ${then} } else { '${NOT_A_TOKEN}' }`;
const PS_ASK = "[Net.NetworkCredential]::new('', (Read-Host 'Kild token' -AsSecureString)).Password";
/** A PowerShell line for cmd: it must hold no double quote. Bypass: npm's claude.ps1 and codex.ps1 don't run otherwise. */
const viaPowerShell = (line: string) => `powershell -NoProfile -ExecutionPolicy Bypass -Command "${line}"`;

/** Command `args` with a last argument `prefix + token`; `ref` is how the client itself writes the variable. */
function command(o: McpOptions, args: (string | { q: string })[], prefix: string, ref: ((v: string) => string) | null, tail = ""): string {
  const line = (sys: System) => args.map((a) => (typeof a === "string" ? a : quote(sys, a.q))).join(" ");
  const end = tail && ` ${tail}`;
  if (o.secret !== "ask") return `${line(o.system)} ${quote(o.system, prefix + (o.secret === "env" && ref ? ref(o.envVar) : (o.token ?? PLACEHOLDER)))}${end}`;
  if (!windows(o.system)) return `printf 'Kild token: '; read -rs T; echo; ${ifTokenSh(`${line(o.system)} "${prefix}$T"${end}`)}; unset T`;
  const ps = `$t = ${PS_ASK}; ${ifTokenPs(`${line("powershell")} ('${prefix}' + $t)${end}`)}`;
  return o.system === "cmd" ? viaPowerShell(ps) : `${ps}; Remove-Variable t`;
}

/**
 * Asks for the token and keeps it as the variable, for this terminal and new
 * ones. On macOS and Linux in a file of its own that only you can read, named
 * from the shell's profile: profiles end up in dotfile repositories. On Windows
 * as a user variable. Running it again replaces the token. The line starts on a
 * new one, as a profile may not end with a newline; bash on macOS opens login
 * shells, which read .bash_profile or else .profile, never .bashrc.
 */
export function saveCommand(system: System, envVar: string): string {
  if (windows(system)) {
    const save = `[Environment]::SetEnvironmentVariable('${envVar}', $t, 'User')`;
    const ask = `$t = ${PS_ASK}; `;
    return system === "cmd" ? viaPowerShell(ask + ifTokenPs(save)) : `${ask}${ifTokenPs(`${save}; $env:${envVar} = $t`)}; Remove-Variable t`;
  }
  const f = savedIn(system, envVar).slice(2);
  const bash = system === "mac" ? `rc=~/.bash_profile; [ -f "$rc" ] || rc=~/.profile` : "rc=~/.bashrc";
  const save = `export ${envVar}="$T"; (umask 077; printf 'export ${envVar}=%s\\n' "$T" > ~/${f}); ${bash}; case "$SHELL" in *zsh) rc=~/.zshrc;; esac; grep -qs '${f}' "$rc" || printf '\\n. ~/${f}\\n' >> "$rc"`;
  return `printf 'Kild token: '; read -rs T; echo; ${ifTokenSh(save)}; unset T`;
}

/** Where saveCommand keeps the token. */
export const savedIn = (system: System, envVar: string) => (windows(system) ? "your Windows user variables" : `~/.${envVar.toLowerCase()}`);

export type ClientId = "claude-code" | "codex" | "cursor" | "vscode" | "gemini" | "claude-desktop" | "opencode" | "windsurf" | "zed" | "cline" | "junie" | "warp" | "goose" | "other";

export interface ClientFile {
  /** Where it is on this system. */
  path: string;
  /** A way to it inside the app, when there is one. */
  open?: string;
  code: string;
}

export interface Client {
  id: ClientId;
  label: string;
  /** Words that find it in the filter and the palette. */
  words?: string;
  /** SVGL slug; without one, logos.tsx draws it. */
  logo?: string;
  /** The ways it can take the token, best first. */
  secrets: Secret[];
  command?: (o: McpOptions) => string;
  /** A one-click install link, only with "env". */
  link?: (o: McpOptions) => string;
  file: (o: McpOptions) => ClientFile;
  /** What to do once it is added, and how to see that it worked. */
  then: string;
  /** What it needs or does differently. */
  note?: string;
}

const json = (v: unknown) => JSON.stringify(v, null, 2);
const token = (o: McpOptions) => o.token ?? PLACEHOLDER;
const bearer = (o: McpOptions, ref?: (v: string) => string) => ({ Authorization: `Bearer ${o.secret === "env" && ref ? ref(o.envVar) : token(o)}` });
const servers = (o: McpOptions, server: Record<string, unknown>, key = "mcpServers") => json({ [key]: { [o.name]: server } });
const dollar = (v: string) => `\${${v}}`;
const envRef = (v: string) => `\${env:${v}}`;
const brace = (v: string) => `{env:${v}}`;
const yaml = (s: string) => JSON.stringify(s); // a JSON string is a YAML double-quoted scalar
const base64 = (s: string) => btoa(String.fromCharCode(...new TextEncoder().encode(s)));

const cursorServer = (o: McpOptions) => ({ url: mcpUrl(o), headers: bearer(o, envRef) });

export const CLIENTS: Client[] = [
  {
    // https://code.claude.com/docs/en/mcp (add --transport http, --scope user, ${VAR} in headers)
    id: "claude-code",
    label: "Claude Code",
    words: "anthropic terminal cli",
    logo: "claude-code",
    secrets: ["ask", "env", "inline"],
    command: (o) => command(o, ["claude mcp add --transport http --scope user", o.name, { q: mcpUrl(o) }, "--header"], "Authorization: Bearer ", dollar),
    // The file is part of a repository, so it names the variable whatever was chosen.
    file: (o) => ({ path: ".mcp.json", open: "in your project's folder, for everyone who works on it", code: servers(o, { type: "http", url: mcpUrl(o), headers: bearer({ ...o, secret: "env" }, dollar) }) }),
    then: "Start a new session. /mcp lists it with its tools.",
  },
  {
    // https://learn.chatgpt.com/docs/extend/mcp; the flag: openai/codex codex-rs/cli/src/mcp_cmd.rs
    id: "codex",
    label: "Codex",
    words: "openai chatgpt terminal cli ide",
    logo: "codex_dark",
    secrets: ["env", "inline"],
    command: (o) => `codex mcp add ${o.name} --url ${quote(o.system, mcpUrl(o))} --bearer-token-env-var ${o.envVar}`,
    file: (o) => ({
      path: windows(o.system) ? "%USERPROFILE%\\.codex\\config.toml" : "~/.codex/config.toml",
      code: `[mcp_servers.${o.name}]\nurl = ${JSON.stringify(mcpUrl(o))}\n${o.secret === "env" ? `bearer_token_env_var = "${o.envVar}"` : `http_headers = { Authorization = ${JSON.stringify(`Bearer ${token(o)}`)} }`}`,
    }),
    then: "Start a new session. codex mcp list shows it. The CLI, the app and the IDE extension share it.",
  },
  {
    // https://docs.grok.com/build/agents-window/mcp and /mcp/install-links (cursor.com/docs/mcp redirects there)
    id: "cursor",
    label: "Cursor",
    words: "ide editor grok build",
    logo: "cursor_dark",
    secrets: ["env", "inline"],
    link: (o) => `cursor://anysphere.cursor-deeplink/mcp/install?name=${encodeURIComponent(o.name)}&config=${encodeURIComponent(base64(JSON.stringify(cursorServer(o))))}`,
    file: (o) => ({ path: windows(o.system) ? "%USERPROFILE%\\.cursor\\mcp.json" : "~/.cursor/mcp.json", open: "or .cursor/mcp.json in one project", code: servers(o, cursorServer(o)) }),
    then: "Kild's tools are listed under Available Tools. If not, Output › MCP Logs says why.",
  },
  {
    // https://code.visualstudio.com/docs/agents/reference/mcp-configuration (~/.copilot/mcp-config.json, ${VAR});
    // the link: microsoft/vscode-docs api/extension-guides/ai/mcp.md, which writes the editor's own file (${env:VAR})
    id: "vscode",
    label: "VS Code",
    words: "visual studio code github copilot ide editor",
    logo: "vscode",
    secrets: ["env", "inline"],
    link: (o) => `vscode:mcp/install?${encodeURIComponent(JSON.stringify({ name: o.name, type: "http", url: mcpUrl(o), headers: bearer(o, envRef) }))}`,
    file: (o) => ({ path: windows(o.system) ? "%USERPROFILE%\\.copilot\\mcp-config.json" : "~/.copilot/mcp-config.json", open: "Copilot CLI reads it too", code: servers(o, { type: "http", url: mcpUrl(o), headers: bearer(o, dollar), tools: ["*"] }) }),
    then: "MCP: List Servers in the Command Palette shows it.",
  },
  {
    // github.com/google-gemini/gemini-cli docs/tools/mcp-server.md and docs/reference/configuration.md
    id: "gemini",
    label: "Gemini CLI",
    words: "google terminal",
    logo: "gemini",
    secrets: ["ask", "env", "inline"],
    command: (o) => command(o, ["gemini mcp add --transport http --scope user", o.name, { q: mcpUrl(o) }, "--header"], "Authorization: Bearer ", dollar),
    file: (o) => ({ path: windows(o.system) ? "%USERPROFILE%\\.gemini\\settings.json" : "~/.gemini/settings.json", code: servers(o, { httpUrl: mcpUrl(o), headers: bearer(o, dollar) }) }),
    then: "Start a new session. /mcp lists it with its tools.",
  },
  {
    // github.com/geelen/mcp-remote README (--no-oauth: a refused token is an error, not a browser sign-in; no space after the colon: Claude Desktop on Windows does not escape it);
    // the paths: modelcontextprotocol.io/docs/develop/connect-local-servers
    id: "claude-desktop",
    label: "Claude Desktop",
    words: "anthropic app",
    logo: "claude-ai-icon",
    secrets: ["inline"],
    file: (o) => ({
      path:
        o.system === "mac"
          ? "~/Library/Application Support/Claude/claude_desktop_config.json"
          : o.system === "linux"
            ? "~/.config/Claude/claude_desktop_config.json"
            : "%APPDATA%\\Claude\\claude_desktop_config.json",
      open: "Settings › Developer › Edit Config",
      code: servers(o, {
        command: "npx",
        args: ["-y", "mcp-remote", mcpUrl(o), "--header", "Authorization:${KILD_AUTH}", "--no-oauth", ...(o.origin.startsWith("http:") ? ["--allow-http"] : [])],
        env: { KILD_AUTH: `Bearer ${token(o)}` },
      }),
    }),
    then: "Quit Claude Desktop and open it again. Kild's tools are under + › Connectors.",
    note: "It runs the mcp-remote package through npx, so Node.js must be installed on this computer.",
  },
  {
    // https://opencode.ai/docs/mcp-servers (mcp add --url --header KEY=VALUE, {env:VAR})
    id: "opencode",
    label: "OpenCode",
    words: "terminal cli sst",
    logo: "opencode",
    secrets: ["ask", "env", "inline"],
    command: (o) => command(o, ["opencode mcp add", o.name, "--global --url", { q: mcpUrl(o) }, "--header"], "Authorization=Bearer ", brace),
    file: (o) => ({
      path: windows(o.system) ? "%USERPROFILE%\\.config\\opencode\\opencode.json" : "~/.config/opencode/opencode.json",
      code: json({ $schema: "https://opencode.ai/config.json", mcp: { servers: { [o.name]: { type: "remote", url: mcpUrl(o), oauth: false, headers: bearer(o, brace) } } } }),
    }),
    then: "Start a new session. opencode mcp list shows it connected.",
  },
  {
    // https://docs.devin.ai/cli/extensibility/mcp/configuration (docs.windsurf.com redirects to docs.devin.ai);
    // it documents ${env:VAR} for the OAuth fields only, so the token itself goes in
    id: "windsurf",
    label: "Windsurf",
    words: "devin desktop codeium cascade ide editor cognition",
    logo: "windsurf",
    secrets: ["inline"],
    file: (o) => ({
      path: windows(o.system) ? "%APPDATA%\\devin\\mcp_config.json" : "~/.config/devin/mcp_config.json",
      code: servers(o, { url: mcpUrl(o), transport: "http", headers: bearer(o) }),
    }),
    then: "Start a new session. devin mcp list shows it.",
    note: "Windsurf is called Devin Desktop now. A version from before that reads ~/.codeium/windsurf/mcp_config.json and calls the address serverUrl.",
  },
  {
    // github.com/zed-industries/zed docs/src/ai/mcp.md
    id: "zed",
    label: "Zed",
    words: "ide editor",
    logo: "zed-logo_dark",
    secrets: ["inline"],
    file: (o) => ({
      path: windows(o.system) ? "%APPDATA%\\Zed\\settings.json" : "~/.config/zed/settings.json",
      open: "zed: open settings file in the command palette",
      code: servers(o, { url: mcpUrl(o), headers: bearer(o) }, "context_servers"),
    }),
    then: "Settings › AI › MCP Servers shows a green dot beside it.",
  },
  {
    // https://docs.cline.bot/mcp/mcp-overview (mcp add, "type": "streamableHttp"; no variables documented)
    id: "cline",
    label: "Cline",
    words: "vs code extension terminal cli",
    secrets: ["ask", "inline"],
    command: (o) => command(o, ["cline mcp add", o.name, { q: mcpUrl(o) }, "--transport http --header"], "Authorization: Bearer ", null, "--yes"),
    file: (o) => ({
      path: windows(o.system) ? "%USERPROFILE%\\.cline\\data\\settings\\cline_mcp_settings.json" : "~/.cline/data/settings/cline_mcp_settings.json",
      open: "MCP Servers › Configure › Configure MCP Servers",
      code: servers(o, { type: "streamableHttp", url: mcpUrl(o), headers: bearer(o) }),
    }),
    then: "MCP Servers in Cline lists it. The editor extension and the CLI share it.",
    note: "The command needs the Cline CLI. With only the editor extension, use the file.",
  },
  {
    // https://junie.jetbrains.com/docs/junie-cli-mcp-configuration.html (JetBrains AI Assistant documents no headers)
    id: "junie",
    label: "Junie",
    words: "jetbrains intellij webstorm pycharm goland ide",
    logo: "jetbrains",
    secrets: ["inline"],
    file: (o) => ({
      path: windows(o.system) ? "%USERPROFILE%\\.junie\\mcp\\mcp.json" : "~/.junie/mcp/mcp.json",
      open: "or .junie/mcp/mcp.json in one project",
      code: servers(o, { url: mcpUrl(o), headers: bearer(o) }),
    }),
    then: "/mcp in Junie lists it.",
    note: "JetBrains AI Assistant has no documented way to send a token to a remote server, so this is for Junie, JetBrains' agent.",
  },
  {
    // https://docs.warp.dev/agents/capabilities/mcp/
    id: "warp",
    label: "Warp",
    words: "terminal",
    logo: "warp",
    secrets: ["inline"],
    file: (o) => ({
      path: windows(o.system) ? "%USERPROFILE%\\.warp\\.mcp.json" : "~/.warp/.mcp.json",
      open: "or paste it in Settings › Agents › MCP servers › + Add",
      code: servers(o, { url: mcpUrl(o), headers: bearer(o) }),
    }),
    then: "Settings › Agents › MCP servers shows it running.",
  },
  {
    // https://goose-docs.ai: guides/config-files, getting-started/using-extensions (type streamable_http, headers);
    // its goose:// link has no place for a header
    id: "goose",
    label: "Goose",
    words: "block terminal cli desktop",
    secrets: ["inline"],
    file: (o) => ({
      path: windows(o.system) ? "%APPDATA%\\Block\\goose\\config\\config.yaml" : "~/.config/goose/config.yaml",
      open: "or goose configure › Add Extension › Remote Extension (Streamable HTTP)",
      code: `extensions:\n  ${o.name}:\n    type: streamable_http\n    name: ${o.name}\n    enabled: true\n    uri: ${yaml(mcpUrl(o))}\n    headers:\n      Authorization: ${yaml(`Bearer ${token(o)}`)}\n    timeout: 300`,
    }),
    then: "Start a new session: Kild's tools are there. goose configure lists it as an extension.",
  },
  {
    // https://modelcontextprotocol.io/specification (Streamable HTTP; Authorization: Bearer on every request)
    id: "other",
    label: "Another agent",
    words: "custom sdk generic header endpoint url",
    logo: "model-context-protocol",
    secrets: ["inline"],
    file: (o) => ({ path: "Any agent that connects to a remote MCP server (Streamable HTTP) and can send a header", code: `${mcpUrl(o)}\nAuthorization: Bearer ${token(o)}` }),
    then: "Ask it to list your Kild projects.",
    note: "Agents that only sign in with OAuth can't connect: Kild's MCP server takes tokens.",
  },
];

export const isClient = (v: unknown): v is ClientId => CLIENTS.some((c) => c.id === v);

/** The way the token is handed over: the chosen one, else the client's best. */
export const secretFor = (c: Client, want: Secret): Secret => (c.secrets.includes(want) ? want : c.secrets[0]!);

/** What its file holds: a file can't ask, and Claude Code's is in a repository. A variable where it reads one, else the token itself. */
export const fileSecret = (c: Client, s: Secret): Secret => (s === "inline" && c.id !== "claude-code" ? "inline" : c.secrets.includes("env") ? "env" : "inline");

/** A client's fastest way in with these options. */
export function primary(c: Client, o: McpOptions): { kind: "command"; text: string } | { kind: "link"; href: string } | { kind: "file"; text: string } {
  if (c.link && o.secret === "env") return { kind: "link", href: c.link(o) };
  // Codex's command only takes a variable: with the token itself it is the file.
  if (c.command && !(c.id === "codex" && o.secret === "inline")) return { kind: "command", text: c.command(o) };
  return { kind: "file", text: c.file(o).code };
}

/** Kild's name in a client's config: letters, digits, - and _ are safe in every format here. */
export const safeName = (s: string) => s.trim().replace(/[^A-Za-z0-9_-]+/g, "-").replace(/^-+|-+$/g, "") || "kild";
export const safeEnvVar = (s: string) => (/^[A-Za-z_][A-Za-z0-9_]*$/.test(s) ? s : "KILD_MCP_TOKEN");

/** The visitor's system. Phones get macOS's or Linux's: nobody runs an agent there, but the page still reads right. */
export function systemGuess(nav: { userAgent?: string; platform?: string } = navigator): System {
  const s = `${nav.platform ?? ""} ${nav.userAgent ?? ""}`.toLowerCase();
  return /mac|iphone|ipad/.test(s) ? "mac" : /win/.test(s) ? "powershell" : "linux";
}

// ---------------------------------------------------------------- the address

/** The address agents get: this page's, unless it was opened over plain http and Kild has an https address (server.public_url). */
export function endpointOrigin(here: string, publicUrl: string | undefined): string {
  return here.startsWith("http:") && publicUrl?.startsWith("https:") && URL.canParse(publicUrl) ? publicUrl.replace(/\/+$/, "") : here;
}

/** loopback: this computer only. private: this network only. Everything else may be public; nothing here can tell. */
export function reach(origin: string): "loopback" | "private" | "unknown" {
  let h = "";
  try {
    h = new URL(origin).hostname.toLowerCase().replace(/^\[|\]$/g, "").replace(/\.$/, "");
  } catch {
    return "unknown";
  }
  if (h === "localhost" || h.endsWith(".localhost") || h === "::1" || /^127\./.test(h)) return "loopback";
  if (/^(10\.|192\.168\.|169\.254\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.)/.test(h) || /^(f[cd]|fe[89ab])[0-9a-f]*:/.test(h)) return "private";
  if (/\.(local|lan|internal|home\.arpa|test)$/.test(h) || !/[.:]/.test(h)) return "private";
  return "unknown";
}

// ---------------------------------------------------------------- the token

export const ACCESS: { value: Access; label: string; hint: string; scopes?: string[] }[] = [
  { value: "read", label: "Read only", scopes: ["read"], hint: "Sees projects, services, logs, metrics and variables you may see. Changes nothing." },
  { value: "stage", label: "Prepare changes", scopes: ["read", "stage"], hint: "Reads, and puts changes in your draft. Nothing goes live until you apply it in Kild." },
  { value: "all", label: "Everything", hint: "Deploys, applies and deletes wherever you may, without asking you in Kild." },
];

/** What a token for this client is called: how its row finds it again to say when it was last used. Revoking asks for it, so a keyboard must have every sign in it. */
export const tokenName = (c: Client, project?: string) => [c.label, project].filter(Boolean).join(" for ").slice(0, 200);
export const isTokenOf = (c: Client, name: string) => name === c.label || name.startsWith(`${c.label} for `);
