package config

import "time"

// The API tokens screen and federation trust rules (web/src/tokens, OXU-643).
// The server's own limits (lifetimes, grace, federation TTLs) are tokens.*
// settings in core/tokens and reach the form through GET /v1/token-options.
// After changing this file run `bun run gen:settings` in web/.

var (
	UITokensExpiryWarnDays = NewInt("ui.tokens.expiry_warn_days", 7, ui(Desc("Token expiry warning", "Tokens that expire within this many days show their countdown in the warning colour; under a day it turns red."), Range(1, 90), UnitOf("days"))...)
	UITokensCopiedMs       = NewDuration("ui.tokens.copied_ms", 1800*time.Millisecond, ui(Desc("“Copied” confirmation", "How long a new token's Copy button shows the check after copying."), Range(500, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UITokensListStagger    = NewDuration("ui.tokens.list_stagger", 24*time.Millisecond, ui(Desc("Token list reveal", "Delay between rows as the token list and trust rules appear. 0 shows them at once."), Range(0, 120), StepOf(2), UnitOf("ms"), IsAdvanced())...)
	UITokensShowFederated  = NewBool("ui.tokens.show_federated", false, ui(Desc("Show federated tokens", "List the short-lived tokens CI got through trust rules with your other tokens. They always show under the Federated filter."))...)
	UITokensExpiryPresets  = NewString("ui.tokens.expiry_presets", "7d, 30d, 90d, 1y", ui(Desc("Token expiry presets", "Lifetimes offered when creating a token, separated by commas (m, h, d, w, y). Presets longer than the token type's maximum show disabled."))...)
	UITokensDefaultExpiry  = NewString("ui.tokens.default_expiry", "30d", ui(Desc("Default token expiry", "The lifetime picked when the create dialog opens; capped at the type's maximum."))...)
	UITokensGracePresets   = NewString("ui.tokens.grace_presets", "0, 15m, 1h, 24h, 7d", ui(Desc("Rotation grace presets", "How long the old secret may keep working after a rotation, offered as choices (0 revokes it at once). Longer than the server's maximum shows disabled."))...)
	UITokensTTLPresets     = NewString("ui.tokens.ttl_presets", "5m, 15m, 30m, 1h", ui(Desc("Federated token lifetimes", "Lifetimes offered for tokens a trust rule issues to CI. The server's default is always offered too."))...)
	UITokensTick           = NewDuration("ui.tokens.tick", 30*time.Second, ui(Desc("Countdown refresh", "How often expiry countdowns and “last used” times refresh."), Range(1000, 300000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UITokensCLIPoll        = NewDuration("ui.tokens.cli_poll", 2*time.Second, ui(Desc("CLI sign-in refresh", "After you approve `kild link` in the browser, how often the page checks whether your terminal picked up the token."), Range(500, 30000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UITokensCLILifetimes   = NewString("ui.tokens.cli_lifetimes", "1d, 7d, 30d, 90d", ui(Desc("CLI sign-in lifetimes", "Shorter lifetimes offered when you approve `kild link`, separated by commas (m, h, d, w, y). The lifetime the CLI asked for is always offered, capped at auth.token.max_lifetime."))...)
	UISSHKeyLabelMax       = NewInt("ui.ssh.key_label_max", 100, ui(Desc("SSH key label length", "The longest label /ssh/authorize lets you save with a key (the comment at the end of its authorized_keys line)."), Range(1, 1000), IsAdvanced())...)
	UITokensMCPClient      = NewEnum("ui.tokens.mcp_client", "claude-code", []string{"claude-code", "codex", "cursor", "vscode", "gemini", "claude-desktop", "opencode", "windsurf", "zed", "cline", "junie", "warp", "goose", "other"}, ui(Desc("Agent shown first", "The agent that is open on Connect an AI agent until you pick another one in this browser."))...)
	UITokensMCPName        = NewString("ui.tokens.mcp_name", "kild", ui(Desc("MCP server name", "The name Connect an AI agent gives Kild in the agent's configuration (use one per instance if you connect several)."), IsAdvanced())...)
	UITokensMCPEnvVar      = NewString("ui.tokens.mcp_env_var", "KILD_MCP_TOKEN", ui(Desc("Token variable", "The environment variable Connect an AI agent keeps the token in, so that commands and files only name it. Not KILD_TOKEN: the kild CLI reads that one and would act with the agent's token."), IsAdvanced())...)
	UITokensMCPSecret      = NewEnum("ui.tokens.mcp_secret", "ask", []string{"ask", "env", "inline"}, ui(Desc("How agents get the token", "What Connect an AI agent offers first. ask: the command asks for the token, so it is never in the shell's history. env: commands and files name an environment variable. inline: the token is in what you copy. An agent that can't do the chosen one gets the next that works."))...)
	UITokensMCPAccess      = NewEnum("ui.tokens.mcp_access", "stage", []string{"read", "stage", "all"}, ui(Desc("What an agent may do", "The choice Connect an AI agent starts with. read: only look. stage: prepare changes in your draft, which you apply. all: everything you may do."))...)
	UITokensCIInstall      = NewString("ui.tokens.ci_install", `v=$(curl -fsSL https://cdn.lu2000luk.com/kild/stable.txt) && curl -fsSL "https://cdn.lu2000luk.com/kild/v$v/kild_${v}_linux_amd64.tar.gz" | sudo tar -xz -C /usr/local/bin kild`, ui(Desc("CLI install step in workflows", "The shell command the generated GitHub Actions workflow uses to install the kild CLI (GH_TOKEN is set for it)."), IsAdvanced())...)
)
