#!/bin/sh
# shellcheck shell=sh
#
# Kild installer.  curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh
#                  curl -fsSL … | sh -s -- --version 0.2.0 --port 8080
#                  curl -fsSL … | sh -s -- --cli      (only the CLI, for you, no root)
#                  curl -fsSL … | sh -s -- --node --server <address> --token <token>
#                                       (only the agent: this machine joins another Kild)
#                  sh install.sh --help
#
# Installs the single static `kild` binary, a service user, the data directory
# and two services (server + agent): systemd units, or OpenRC, runit or
# SysVinit services where one of those runs the host (--init). It starts them,
# waits for /v1/health and prints the one-time setup link. Reruns are safe: it finishes a half-done run,
# upgrades (snapshot + automatic rollback) or only repairs what is missing.
# Plan: docs/14-dev-release.md (Install, Upgrades), look: docs/22-terminal-ui.md.
#
# ---- Release layout this script expects (GoReleaser; release agent: match it) --
#   <base>/v<version>/kild_<version>_linux_<arch>.tar.gz   holds `kild` at its root
#   <base>/v<version>/SHA256SUMS                           "<sha256>  <file>" lines
#   <base>/v<version>/SHA256SUMS.sigstore.json             cosign sign-blob --bundle (keyless)
#     (older cosign: SHA256SUMS.sig + SHA256SUMS.pem; both forms are verified)
#   arch: amd64 | arm64 | riscv64 (experimental)
#   default <base>: https://cdn.lu2000luk.com/kild (the R2 bucket release.yml publishes to)
#   "latest" there and on any other <base> (mirror, file:// for offline/tests):
#   <base>/<channel>.txt holds the version (e.g. "0.2.0").
#   With --base-url https://github.com/oxums/kild/releases/download (GitHub releases):
#             stable  = the tag github.com/oxums/kild/releases/latest redirects
#                       to (no API call, so no 60/hour rate limit)
#             beta    = newest tag with -beta or -rc     (GitHub API, rate limited)
#             nightly = newest tag with -nightly         (GitHub API, rate limited)
#   --cli fetches the client-only build instead (linux amd64 and arm64, darwin arm64):
#   <base>/v<version>/kild-cli_<version>_<os>_<arch>.tar.gz  (Windows: install.ps1)
#   GoReleaser config: archives.name_template "{{.ProjectName}}_{{.Version}}_{{.Os}}_{{.Arch}}",
#   checksum.name_template "SHA256SUMS", signs: artifacts: checksum,
#   cmd: cosign, args: [sign-blob, --bundle=${artifact}.sigstore.json, ${artifact}, --yes].
#
# ---- Options: every flag has an environment twin; flags win -------------------
#   Run `sh install.sh --help` for the list. Tunables without a flag:
#   KILD_HEALTH_TIMEOUT=60      seconds to wait for /v1/health after (re)start
#                               (a node: for its agent to answer)
#   KILD_JOIN_WAIT=30           seconds a node waits for its connection to the server
#   KILD_NET_TIMEOUT=5          connect timeout (s) for downloads and the probe
#   KILD_INSTALL_MIN_DISK_MB=1024  KILD_INSTALL_REC_DISK_MB=10240  (fail / warn)
#   KILD_INSTALL_MIN_MEM_MB=512    KILD_INSTALL_REC_MEM_MB=2048    (fail / warn)
#   KILD_INSTALL_WARN_PORTS="80 443"  ports the router wants; busy ones get a warning
#   KILD_UNIT_DIR=/etc/systemd/system   KILD_SCRIPT_URL (printed in hints)
#     (the service files; OpenRC and SysVinit: /etc/init.d, runit: /etc/sv or /etc/runit/sv)
#   KILD_RUNIT_SVDIR  the directory runsvdir watches (else $SVDIR, /var/service,
#                     /run/runit/service or /etc/service, the first that exists)
#   KILD_LIB_DIR=/usr/local/lib/kild  the launchers OpenRC, runit and SysVinit run
#   KILD_LOG_DIR=/var/log             their logs (<name>.log; runit: <name>/current)
#   KILD_RESPAWN_DELAY=5              seconds before a service that exited is started
#                                     again (OpenRC, SysVinit; runit waits 1 s)
#   KILD_STOP_WAIT=30                 seconds a service gets to stop before SIGKILL
#                                     (OpenRC, runit, SysVinit; systemd: TimeoutStopSec)
#   KILD_SUBID_COUNT=65536  size of the service user's /etc/subuid + /etc/subgid range
#   KILD_IPTABLES=iptables  KILD_DOCKER_CHAIN=DOCKER-USER  KILD_BRIDGE_MATCH=kild-b+  KILD_MESH_MATCH=kild-m+
#     (the Docker FORWARD fix; the matches must follow net/bridge's namePrefix)
#   KILD_COSIGN_IDENTITY (regexp) KILD_COSIGN_ISSUER  GITHUB_TOKEN (API rate limit)
#   KILD_TAILSCALE_SCRIPT_URL=https://tailscale.com/install.sh  (--with tailscale,
#                                     and --node --via tailscale where it is missing)
#   KILD_TAILSCALE_KEY (a key for one machine, from a command that signs in),
#   KILD_TAILSCALE_UP_TIMEOUT=60      seconds signing in with it may take
#   NO_COLOR, CLICOLOR_FORCE, FORCE_COLOR, KILD_ASCII=1, COLUMNS
#
# ---- Test-only knobs (scripts/test-install.sh; never needed by people) --------
#   KILD_INSTALL_UNAME_S / _UNAME_M   pretend to be another OS / CPU
#   KILD_INSTALL_OS_RELEASE=PATH      read this instead of /etc/os-release
#   KILD_INSTALL_NO_SYSTEMD           1 or 0: pretend systemd is not (or is) running
#   KILD_INSTALL_INIT=<init>          pretend this init system runs the host
#   KILD_INSTALL_WSL / _CONTAINER     1 or 0: pretend to be (or not be) in WSL / a container
#   KILD_INSTALL_CGROUP=v1            pretend cgroup v2 is missing
#   KILD_INSTALL_USERNS_RESTRICT=1    pretend AppArmor blocks unprivileged user namespaces
#   KILD_INSTALL_FAIL_AT=<step>       stop as if killed when <step> starts; steps:
#                                     user dirs snapshot binary units start health
#                                     (--node: dirs binary units start health join)
#   KILD_INSTALL_NO_TTY=1             never prompt, as if there is no terminal
#   KILD_NO_RUN_FIXES=1               (a real option, --no-run-fixes) keeps the
#                                     e2e cases from installing packages on the host
#   KILD_INSTALL_DEMO=1               print fixed sample output (golden test)
#
# ---- Exit codes: 0 ok, 1 failed (message says why), 2 bad usage, 130 interrupted
#
# ---- Sources this design follows (owner rule: research proven methods first) ---
#   rustup-init.sh  github.com/rust-lang/rustup/blob/master/rustup-init.sh
#     need_cmd/ensure helpers, curl-or-wget downloader, uname -m mapping, reading
#     answers from /dev/tty when the script itself arrives on stdin.
#   k3s install.sh  github.com/k3s-io/k3s/blob/master/install.sh (get.k3s.io)
#     $SUDO prefix instead of re-exec (works when piped), INSTALL_* env twins,
#     sha256 of the download checked against the release hash file, "skip
#     download" local-binary path, systemd vs other init detection, uninstall.
#     Its agent mode is the model of --node: the same script and one command from
#     the server (K3S_URL + K3S_TOKEN), a check for the token before anything is
#     installed, a service name of its own, and reruns that only repair. Unlike
#     k3s, which keeps K3S_TOKEN in its service's env file, the token is spent
#     once and never stored: see "node" below.
#   tailscale       github.com/tailscale/tailscale/blob/main/scripts/installer.sh
#     /etc/os-release ID / ID_LIKE / VERSION_ID detection, per-distro package
#     manager commands, sudo/doas detection, and everything wrapped in functions
#     with main called on the last line so a truncated download runs nothing.
#   coolify         github.com/coollabsio/coolify/blob/main/scripts/install.sh
#     disk-space floor before installing, OS allow-list with a clear refusal,
#     reruns upgrade in place.
#   create astro    github.com/withastro/astro/tree/main/packages/create-astro and
#   @clack/prompts  github.com/bombshell-dev/clack (packages/prompts): gutter label
#     per step, ◆/◇ active/answered prompt, ▲ warn, ✔ done, a Unicode set with an
#     ASCII fallback chosen from the locale, a closing "next steps" block.
#   Codex CLI TUI   github.com/openai/codex/tree/main/codex-rs/tui: rounded
#     bordered panel, dim secondary text, colour only for state.
#   no-color.org, bixense.com/clicolors (CLICOLOR_FORCE), clig.dev (no colour or
#     animation when not a TTY; every prompt has a flag).
#   cosign verify-blob --bundle (github.com/sigstore/cosign/blob/main/doc/cosign_verify-blob.md)
#     and GoReleaser signing (goreleaser.com/customization/sign); GitHub docs on
#     REST rate limits (60/h unauthenticated, 403/429) and /releases/latest links.
#   systemd.exec(5) / systemd.resource-control(5): LoadCredential (v247+),
#     ProtectSystem=strict + ReadWritePaths, Delegate=, KillMode=process.
#   Other init systems (D194): see "other init systems" below.
#   Extras (--with): opt-in by flag only, never a prompt, never removed by an
#     uninstall unless named, like k3s' INSTALL_K3S_SKIP_* / INSTALL_K3S_EXEC and
#     Coolify's optional env toggles (both opt-in, safe to rerun). Tailscale
#     comes from its own installer (tailscale.com/install.sh, the method its
#     docs give for Linux), and its operator setting (tailscale.com/docs/reference/
#     troubleshooting/linux/linux-operator-permission: `tailscale set --operator`)
#     lets the service user manage it without root.
#   Offering to run a suggested fix (D149): Ubuntu's command-not-found
#     (COMMAND_NOT_FOUND_INSTALL_PROMPT: shows "sudo apt install X", then
#     "Do you want to install it?") and git's help.autocorrect=prompt: show the
#     exact command, then ask. --yes runs only the safe kind, like k3s installing
#     k3s-selinux unasked (INSTALL_K3S_SKIP_SELINUX_RPM opts out), get.docker.com
#     installing its prerequisites, and apt-get -y, which still refuses the risky
#     cases (held or essential packages); clig.dev: never prompt without a TTY.
#     Each call site names its kind (fixit); nothing is guessed from the text.

set -u

# ---------------------------------------------------------------- constants --
REPO=oxums/kild
# The release workflow (scripts/publish-r2.sh) rewrites the two "kild-release" lines in the copy it
# publishes, so a fork's copy defaults to the download site it sits on.
GITHUB_BASE_URL="https://github.com/$REPO/releases/download"
DEFAULT_BASE_URL=https://cdn.lu2000luk.com/kild # kild-release: base
SCRIPT_URL=${KILD_SCRIPT_URL:-https://cdn.lu2000luk.com/kild/install.sh} # kild-release: script
API_URL=${KILD_API_URL:-https://api.github.com/repos/$REPO/releases}
COSIGN_IDENTITY=${KILD_COSIGN_IDENTITY:-^https://github.com/$REPO/\.github/workflows/release\.ya?ml@refs/tags/v.*\$}
COSIGN_ISSUER=${KILD_COSIGN_ISSUER:-https://token.actions.githubusercontent.com}
HEALTH_TIMEOUT=${KILD_HEALTH_TIMEOUT:-60}
NET_TIMEOUT=${KILD_NET_TIMEOUT:-5}
JOIN_WAIT=${KILD_JOIN_WAIT:-30}
MIN_DISK_MB=${KILD_INSTALL_MIN_DISK_MB:-1024}
REC_DISK_MB=${KILD_INSTALL_REC_DISK_MB:-10240}
MIN_MEM_MB=${KILD_INSTALL_MIN_MEM_MB:-512}
REC_MEM_MB=${KILD_INSTALL_REC_MEM_MB:-2048}
WARN_PORTS=${KILD_INSTALL_WARN_PORTS:-80 443}
IPT=${KILD_IPTABLES:-iptables}
SUBID_COUNT=${KILD_SUBID_COUNT:-65536}
FWD_CHAIN=${KILD_DOCKER_CHAIN:-DOCKER-USER}
FWD_MATCH=${KILD_BRIDGE_MATCH:-kild-b+}
FWD_MESH=${KILD_MESH_MATCH:-kild-m+}
TS_SCRIPT_URL=${KILD_TAILSCALE_SCRIPT_URL:-https://tailscale.com/install.sh}

truthy() { case ${1:-} in 1 | [yY] | [yY][eE][sS] | [tT][rR][uU][eE] | [oO][nN]) return 0 ;; esac; return 1; }
flag_env() { if truthy "${1:-}"; then printf 1; else printf 0; fi; }

# GIVEN: the options of this run, by variable or by flag (parse_args adds those). What
# is not in it stays as the install has it (remember).
GIVEN=' '
for _g in NAME:name PREFIX:prefix USER:user DATA_DIR:data-dir PORT:port MASTER_KEY_FILE:master-key-file INIT:init NO_SYSTEMD:init \
	NO_AGENT:no-agent BASE_URL:base-url CHANNEL:channel VERSION:version BINARY:binary SHA256:sha256 WITH:with \
	DOCKER_FORWARD:docker-forward RESPAWN_DELAY:respawn STOP_WAIT:stop-wait; do
	eval "[ -n \"\${KILD_${_g%%:*}:-}\" ]" && GIVEN="$GIVEN${_g#*:} "
done
given() { case $GIVEN in *" $1 "*) return 0 ;; esac; return 1; }

# Defaults from the environment twins; parse_args overrides them.
VERSION=${KILD_VERSION:-latest}
CHANNEL=${KILD_CHANNEL:-stable}
BASE_URL=${KILD_BASE_URL:-$DEFAULT_BASE_URL}
BINARY=${KILD_BINARY:-}
SHA256=${KILD_SHA256:-}
PREFIX=${KILD_PREFIX:-}
NAME=${KILD_NAME:-kild}
SVC_USER=${KILD_USER:-kild}
DATA_DIR=${KILD_DATA_DIR:-}
PORT=${KILD_PORT:-7680}
MASTER_KEY_FILE=${KILD_MASTER_KEY_FILE:-}
NO_START=$(flag_env "${KILD_NO_START:-}")
NO_AGENT=$(flag_env "${KILD_NO_AGENT:-}")
NO_SYSTEMD=$(flag_env "${KILD_NO_SYSTEMD:-}")
INIT=${KILD_INIT:-auto}
RESPAWN_DELAY=${KILD_RESPAWN_DELAY:-5}
STOP_WAIT=${KILD_STOP_WAIT:-30}
SETPRIV=/usr/bin/setpriv
SV_ACTIVE=''
SV_LINKED=''
DRY=$(flag_env "${KILD_DRY_RUN:-}")
YES=$(flag_env "${KILD_YES:-}")
NO_RUN_FIXES=$(flag_env "${KILD_NO_RUN_FIXES:-}")
FORCE=$(flag_env "${KILD_FORCE:-}")
UNINSTALL=$(flag_env "${KILD_UNINSTALL:-}")
PURGE=$(flag_env "${KILD_PURGE:-}")
REQUIRE_SIG=$(flag_env "${KILD_REQUIRE_SIGNATURE:-}")
WITH=${KILD_WITH:-}
TS_NEXT=''
PRINT_UNIT=
DOCKER_FWD=''
[ -n "${KILD_DOCKER_FORWARD:-}" ] && DOCKER_FWD=$(flag_env "$KILD_DOCKER_FORWARD")
CLI_MODE=$(flag_env "${KILD_CLI:-}")
SYSTEM=$(flag_env "${KILD_SYSTEM:-}")
INSTALL_DIR=${KILD_INSTALL_DIR:-}
MIN_CLI_DISK_MB=${KILD_INSTALL_MIN_CLI_DISK_MB:-100}
NODE=$(flag_env "${KILD_NODE:-}")
JOIN_SERVERS=${KILD_JOIN_SERVER:-}
JOIN_VIA=${KILD_JOIN_VIA:-}
JOIN_REPLACE=$(flag_env "${KILD_JOIN_REPLACE:-}")
JOIN_SEPARATE=$(flag_env "${KILD_JOIN_SEPARATE:-}")
JOIN_BUILDS=$(flag_env "${KILD_JOIN_BUILDS:-}")
# A secret: only `kild agent join` gets it (node_join), no other child process.
unset JOIN_TOKEN
JOIN_TOKEN=${KILD_JOIN_TOKEN:-}
unset KILD_JOIN_TOKEN
# A secret too: signs this machine in to the tailnet, once (node_tailnet). No child
# process gets it, and there is no flag for it, since ps would show that.
unset TS_KEY
TS_KEY=${KILD_TAILSCALE_KEY:-}
unset KILD_TAILSCALE_KEY
TS_LOGIN=${KILD_LOGIN_SERVER:-}
TS_UP_TIMEOUT=${KILD_TAILSCALE_UP_TIMEOUT:-60}
TS_STAYS=''
HELP=0
KEPT=''
OTHERS=0 # 1: the service of this name belongs to an install in another folder (remember)

STAGE=
SPIN_PID=
SUDO=
CUR=host

# ---------------------------------------------------------------------- UI ---
ui_init() {
	ESC=$(printf '\033')
	COLOR=0
	# no-color.org + bixense.com/clicolors: NO_COLOR wins, then the force switches, then a TTY.
	if [ -n "${NO_COLOR:-}" ]; then
		COLOR=0
	elif [ "${CLICOLOR_FORCE:-0}" != 0 ] || [ "${FORCE_COLOR:-0}" != 0 ]; then
		COLOR=1
	elif [ -t 1 ] && [ "${TERM:-dumb}" != dumb ]; then
		COLOR=1
	fi
	TTY=0
	if [ -t 1 ] && [ "${TERM:-dumb}" != dumb ]; then TTY=1; fi
	RST='' BOLD='' DIM='' GRN='' YEL='' RED='' ACC='' CHIP=''
	if [ "$COLOR" = 1 ]; then
		RST="${ESC}[0m" BOLD="${ESC}[1m" DIM="${ESC}[2m" GRN="${ESC}[32m" YEL="${ESC}[33m" RED="${ESC}[31m"
		case "${COLORTERM:-}" in
		truecolor | 24bit) ACC="${ESC}[38;2;77;148;245m" CHIP="${ESC}[1;97;48;2;77;148;245m" ;;
		*) case "${TERM:-}" in
			*256color*) ACC="${ESC}[38;5;75m" CHIP="${ESC}[1;97;48;5;75m" ;;
			*) ACC="${ESC}[34m" CHIP="${ESC}[1;97;44m" ;;
			esac ;;
		esac
	fi
	_u_loc=${LC_ALL:-${LC_CTYPE:-${LANG:-}}}
	UNI=0
	case "$_u_loc" in *[Uu][Tt][Ff]-8* | *[Uu][Tt][Ff]8*) UNI=1 ;; esac
	if [ "${TERM:-}" = linux ] || truthy "${KILD_ASCII:-}"; then UNI=0; fi
	if [ "$UNI" = 1 ]; then
		G_OK='✔' G_WARN='▲' G_ERR='✖' G_INFO='●' G_ASK='◆' G_DONE='◇' G_BAR='│'
		S1='◐' S2='◓' S3='◑' S4='◒' B_TL='╭' B_TR='╮' B_BL='╰' B_BR='╯' B_H='─' B_V='│' DOT='·'
	else
		G_OK='+' G_WARN='!' G_ERR='x' G_INFO='*' G_ASK='>' G_DONE='o' G_BAR='|'
		S1='|' S2='/' S3='-' S4="\\" B_TL='+' B_TR='+' B_BL='+' B_BR='+' B_H='-' B_V='|' DOT='-'
	fi
	W=${COLUMNS:-}
	if [ -z "$W" ] && [ "$TTY" = 1 ]; then
		W=$(stty size </dev/tty 2>/dev/null | cut -d' ' -f2)
	fi
	case "$W" in '' | 0 | *[!0-9]*) W=80 ;; esac
	[ "$W" -lt 40 ] && W=40
	[ "$W" -gt 100 ] && W=100
}

# wrap WIDTH: word-wrap stdin. Never splits a word, so a long path or URL stays
# copyable in one piece (it overflows instead).
wrap() {
	awk -v w="$1" '{ n = split($0, a, " "); l = ""
		for (i = 1; i <= n; i++) {
			if (l == "") l = a[i]
			else if (length(l) + 1 + length(a[i]) > w) { print l; l = a[i] }
			else l = l " " a[i]
		}
		print l }'
}

# One step row: right-aligned 6-column gutter label, glyph, text.
_row() {
	printf '%s\n' "$4" | wrap $((W - 9)) | {
		IFS= read -r _r_first
		printf '%s%6s%s %s%s%s %s\n' "$DIM" "$1" "$RST" "$2" "$3" "$RST" "$_r_first"
		while IFS= read -r _r_l; do printf '         %s\n' "$_r_l"; done
	}
}
ok() { _row "$1" "$GRN" "$G_OK" "$2"; }
warn() { _row "$1" "$YEL" "$G_WARN" "$2"; }
info() { _row "$1" "$DIM" "$G_INFO" "$2"; }
rail() { printf '       %s%s%s\n' "$DIM" "$G_BAR" "$RST"; }
# Indented secondary text, wrapped to the terminal width.
detail() { printf '%s\n' "$1" | wrap $((W - 9)) | while IFS= read -r _d_l; do printf '         %s%s%s\n' "$DIM" "$_d_l" "$RST"; done; }
# A copyable command on its own line, in the accent colour.
cmdl() { printf '           %s%s%s\n' "$ACC" "$1" "$RST"; }
# "why  …" / "fix  …" rows with a hanging indent.
_kv() {
	printf '%s\n' "$2" | wrap $((W - 14)) | {
		IFS= read -r _k_first
		printf '         %s%s%s  %s\n' "$DIM" "$1" "$RST" "$_k_first"
		while IFS= read -r _k_l; do printf '              %s\n' "$_k_l"; done
	}
}

# print_error LABEL ID WHAT WHY FIX [COMMAND...]: the three-part error layout.
print_error() {
	_e_label=$1 _e_id=$2 _e_what=$3 _e_why=$4 _e_fix=$5
	shift 5
	_row "$_e_label" "$RED" "$G_ERR" "$BOLD$_e_what$RST $DIM($_e_id)$RST"
	_kv why "$_e_why"
	_kv fix "$_e_fix"
	for _e_c in "$@"; do printf '              %s%s%s\n' "$ACC" "$_e_c" "$RST"; done
}
# fail …same arguments…: print the error and exit 1.
fail() {
	stop_spinner
	print_error "$@"
	exit 1
}
# usage_error WHAT WHY [COMMAND [FIX]]: a wrong option; exit 2.
usage_error() {
	ui_init
	if [ -n "${3:-}" ]; then
		print_error args bad-usage "$1" "$2" "${4:-Use this instead (every option: sh install.sh --help):}" "$3"
	else
		print_error args bad-usage "$1" "$2" "See every option and its environment variable:" "sh install.sh --help"
	fi
	exit 2
}

stop_spinner() {
	if [ -n "$SPIN_PID" ]; then
		kill "$SPIN_PID" 2>/dev/null
		wait "$SPIN_PID" 2>/dev/null
		SPIN_PID=
		printf '\r%s[K%s[?25h' "$ESC" "$ESC"
	fi
}

# spin LABEL TEXT CMD…: run CMD; on a TTY animate a spinner meanwhile. Returns CMD's status.
spin() {
	_s_label=$1
	# One line only: a wrapped spinner line cannot be redrawn with \r.
	_s_text=$(printf '%s' "$2" | cut -c1-$((W - 9)))
	shift 2
	if [ "$TTY" = 0 ]; then
		"$@"
		return $?
	fi
	"$@" &
	SPIN_PID=$!
	_s_i=0
	printf '%s[?25l' "$ESC"
	while kill -0 "$SPIN_PID" 2>/dev/null; do
		case $((_s_i % 4)) in 0) _s_f=$S1 ;; 1) _s_f=$S2 ;; 2) _s_f=$S3 ;; *) _s_f=$S4 ;; esac
		printf '\r%s%6s%s %s%s%s %s' "$DIM" "$_s_label" "$RST" "$ACC" "$_s_f" "$RST" "$_s_text"
		_s_i=$((_s_i + 1))
		sleep 0.12 2>/dev/null || sleep 1
	done
	wait "$SPIN_PID"
	_s_rc=$?
	SPIN_PID=
	printf '\r%s[K%s[?25h' "$ESC" "$ESC"
	return $_s_rc
}

# panel TITLE <<lines: rounded box. A line starting with ">" is a command/link
# (accent colour, never wrapped). Content is ASCII so ${#} counts columns.
panel() {
	_p_title=$1
	_p_body=$(cat)
	_p_in=$(printf '%s\n' "$_p_body" | awk -v m=$((${#_p_title} + 4)) '{ sub(/^>/, ""); if (length($0) > m) m = length($0) } END { print m }')
	# Grow to a comfortable width when the terminal allows; never cut a line.
	_p_want=$((W - 10 < 56 ? W - 10 : 56))
	[ "$_p_in" -lt "$_p_want" ] && _p_in=$_p_want
	_p_rule=$(printf "%$((_p_in + 4))s" '' | sed "s/ /$B_H/g")
	_p_top=$(printf "%$((_p_in + 4 - ${#_p_title} - 3))s" '' | sed "s/ /$B_H/g")
	printf '  %s%s%s%s %s%s%s %s%s%s%s\n' "$DIM" "$B_TL" "$B_H" "$RST" "$BOLD" "$_p_title" "$RST" "$DIM" "$_p_top" "$B_TR" "$RST"
	printf '\n%s\n' "$_p_body" | while IFS= read -r _p_l; do
		_p_c=''
		case $_p_l in '>'*) _p_l=${_p_l#>} _p_c=$ACC ;; esac
		printf '  %s%s%s  %s%s%s%*s  %s%s%s\n' "$DIM" "$B_V" "$RST" "$_p_c" "$_p_l" "$RST" $((_p_in - ${#_p_l})) '' "$DIM" "$B_V" "$RST"
	done
	printf '  %s%s%s%s%s\n' "$DIM" "$B_BL" "$_p_rule" "$B_BR" "$RST"
}

banner() {
	if [ "$COLOR" = 1 ]; then _b_chip="$CHIP kild $RST"; else _b_chip='[kild]'; fi
	printf '\n %s %s%s%s\n\n' "$_b_chip" "$DIM" "$1" "$RST"
}

# can_prompt: `true`, not `:`: without a terminal the failed redirection of a
# special builtin ends dash and sh on the spot, without a word (POSIX 2.8.1).
can_prompt() {
	[ "$YES" != 1 ] && ! truthy "${KILD_INSTALL_NO_TTY:-}" && { true </dev/tty; } 2>/dev/null
}

# confirm LABEL QUESTION DEFAULT(y|n): asks on /dev/tty; without a terminal (or
# with --yes) returns the default. The answered prompt is redrawn as ◇.
confirm() {
	if ! can_prompt; then
		[ "$YES" = 1 ] && return 0
		[ "$3" = y ]
		return
	fi
	_c_hint='(Y/n)'
	[ "$3" = n ] && _c_hint='(y/N)'
	printf '%6s %s%s%s %s %s%s%s ' "" "$ACC" "$G_ASK" "$RST" "$2" "$DIM" "$_c_hint" "$RST"
	IFS= read -r _c_ans </dev/tty || _c_ans=
	case $_c_ans in '') _c_yes=$3 ;; [yY]*) _c_yes=y ;; *) _c_yes=n ;; esac
	[ "$TTY" = 1 ] && printf '%s[1A\r%s[K' "$ESC" "$ESC"
	_c_word=no
	[ "$_c_yes" = y ] && _c_word=yes
	answered "$1" "$2" "$_c_word"
	[ "$_c_yes" = y ]
}
# answered LABEL QUESTION ANSWER: the ◇ row an answered prompt leaves behind.
answered() { printf '%s%6s%s %s%s%s %s %s%s%s\n' "$DIM" "$1" "$RST" "$DIM" "$G_DONE" "$RST" "$2" "$DIM" "$3" "$RST"; }

# ask_typed LABEL PROMPT EXPECTED: the person must type EXPECTED exactly.
ask_typed() {
	printf '%6s %s%s%s %s\n' "" "$ACC" "$G_ASK" "$RST" "$2"
	printf '%6s %s%s%s ' "" "$DIM" "$G_BAR" "$RST"
	IFS= read -r _t_ans </dev/tty || _t_ans=
	[ "$_t_ans" = "$3" ]
}

# fixit LABEL KIND CMD…: offer to run the fix command(s) just printed, in order,
# stopping at the first failure. Returns 0 only when every one ran and exited 0.
# KIND, chosen at each call site (never guessed from the text):
#   safe   asked (default yes); --yes runs it unasked (a missing package)
#   ask    asked (default yes); never run by --yes (changes system policy, disk)
#   risky  asked (default no); never run by --yes (stops someone else's service)
#   live   like ask, but runs on the terminal (it prints a login link and waits)
# Never offered: in a dry run, with --no-run-fixes, or without a terminal unless
# --yes and safe. A command's "sudo" means $SUDO: nothing as root, doas where
# that is in use.
fixit() {
	_f_label=$1 _f_kind=$2
	shift 2
	{ [ "$DRY" = 1 ] || [ "$NO_RUN_FIXES" = 1 ] || [ $# = 0 ]; } && return 1
	if can_prompt; then
		_f_def=y
		[ "$_f_kind" = risky ] && _f_def=n
		_f_q='Run it now?'
		[ $# -gt 1 ] && _f_q='Run them now, in order?'
		confirm "$_f_label" "$_f_q" "$_f_def" || return 1
	elif [ "$YES" = 1 ] && [ "$_f_kind" = safe ]; then
		info "$_f_label" "Running the fix (--yes; --no-run-fixes only prints it)"
	else
		return 1
	fi
	# sudo asks for a password on the terminal, which a spinner would draw over.
	if [ "$SUDO" = sudo ] && ! sudo -n true 2>/dev/null; then
		can_prompt && sudo -v </dev/tty
	fi
	for _f_c in "$@"; do
		: >"$STAGE/fix.log"
		if [ "$_f_kind" = live ]; then
			info "$_f_label" "Running it; follow what it prints"
			fix_sh "$_f_c" </dev/tty
		else
			spin "$_f_label" "Running: $_f_c" fix_log "$_f_c"
		fi
		_f_rc=$?
		if [ "$_f_rc" != 0 ]; then
			warn "$_f_label" "The fix failed (exit $_f_rc)$(tail -n 1 "$STAGE/fix.log" 2>/dev/null | sed 's/^/: /' | cut -c1-200)"
			tail -n 6 "$STAGE/fix.log" 2>/dev/null | sed '$d' | while IFS= read -r _f_l; do detail "$_f_l"; done
			detail "Fix what it says, then run it yourself:"
			cmdl "$_f_c"
			return 1
		fi
	done
	ok "$_f_label" "Done (exit 0)"
}
# fix_sh CMD: run one suggested command line with sudo bound to $SUDO
# ("command" skips this function, so sudo here is the real one).
fix_sh() { sh -c "sudo() { command $SUDO \"\$@\"; }; $1"; }
fix_log() { fix_sh "$1" >"$STAGE/fix.log" 2>&1 </dev/null; }

# pkg_fix LABEL CMD…: offer to install the packages for the missing CMDs
# (safe kind), then check again. 0 when every CMD is there afterwards.
pkg_fix() {
	_pf_label=$1
	shift
	[ -n "$PKG" ] || return 1 # no known package manager: the hint is prose
	fixit "$_pf_label" safe "$(pkg_cmd "$@")" || return 1
	_pf_miss=''
	for _pf_c in "$@"; do have "$_pf_c" || _pf_miss="$_pf_miss $_pf_c"; done
	if [ -n "$_pf_miss" ]; then
		warn "$_pf_label" "Still missing after the install:$_pf_miss"
		return 1
	fi
	ok "$_pf_label" "Installed: $*"
}

# ---------------------------------------------------------------- helpers ----
have() { command -v "$1" >/dev/null 2>&1; }

# run CMD…: a privileged change. Printed, not run, with --dry-run.
run() {
	if [ "$DRY" = 1 ]; then
		printf '%s%6s%s %s%s would run%s %s\n' "$DIM" "$CUR" "$RST" "$DIM" "$G_INFO" "$RST" "$*"
		return 0
	fi
	$SUDO "$@"
}
# put DEST MODE [OWNER] <content: write a file atomically (temp + mv in DEST's dir).
put() {
	cat >"$STAGE/put"
	if [ "$DRY" = 1 ]; then
		printf '%s%6s%s %s%s would write%s %s (mode %s)\n' "$DIM" "$CUR" "$RST" "$DIM" "$G_INFO" "$RST" "$1" "$2"
		return 0
	fi
	$SUDO cp "$STAGE/put" "$1.kild-tmp" && $SUDO chmod "$2" "$1.kild-tmp" &&
		$SUDO chown "${3:-0:0}" "$1.kild-tmp" && $SUDO mv -f "$1.kild-tmp" "$1"
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	else
		shasum -a 256 "$1" | awk '{print $1}'
	fi
}

# version_of BINARY: "kild 0.2.0+abc (date)" -> 0.2.0
version_of() { "$1" version 2>/dev/null | awk 'NR==1{print $2}' | sed 's/+.*//'; }

human_mb() { if [ "$1" -ge 10240 ]; then printf '%s GB' $(($1 / 1024)); else printf '%s MB' "$1"; fi; }

# The flags someone must repeat to address this same install (hints, panel).
# For a node also those of its join, with a stand-in for the token.
same_flags() {
	if [ "$CLI_MODE" = 1 ]; then
		printf ' --cli'
		[ "$SYSTEM" = 1 ] && printf ' --system'
		[ -n "$INSTALL_DIR" ] && printf ' --install-dir %s' "$INSTALL_DIR"
		return 0
	fi
	_sf=''
	[ "$NODE" = 1 ] && _sf=' --node'
	if [ "$NODE" = 1 ] && [ "$UNINSTALL" = 0 ]; then
		[ -n "$JOIN_VIA" ] && _sf="$_sf --via $JOIN_VIA"
		[ -n "$JOIN_SERVERS" ] && _sf="$_sf --server $JOIN_SERVERS"
		[ -n "$TS_LOGIN" ] && _sf="$_sf --login-server $TS_LOGIN"
		[ -n "$JOIN_TOKEN" ] && _sf="$_sf --token <token>"
		[ "$JOIN_REPLACE" = 1 ] && _sf="$_sf --replace"
		[ "$JOIN_SEPARATE" = 1 ] && _sf="$_sf --separate"
		[ "$JOIN_BUILDS" = 1 ] && _sf="$_sf --only-builds"
	fi
	_sf=$_sf$(name_flags)
	[ "$NODE" = 0 ] && [ "$DATA_DIR" != "$PREFIX/var/lib/$NAME" ] && _sf="$_sf --data-dir $DATA_DIR"
	printf '%s' "$_sf"
}
# again_flags [OPTION]: same_flags and what else this run was given, but not OPTION:
# for a hint that runs it again before anything is installed.
again_flags() {
	same_flags
	for _af in version:VERSION channel:CHANNEL base-url:BASE_URL binary:BINARY sha256:SHA256 port:PORT user:SVC_USER master-key-file:MASTER_KEY_FILE init:INIT with:WITH; do
		if given "${_af%%:*}" && [ "${_af%%:*}" != "${1:-}" ]; then eval "printf ' --%s %s' \"${_af%%:*}\" \"\$${_af#*:}\""; fi
	done
	given no-agent && if [ "$NO_AGENT" = 1 ]; then printf ' --no-agent'; else printf ' --agent'; fi
	[ "$NO_START" = 1 ] && printf ' --no-start'
	return 0
}
name_flags() {
	[ "$NAME" != kild ] && printf ' --name %s' "$NAME"
	[ -n "$PREFIX" ] && printf ' --prefix %s' "$PREFIX"
	return 0
}

# ------------------------------------------------------------------ args -----
print_help() {
	cat <<EOF
Install, upgrade or remove Kild on a Linux host.

Usage: curl -fsSL $SCRIPT_URL | sh -s -- [options]
       sh install.sh [options]

Options (environment twin in brackets; flags win). On a machine that has Kild,
a rerun keeps what you leave out: name, folders, port, user, key file, agent,
init system, channel and download base stay as they are.
  --version VER       kild version to install, or "latest"   [KILD_VERSION, latest]
  --channel CH        stable, beta or nightly for "latest"     [KILD_CHANNEL, stable]
  --base-url URL      release download base; file:// works     [KILD_BASE_URL]
                      default $DEFAULT_BASE_URL
  --binary PATH       install this kild binary or release .tar.gz instead of
                      downloading (offline); verified when a SHA256SUMS sits
                      next to it or --sha256 is given           [KILD_BINARY]
  --sha256 HEX        expected sha256 of --binary              [KILD_SHA256]
  --prefix DIR        root for every installed path (bin, etc, data) [KILD_PREFIX]
  --name NAME         unit/service name                        [KILD_NAME, kild]
  --user NAME         service user (created if missing)        [KILD_USER, kild]
  --data-dir DIR      data directory                           [KILD_DATA_DIR, /var/lib/<name>]
  --port PORT         dashboard and API port                   [KILD_PORT, 7680]
  --master-key-file F master key outside the data dir, passed with systemd
                      LoadCredential when the file exists      [KILD_MASTER_KEY_FILE, /etc/<name>/master.key]
  --no-start          install and enable, do not start         [KILD_NO_START]
  --no-agent          skip the agent service                   [KILD_NO_AGENT]
  --agent             add it to an install made with --no-agent [KILD_NO_AGENT=0]
  --init SYSTEM       the init system that runs the services: auto (detect),
                      systemd, openrc, runit, sysvinit, or none: binary and
                      data dir only, for a container or another init system
                                                               [KILD_INIT, auto]
  --no-systemd        same as --init none                      [KILD_NO_SYSTEMD]
  --docker-forward    on a Docker host whose FORWARD policy is DROP, let Kild's
                      bridges through (DOCKER-USER rules, kept by a unit) [KILD_DOCKER_FORWARD=1]
  --no-docker-forward never add them (asked otherwise; --yes adds) [KILD_DOCKER_FORWARD=0]
  --with LIST         also set up these extras (comma-separated; never asked):
                      tailscale  install Tailscale with its official script and
                                 make the service user its operator, so n/ts and
                                 e/ts can use it; with --uninstall: remove it too
                                                               [KILD_WITH]
  --require-signature fail when the cosign signature cannot be checked [KILD_REQUIRE_SIGNATURE]
  --dry-run           print every action, change nothing       [KILD_DRY_RUN]
  -y, --yes           never ask; take the safe default (also runs the safe
                      suggested fixes, e.g. installing a missing package) [KILD_YES]
  --no-run-fixes      only print suggested fix commands; never offer or run
                      them (otherwise a terminal is asked "Run it now?") [KILD_NO_RUN_FIXES]
  --force             reinstall even if this version is there  [KILD_FORCE]
  --uninstall         remove units and binary, keep data       [KILD_UNINSTALL]
  --purge             with --uninstall: also delete the data   [KILD_PURGE]
  --print-unit KIND   print a service file and exit: server, agent, update (for
                      --init, default systemd), docker-forward, update-path
                      (systemd), server-run, agent-run, update-run (the launchers
                      of the other init systems), server-log, agent-log,
                      update-log (runit's log services)
  -h, --help          this help

A node: a Linux machine that runs work for another Kild. It gets the agent
and no server. Copy the whole command from that Kild: Settings, Nodes, Add a
node (or: kild nodes add). Rerun it to finish or repair; a node that joined
needs only --node to be repaired or upgraded:
  --node              join another Kild; no server here        [KILD_NODE]
  --server ADDRESS    where that Kild takes nodes in: a host or host:port this
                      machine reaches directly (tcp), its address on the
                      tailnet (tailscale), or its dashboard's address, such as
                      https://kild.example.com (http); repeat it, or separate
                      with commas                              [KILD_JOIN_SERVER]
  --via tcp|http|tailscale
                      how this machine connects, now and later: tcp is faster,
                      http is slower and works without an open port, tailscale
                      is tcp over the tailnet both machines are on; without it
                      the first --server says it                 [KILD_JOIN_VIA]
                      A machine that is on no tailnet is brought onto it: this
                      asks before it installs Tailscale and signs in, or does
                      it with --yes and the key of the command [KILD_TAILSCALE_KEY]
  --login-server URL  with tailscale: who runs the tailnet, when that is not
                      Tailscale (Headscale)                  [KILD_LOGIN_SERVER]
  --token TOKEN       the join token; it works once            [KILD_JOIN_TOKEN]
  --replace           take the place of the node this machine was, or of the
                      one the command was made for             [KILD_JOIN_REPLACE]
  --separate          a node of its own, although this machine was copied from
                      one that joined                          [KILD_JOIN_SEPARATE]
  --only-builds       it will only build images, so containerd and gVisor are
                      not asked for                              [KILD_JOIN_BUILDS]
  (not with --node, a node has no server: --port, --user, --data-dir,
   --master-key-file, --no-agent, --with, --cli, --system, --install-dir)

Only the kild CLI (Linux or macOS; Windows: install.ps1), to manage instances
that run elsewhere. No root, no services:
  --cli               install the client-only kild for this user  [KILD_CLI]
                      in ~/.local/bin; with --uninstall: remove it
  --system            with --cli: in /usr/local/bin for every user (needs root) [KILD_SYSTEM]
  --install-dir DIR   with --cli: install here instead           [KILD_INSTALL_DIR]
  (--version, --channel, --base-url, --binary, --sha256, --require-signature,
   --dry-run, --force and --yes work with --cli too)

Tunables, test knobs and the release layout are documented at the top of the script.
EOF
}

parse_args() {
	_a_srv='' # the --server flags so far: they win over KILD_JOIN_SERVER
	while [ $# -gt 0 ]; do
		_a_opt=$1 _a_val='' _a_has=0
		case $_a_opt in --*=*) _a_val=${_a_opt#*=} _a_opt=${_a_opt%%=*} _a_has=1 ;; esac
		case $_a_opt in
		--version | --channel | --base-url | --binary | --sha256 | --prefix | --name | --user | --data-dir | --port | --print-unit | --master-key-file | --with | --install-dir | --init | --server | --via | --login-server | --token)
			if [ "$_a_has" = 0 ]; then
				[ $# -ge 2 ] || usage_error "$_a_opt needs a value" "It was the last word on the command line."
				_a_val=$2
				shift
			fi
			[ -n "$_a_val" ] && GIVEN="$GIVEN${_a_opt#--} " # an empty one says nothing
			case $_a_opt in
			--version) VERSION=$_a_val ;;
			--channel) CHANNEL=$_a_val ;;
			--base-url) BASE_URL=$_a_val ;;
			--binary) BINARY=$_a_val ;;
			--sha256) SHA256=$_a_val ;;
			--prefix) PREFIX=$_a_val ;;
			--name) NAME=$_a_val ;;
			--user) SVC_USER=$_a_val ;;
			--data-dir) DATA_DIR=$_a_val ;;
			--port) PORT=$_a_val ;;
			--print-unit) PRINT_UNIT=$_a_val ;;
			--master-key-file) MASTER_KEY_FILE=$_a_val ;;
			--with) WITH=${WITH:+$WITH,}$_a_val ;;
			--install-dir) INSTALL_DIR=$_a_val ;;
			--init) INIT=$_a_val ;;
			--server) JOIN_SERVERS=${_a_srv:+$_a_srv,}$_a_val _a_srv=${_a_srv:+$_a_srv,}$_a_val ;;
			--via) JOIN_VIA=$_a_val ;;
			--login-server) TS_LOGIN=$_a_val ;;
			--token) JOIN_TOKEN=$_a_val ;;
			esac
			;;
		--no-start) NO_START=1 ;;
		--no-agent) NO_AGENT=1 GIVEN="${GIVEN}no-agent " ;;
		--agent) NO_AGENT=0 GIVEN="${GIVEN}no-agent " ;;
		--no-systemd) NO_SYSTEMD=1 INIT=none GIVEN="${GIVEN}init " ;;
		--docker-forward) DOCKER_FWD=1 GIVEN="${GIVEN}docker-forward " ;;
		--no-docker-forward) DOCKER_FWD=0 GIVEN="${GIVEN}docker-forward " ;;
		--require-signature) REQUIRE_SIG=1 ;;
		--dry-run) DRY=1 ;;
		-y | --yes) YES=1 ;;
		--no-run-fixes) NO_RUN_FIXES=1 ;;
		--force) FORCE=1 ;;
		--uninstall) UNINSTALL=1 ;;
		--purge) PURGE=1 ;;
		--cli) CLI_MODE=1 ;;
		--system) SYSTEM=1 ;;
		--node) NODE=1 ;;
		--replace) JOIN_REPLACE=1 ;;
		--separate) JOIN_SEPARATE=1 ;;
		--only-builds) JOIN_BUILDS=1 ;;
		-h | --help) HELP=1 ;;
		kjn1_*) usage_error "A join token without --token" "The installer takes the token as the value of --token." "sh install.sh --node --server <address> --token <token>" ;;
		*) usage_error "Unknown option: $_a_opt" "The installer does not know this flag." ;;
		esac
		shift
	done

	case $CHANNEL in stable | beta | nightly) ;; *) usage_error "Unknown channel: $CHANNEL" "Channels are stable, beta and nightly." ;; esac
	case $SUBID_COUNT in '' | 0 | *[!0-9]*) usage_error "KILD_SUBID_COUNT must be a positive number: $SUBID_COUNT" "It is how many subordinate UIDs/GIDs the service user gets (rootless builds need 65536)." ;; esac
	case $PORT in '' | *[!0-9]*) usage_error "Port must be a number: $PORT" "--port takes a TCP port between 1 and 65535." ;; esac
	{ [ "$PORT" -ge 1 ] && [ "$PORT" -le 65535 ]; } || usage_error "Port out of range: $PORT" "--port takes a TCP port between 1 and 65535."
	case $NAME in '' | *[!A-Za-z0-9_.@-]*) usage_error "Bad --name: $NAME" "A unit name may use letters, digits and _ . @ - only." ;; esac
	case $SVC_USER in '' | -* | *[!a-z0-9_-]*) usage_error "Bad --user: $SVC_USER" "A user name may use lowercase letters, digits, _ and - and cannot start with -." ;; esac
	case $VERSION in v[0-9]*) VERSION=${VERSION#v} ;; esac
	case $SHA256 in '' | ????????????????????????????????????????????????????????????????) ;; *) usage_error "--sha256 must be 64 hex characters" "It is the sha256 of the file given with --binary." ;; esac
	[ "$NODE" = 1 ] && node_args
	[ "$PURGE" = 1 ] && [ "$UNINSTALL" = 0 ] && usage_error "--purge only works with --uninstall" "Purge deletes the data of an install you are removing." "sh install.sh --uninstall --purge"
	[ "$CLI_MODE" = 0 ] && { [ "$SYSTEM" = 1 ] || [ -n "$INSTALL_DIR" ]; } && usage_error "--system and --install-dir only work with --cli" "They choose where the CLI-only install puts kild." "sh install.sh --cli --system"
	[ "$CLI_MODE" = 1 ] && [ "$PURGE" = 1 ] && usage_error "--purge does not apply to --cli" "The CLI-only install keeps no data; your linked instances stay in ~/.config/kild." "sh install.sh --cli --uninstall"
	case $INSTALL_DIR in '' | /*) ;; *) usage_error "Path must be absolute: $INSTALL_DIR" "--install-dir needs a path starting with /." ;; esac
	WITH=$(printf '%s' "$WITH" | tr '[:upper:]' '[:lower:]' | tr ' ' ',' | tr -s ',' | sed 's/^,//; s/,$//')
	for _a_w in $(printf '%s' "$WITH" | tr ',' ' '); do
		case $_a_w in tailscale) ;; *) usage_error "Unknown extra: $_a_w" "--with takes a comma-separated list of extras; the only one so far is tailscale." ;; esac
	done
	[ "$NODE" = 0 ] && [ "$UNINSTALL" = 0 ] && [ -n "$JOIN_SERVERS$JOIN_VIA$JOIN_TOKEN$TS_LOGIN" ] && usage_error "--server, --via, --login-server and --token only work with --node" "They say which Kild this machine joins; without --node this script installs a server of its own." "sh install.sh --node --server <address> --token <token>"
	[ "$NODE" = 0 ] && [ "$JOIN_REPLACE$JOIN_SEPARATE$JOIN_BUILDS" != 000 ] && usage_error "--replace, --separate and --only-builds only work with --node" "They say how this machine joins another Kild." "sh install.sh --node --server <address> --token <token> --replace"
	case $PRINT_UNIT in '' | server | agent | docker-forward | update | update-path | server-run | agent-run | update-run | server-log | agent-log | update-log) ;; *) usage_error "Unknown unit: $PRINT_UNIT" "--print-unit takes server, agent, update, docker-forward, update-path, server-run, agent-run, update-run, server-log, agent-log or update-log." ;; esac
	case $INIT in sysv) INIT=sysvinit ;; esac
	case $INIT in auto | systemd | openrc | runit | sysvinit | none) ;; *) usage_error "Unknown init system: $INIT" "--init takes auto, systemd, openrc, runit, sysvinit or none." "sh install.sh --init auto" ;; esac
	case $RESPAWN_DELAY in '' | *[!0-9]*) usage_error "KILD_RESPAWN_DELAY must be a number of seconds: $RESPAWN_DELAY" "It is how long OpenRC and SysVinit wait before starting a service that exited." ;; esac
	case $STOP_WAIT in '' | *[!0-9]*) usage_error "KILD_STOP_WAIT must be a number of seconds: $STOP_WAIT" "It is how long OpenRC, runit and SysVinit let a service stop before they kill it." ;; esac
	# --init none and --no-systemd are one thing; a named init system wins over KILD_NO_SYSTEMD.
	case $INIT in none) NO_SYSTEMD=1 ;; auto) [ "$NO_SYSTEMD" = 1 ] && INIT=none ;; *) NO_SYSTEMD=0 ;; esac
	for _a_p in "$PREFIX" "$DATA_DIR" "$MASTER_KEY_FILE"; do
		case $_a_p in '' | /*) ;; *) usage_error "Path must be absolute: $_a_p" "--prefix, --data-dir and --master-key-file need a path starting with /." ;; esac
	done
	[ -n "$BINARY" ] && case $BINARY in /*) ;; *) BINARY="$(pwd)/$BINARY" ;; esac
	BASE_URL=${BASE_URL%/}
	set_paths
}

# set_paths: every path that follows from the options; again after remember filled them in.
set_paths() {
	PREFIX=${PREFIX%/}
	BIN_DIR=$PREFIX/usr/local/bin
	BIN=$BIN_DIR/kild
	ETC_DIR=$PREFIX/etc/$NAME
	[ -z "$DATA_DIR" ] && DATA_DIR=$PREFIX/var/lib/$NAME
	DATA_DIR=${DATA_DIR%/}
	[ -z "$MASTER_KEY_FILE" ] && MASTER_KEY_FILE=$ETC_DIR/master.key
	UNIT_DIR=${KILD_UNIT_DIR:-/etc/systemd/system}
	LIB_DIR=${KILD_LIB_DIR:-$PREFIX/usr/local/lib/kild}
	LOG_DIR=${KILD_LOG_DIR:-$PREFIX/var/log}
	STATE=$DATA_DIR/.install-state
	AGENT=$NAME-agent
	AGENT_DIR=$PREFIX/var/lib/$NAME-agent
	FWD=$NAME-docker-forward
	UPD=$NAME-update
	# The install marker: kild reads it to run in instance mode (cmd/kild/cli_mode.go).
	MARKER_DIR=$PREFIX/etc/kild/instances
	MARKER=$MARKER_DIR/$NAME.json
	MAIN=$NAME # the service whose health and log count
	[ "$NODE" = 1 ] && node_paths
	return 0
}

# node_args: what --node takes and what it does not. It runs before anything is
# installed, so a command that was copied badly costs nothing.
node_args() {
	_na=''
	given port && _na="$_na, --port"
	[ "$SVC_USER" != kild ] && _na="$_na, --user"
	[ -n "$DATA_DIR" ] && _na="$_na, --data-dir"
	[ -n "$MASTER_KEY_FILE" ] && _na="$_na, --master-key-file"
	[ "$NO_AGENT" = 1 ] && _na="$_na, --no-agent"
	[ -n "$WITH" ] && _na="$_na, --with"
	[ "$CLI_MODE" = 1 ] && _na="$_na, --cli"
	[ "$SYSTEM" = 1 ] && _na="$_na, --system"
	[ -n "$INSTALL_DIR" ] && _na="$_na, --install-dir"
	_na_cmd="sh install.sh --node --server <address> --token <token>"
	[ -n "$_na" ] && usage_error "--node does not go with ${_na#, }" "A node runs Kild's agent and no server: no dashboard, port, database or service user. Each of these is set by its flag or by its KILD_* variable." "$_na_cmd" "Leave them out (and unset the variables):"
	case $PRINT_UNIT in '' | agent | agent-run | agent-log | docker-forward) ;; *) usage_error "A node has no $PRINT_UNIT service" "It runs only the agent." "sh install.sh --node --print-unit agent" ;; esac
	[ "$UNINSTALL" = 1 ] && return 0

	case $JOIN_WAIT in '' | *[!0-9]*) usage_error "KILD_JOIN_WAIT must be a number of seconds: $JOIN_WAIT" "It is how long the installer waits for this node's connection to the server." ;; esac
	JOIN_TOKEN=$(printf '%s' "$JOIN_TOKEN" | tr -d ' \t\r\n')
	JOIN_SERVERS=$(printf '%s' "$JOIN_SERVERS" | tr ' \t\r\n' ',,,,' | tr -s ',' | sed 's/^,//; s/,$//')
	case $JOIN_SERVERS in *[!][A-Za-z0-9.:,_/%-]*) usage_error "Bad --server: $JOIN_SERVERS" "An address is a host name or an IP address, with a port when it is not 7443, such as 203.0.113.7, kild.example.com:7443 or [2001:db8::7]:7443. The address the dashboard opens with works too: https://kild.example.com." "$_na_cmd" ;; esac
	case $JOIN_VIA in '' | tcp | http | tailscale) ;; *) usage_error "Bad --via: $JOIN_VIA" "A node connects over tcp (faster), http (slower, works without an open port) or tailscale (tcp over the tailnet both machines are on)." "$_na_cmd" ;; esac
	# It ends up in a command line of root's.
	case $TS_LOGIN in '') ;; https://?* | http://?*) case $TS_LOGIN in *[!][A-Za-z0-9.:/_%-]*) _na_bad=1 ;; *) _na_bad=0 ;; esac ;; *) _na_bad=1 ;; esac
	[ -n "$TS_LOGIN" ] && [ "$_na_bad" = 1 ] && usage_error "Bad --login-server: $TS_LOGIN" "It is the address of the Headscale that runs the tailnet, such as https://headscale.example.com." "$_na_cmd"
	case $TS_UP_TIMEOUT in '' | *[!0-9]*) usage_error "KILD_TAILSCALE_UP_TIMEOUT must be a number of seconds: $TS_UP_TIMEOUT" "It is how long signing in to the tailnet with the key of the command may take." ;; esac
	TS_KEY=$(printf '%s' "$TS_KEY" | tr -d ' \t\r\n')
	case $TS_KEY in '') ;; tskey-*[!A-Za-z0-9-]* | tskey-) _na_bad=2 ;; tskey-*) ;; *) _na_bad=2 ;; esac
	[ "${_na_bad:-0}" = 2 ] && usage_error "KILD_TAILSCALE_KEY is no Tailscale key" "One starts with tskey- and holds only letters, digits and hyphens: it changed while it was copied." "kild nodes add --via tailscale --sign-in" "Copy the whole command again on the server (Settings, Nodes, Add a node), or make a new one there:"
	[ "$JOIN_REPLACE$JOIN_SEPARATE" = 11 ] && usage_error "--replace and --separate exclude each other" "--replace takes the place of a node that joined before; --separate joins as one more node." "$_na_cmd --replace" "Keep one of them:"
	_na_new="Copy the whole command again on the server (Settings, Nodes, Add a node), or make a new one there:"
	if [ -z "$JOIN_TOKEN" ]; then
		[ "$JOIN_REPLACE$JOIN_SEPARATE" != 00 ] && usage_error "--replace and --separate need a join token" "They say how this machine joins, and only a token lets it join." "kild nodes add" "$_na_new"
		return 0 # a node that joined needs none; check_role looks
	fi
	# The shape core/nodes/link.ParseToken wants: kjn1_<64 hex>_<26>_<64 hex>.
	case $JOIN_TOKEN in kjn1_*) ;; *) usage_error "This is not a Kild join token" "A join token starts with kjn1_." "kild nodes add" "$_na_new" ;; esac
	[ ${#JOIN_TOKEN} -lt 161 ] && usage_error "The join token was cut short" "It has ${#JOIN_TOKEN} characters instead of 161." "kild nodes add" "$_na_new"
	[ ${#JOIN_TOKEN} -gt 161 ] && usage_error "The join token has extra characters" "It has ${#JOIN_TOKEN} characters instead of 161." "kild nodes add" "$_na_new"
	printf '%s\n' "$JOIN_TOKEN" | grep -Eqx 'kjn1_[0-9a-f]{64}_[0-9a-z]{26}_[0-9a-f]{64}' || usage_error "The join token is damaged" "A character changed while it was copied." "kild nodes add" "$_na_new"
	[ -n "$JOIN_SERVERS" ] || usage_error "The server's address is missing" "This machine has to know which Kild it joins." "$_na_cmd" "Copy the whole command from the server (Settings, Nodes, Add a node), or add --server:"
}

# ----------------------------------------------------------------- units -----
# Both units are rendered here so the installer and deploy/systemd/*.service
# never drift: scripts/check-units.sh diffs `--print-unit` against those files.
# agent_env server|agent: settings both units must agree on when the paths are
# not the defaults (core/agent: agent.socket.path, .socket.group, .token.file,
# .state.dir, .cgroup.parent, .containerd.namespace). With default paths
# nothing is set, so instance.yaml and agent.yaml stay in charge (KILD_*
# variables would override them). A second install on the host (--name) gets
# its own socket, token, state, cgroup and containerd namespace; its bridge
# prefix (agent.network.prefix) goes in its agent.yaml. Each line starts with
# a newline so an empty list leaves no blank line in the unit.
agent_env() {
	if [ "$NAME" != kild ]; then
		printf '\nEnvironment=KILD_AGENT_SOCKET_PATH=/run/%s/agent.sock' "$NAME"
		printf '\nEnvironment=KILD_AGENT_TOKEN_FILE=%s/agent.token' "$ETC_DIR"
		[ "$1" = agent ] && printf '\nEnvironment=KILD_AGENT_CGROUP_PARENT=/%s\nEnvironment=KILD_AGENT_CONTAINERD_NAMESPACE=%s' "$NAME" "$NAME"
	elif [ "$ETC_DIR" != /etc/kild ]; then
		printf '\nEnvironment=KILD_AGENT_TOKEN_FILE=%s/agent.token' "$ETC_DIR"
	fi
	[ "$1" = agent ] && [ "$NODE" = 0 ] && [ "$SVC_USER" != kild ] && printf '\nEnvironment=KILD_AGENT_SOCKET_GROUP=%s' "$SVC_USER"
	# Root-owned, outside the service user's data dir (D51); the server's doctor checks it.
	[ "$AGENT_DIR" != /var/lib/kild-agent ] && printf '\nEnvironment=KILD_AGENT_STATE_DIR=%s' "$AGENT_DIR"
	# OpenRC up to 0.44 keeps a service in the cgroup /<service>, so the server's
	# own cgroup would be where workloads go by default: give them another parent.
	[ "$1" = agent ] && [ "$INIT" = openrc ] && printf '\nEnvironment=KILD_AGENT_CGROUP_PARENT=/%s-workloads' "$NAME"
	return 0
}

render_server_unit() {
	cat <<EOF
# Kild server: dashboard, API, deploy engine. Unprivileged; root work goes
# through the agent's unix socket. Written by scripts/install.sh; the copy for
# default paths is deploy/systemd/kild.service. Local changes: use
# \`systemctl edit $NAME\` (a drop-in survives reinstalls; this file does not).
[Unit]
Description=Kild server (dashboard, API, deploy engine)
Documentation=https://github.com/$REPO
Wants=network-online.target
After=network-online.target $AGENT.service
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
User=$SVC_USER
Group=$SVC_USER
ExecStart=$BIN server --data $DATA_DIR
Environment=KILD_PORT=$PORT$(agent_env server)$(update_env)
Restart=on-failure
RestartSec=5s
TimeoutStopSec=30s
UMask=0027
LimitNOFILE=65536
# Private runtime dir, removed on stop: rootless BuildKit keeps its sockets in
# \$XDG_RUNTIME_DIR, else in /run/buildkit, which ProtectSystem=strict makes
# read-only. Not /run/$NAME: the agent's socket may live there.
RuntimeDirectory=$NAME-server
RuntimeDirectoryMode=0700
Environment=XDG_RUNTIME_DIR=/run/$NAME-server

# Master key. By default the server generates $DATA_DIR/keys/master.key on
# first start (zero setup). A key file kept outside the data dir is safer: a
# copy of the data dir alone then cannot decrypt secrets, and the service user
# cannot read the file itself, only systemd's private copy under
# \$CREDENTIALS_DIRECTORY (LoadCredential, systemd 247+). The installer adds
# the line below only when $MASTER_KEY_FILE exists; it must be the key the
# instance was created with (move it: mv $DATA_DIR/keys/master.key $MASTER_KEY_FILE).
EOF
	$SUDO test -f "$MASTER_KEY_FILE" && printf 'LoadCredential=kild-master-key:%s\n' "$MASTER_KEY_FILE"
	cat <<EOF

# Hardening (systemd.exec(5); check with: systemd-analyze security $NAME).
ProtectSystem=strict
ReadWritePaths=$DATA_DIR
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectClock=yes
RestrictRealtime=yes
LockPersonality=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
# Ports 80/443: the only capability the server process itself holds.
AmbientCapabilities=CAP_NET_BIND_SERVICE
#
# Relaxed so builds work. The server starts rootless BuildKit (rootlesskit +
# buildkitd --rootless) as a child, and every option here is inherited by it
# and by each build step. Each one below was shown to break that on a real
# host (scripts/test-install.sh, case rootless):
#   NoNewPrivileges=no  newuidmap/newgidmap are setuid root (or carry file
#       caps); with NoNewPrivileges they cannot map the /etc/subuid range.
#   no CapabilityBoundingSet  the bound also limits what newuidmap gains and
#       what buildkitd gets as root inside its user namespace (mount, chown,
#       setuid). The server itself still holds only CAP_NET_BIND_SERVICE.
#   no RestrictNamespaces  rootlesskit and runc create user, mount, pid, ipc,
#       uts, net and cgroup namespaces.
#   no RestrictSUIDSGID  its seccomp filter refuses chmod u+s, so layers with
#       setuid files (sudo, ping in base images) could not be unpacked.
#   no MemoryDenyWriteExecute  build steps run JITs (node, java) that need
#       writable and executable memory.
#   no ProtectHostname  its seccomp filter refuses sethostname, so runc cannot
#       start any build container (the frontend, every RUN): "sethostname:
#       operation not permitted", reported by buildctl only as "exit code: 1".
#   no ProtectKernelTunables, no ProtectKernelLogs  they cover parts of /proc, and
#       where parts are covered the kernel gives a user namespace no /proc of its
#       own, so no RUN starts: 'error mounting "proc"' (scripts/two-nodes.sh
#       --builds). What they cover is root's, and the server is not root.
# Kept on purpose: PrivateDevices (rootlesskit runs with --net=host and native
# overlayfs, so no /dev/net/tun or /dev/fuse), SystemCallArchitectures=native and
# LockPersonality (builds are for the host's own architecture).
# A host that never builds can tighten these again with \`systemctl edit $NAME\`.
NoNewPrivileges=no

[Install]
WantedBy=multi-user.target
EOF
}

render_agent_unit() {
	cat <<EOF
# Kild agent: runs as root because it manages containers, network namespaces,
# nftables, cgroups and volumes on this node. Written by scripts/install.sh; the
# copy for default paths is deploy/systemd/kild-agent.service.
#
# Hardening it can NOT use, and why:
#   NoNewPrivileges, RestrictSUIDSGID  container runtimes (crun/runc) and images use setuid
#   ProtectSystem, ProtectHome, PrivateTmp  bind mounts for volumes and rootfs anywhere on the host
#   PrivateNetwork, RestrictAddressFamilies, IPAddressDeny  it builds bridges, veths and netns
#   ProtectKernelModules/Tunables, ProtectControlGroups  modprobe nft/bridge, sysctls, cgroup writes
#   CapabilityBoundingSet  needs most of root's capabilities
# What it uses: Delegate=yes (it owns its cgroup subtree, systemd stays out),
# KillMode=process (stopping/restarting the agent leaves workloads running,
# docs/14 "Workloads keep running"; systemd.kill(5) calls it "not recommended"
# because leftovers escape the unit, which is exactly the point here, as in
# k3s and containerd; the agent re-adopts its workloads when it starts),
# LockPersonality, ProtectClock,
# SystemCallArchitectures=native, and a low OOM score so the kernel kills a
# workload before the agent.
[Unit]
Description=Kild agent (containers, networks, volumes on this node)
Documentation=https://github.com/$REPO
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
ExecStart=$BIN agent --config $ETC_DIR/agent.yaml$(agent_env agent)$(node_env)
Restart=always
RestartSec=2s
Delegate=yes
KillMode=process
TasksMax=infinity
LimitNOFILE=1048576
OOMScoreAdjust=-500
LockPersonality=yes
ProtectClock=yes
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
EOF
}

# update_env: the release source for the self-updater (core/update). Root
# trusts only the units for it, so it lives here, not in instance.yaml.
update_env() {
	[ "$BASE_URL" != "$GITHUB_BASE_URL" ] && printf '\nEnvironment=KILD_UPDATE_BASE_URL=%s' "$BASE_URL"
	return 0
}

# node_env: what a node's agent service holds on top of agent_env. There is no
# server unit there to name the release source, and the update its server asks
# for needs the name of this install (core/agent, unitName).
node_env() {
	[ "$NODE" = 1 ] || return 0
	update_env
	[ "$NAME" != kild ] && printf '\nEnvironment=KILD_NAME=%s' "$NAME"
	return 0
}

# The dashboard's one-click update: the unprivileged server writes
# <data>/update/request.json; this path unit starts the root oneshot below,
# which runs `kild update apply --request` (download, verify, back up, swap,
# health-check, roll back on failure; core/update). A systemd path unit keeps
# the server unprivileged with no socket or sudo rule in between.
render_update_path_unit() {
	cat <<EOF
# Kild: hands update requests from the dashboard to $UPD.service (root).
# Written by scripts/install.sh; the copy for default paths is deploy/systemd/kild-update.path.
[Unit]
Description=Kild: watch for update requests from the dashboard
Documentation=https://github.com/$REPO

[Path]
PathExists=$DATA_DIR/update/request.json
Unit=$UPD.service

[Install]
WantedBy=multi-user.target
EOF
}

render_update_unit() {
	cat <<EOF
# Kild updater: applies an update or rollback the dashboard asked for, as root
# (it replaces $BIN and restarts $NAME and $AGENT). Started by $UPD.path.
# Written by scripts/install.sh; the copy for default paths is deploy/systemd/kild-update.service.
[Unit]
Description=Kild updater (dashboard update requests)
Documentation=https://github.com/$REPO
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
ExecStart=$BIN update apply --request --name $NAME$(update_env)
# systemd gives a oneshot no HOME; the CLI then looks for ./kild/cli.json and fails.
Environment=HOME=/root
# A run that dies before taking the request must not re-fire $UPD.path until systemd gives up.
ExecStopPost=-/bin/rm -f $DATA_DIR/update/request.json
TimeoutStartSec=1h
EOF
}

render_fwd_unit() {
	_fw1="$FWD_CHAIN -i $FWD_MATCH -j ACCEPT"
	_fw2="$FWD_CHAIN -o $FWD_MATCH -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"
	_fw3="$FWD_CHAIN -i $FWD_MESH -j ACCEPT"
	cat <<EOF
# Docker Engine sets the iptables FORWARD policy to DROP, which also drops the
# traffic of Kild's bridges ($FWD_MATCH) and what other nodes send ($FWD_MESH);
# Kild's nft table cannot override another base chain's drop, so three rules in
# Docker's $FWD_CHAIN chain let it through. Tied to docker.service: applied whenever Docker (re)starts, removed
# when it stops or Kild is uninstalled. Idempotent (-C before -I). Written by
# scripts/install.sh; the copy for default paths is deploy/systemd/kild-docker-forward.service.
[Unit]
Description=Kild: let Kild bridges through Docker's FORWARD DROP
After=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c '$IPT -C $_fw1 2>/dev/null || $IPT -I $_fw1; $IPT -C $_fw2 2>/dev/null || $IPT -I $_fw2; $IPT -C $_fw3 2>/dev/null || $IPT -I $_fw3'
ExecStop=/bin/sh -c '$IPT -D $_fw1 2>/dev/null; $IPT -D $_fw2 2>/dev/null; $IPT -D $_fw3 2>/dev/null; true'

[Install]
WantedBy=docker.service
EOF
}

# ------------------------------------------------- other init systems (D194) --
# OpenRC, runit and SysVinit have no unit files, so each service is two files:
#   a launcher, $LIB_DIR/<service>.run, the same for all three: it sets the
#   environment, reads the local settings in /etc/<name>/<service>.env, drops
#   root with setpriv (the server only) and becomes kild, after writing its
#   pid to /run/<service>.pid (how the installer and the updater tell that it
#   runs, whatever the init system);
#   a small service file in the init system's own format, which runs the
#   launcher and says where its output goes.
# The install guide lists what systemd did and these cannot
# (site/src/content/docs/getting-started/install.mdx, "Other init systems").
# scripts/check-units.sh diffs these renderers against deploy/ too.
# Sources: k3s install.sh, create_openrc_service_file (supervise-daemon,
# output_log, respawn_delay, logrotate with copytruncate); openrc-run(8) and
# supervise-daemon(8); runit's runsv(8), sv(8) and svlogd(8); the LSB init
# script header (Debian wiki, LSBInitScripts); setpriv(1).

# env_exports: the Environment=K=V lines of agent_env and update_env as shell exports.
env_exports() { sed -n "s/^Environment=\([A-Za-z_][A-Za-z0-9_]*\)=\(.*\)$/export \1='\2'/p"; }

# svc_of server|agent|update: the service's name.
svc_of() { case $1 in server) printf '%s' "$NAME" ;; agent) printf '%s' "$AGENT" ;; *) printf '%s' "$UPD" ;; esac; }
svc_desc() {
	case $1 in
	server) printf 'Kild server (dashboard, API, deploy engine)' ;;
	agent) printf 'Kild agent (containers, networks, volumes on this node)' ;;
	*) printf 'Kild update watcher (dashboard update requests)' ;;
	esac
}
# svc_copy server|agent|update: the file name of the copy for default paths.
svc_copy() { case $1 in server) printf kild ;; *) printf 'kild-%s' "$1" ;; esac; }

# launcher_env SVC: the launcher lines that read SVC's local settings.
launcher_env() {
	cat <<EOF
# Local settings: KEY=value lines, read last so they win.
if [ -r $ETC_DIR/$1.env ]; then
	set -a
	. $ETC_DIR/$1.env
	set +a
fi
EOF
}

# render_launcher server|agent|update
render_launcher() {
	case $1 in
	server)
		cat <<EOF
#!/bin/sh
# Kild server launcher, for init systems without unit files (OpenRC, runit,
# SysVinit). The $NAME service runs it as root: it sets the environment, makes
# the runtime directory, drops to the unprivileged user $SVC_USER and becomes
# \`kild server\`. Written by scripts/install.sh and rewritten on every install;
# the copy for default paths is deploy/launchers/kild.run. Local settings (a
# proxy, a token) go in $ETC_DIR/$NAME.env, which the installer leaves alone.
export KILD_PORT='$PORT'
export XDG_RUNTIME_DIR='/run/$NAME-server'
export HOME='$DATA_DIR'
export USER='$SVC_USER'
export LOGNAME='$SVC_USER'
EOF
		{
			agent_env server
			update_env
			printf '\n'
		} | env_exports
		launcher_env "$NAME"
		cat <<EOF
umask 0027
ulimit -n 65536 2>/dev/null
# A private runtime directory, emptied on every start: rootless BuildKit keeps
# its sockets in \$XDG_RUNTIME_DIR. Not /run/$NAME: the agent's socket may live there.
rm -rf /run/$NAME-server
mkdir -m 0700 /run/$NAME-server && chown $SVC_USER:$SVC_USER /run/$NAME-server || exit 1
# Master key. By default the server generates $DATA_DIR/keys/master.key on
# first start. A key file kept outside the data dir is safer: when
# $MASTER_KEY_FILE exists, the service user gets a private copy of it in
# memory (/run is a tmpfs) and cannot read the file itself. It must be the key
# the instance was created with (move it: mv $DATA_DIR/keys/master.key $MASTER_KEY_FILE).
if [ -f $MASTER_KEY_FILE ]; then
	install -m 0400 -o $SVC_USER -g $SVC_USER $MASTER_KEY_FILE /run/$NAME-server/kild-master-key || exit 1
	export CREDENTIALS_DIRECTORY=/run/$NAME-server
fi
echo \$\$ >/run/$NAME.pid
cd /
# setpriv (util-linux) switches user and keeps one capability, for ports 80/443.
# New privileges stay allowed: rootless BuildKit needs the setuid newuidmap.
exec $SETPRIV --reuid $SVC_USER --regid $SVC_USER --init-groups --inh-caps +net_bind_service --ambient-caps +net_bind_service $BIN server --data $DATA_DIR
EOF
		;;
	agent)
		cat <<EOF
#!/bin/sh
# Kild agent launcher, for init systems without unit files (OpenRC, runit,
# SysVinit). It stays root: the agent manages containers, network namespaces,
# nftables, cgroups and volumes on this node. Written by scripts/install.sh and
# rewritten on every install; the copy for default paths is
# deploy/launchers/kild-agent.run. Local settings go in $ETC_DIR/$AGENT.env.
EOF
		{
			agent_env agent
			node_env
			printf '\n'
		} | env_exports
		launcher_env "$AGENT"
		cat <<EOF
ulimit -n 1048576 2>/dev/null
# The kernel should kill a workload before the agent.
printf '%s\n' -500 >/proc/self/oom_score_adj 2>/dev/null
echo \$\$ >/run/$AGENT.pid
cd /
exec $BIN agent --config $ETC_DIR/agent.yaml
EOF
		;;
	*)
		cat <<EOF
#!/bin/sh
# Kild update watcher launcher, for init systems without unit files (OpenRC,
# runit, SysVinit). systemd starts the updater from a path unit; here a small
# root service waits for the dashboard's request, $DATA_DIR/update/request.json,
# and then runs \`kild update apply --request\` (download, verify, back up, swap,
# health-check, roll back on failure; core/update). The server stays
# unprivileged, with no socket or sudo rule in between. Written by
# scripts/install.sh and rewritten on every install; the copy for default paths
# is deploy/launchers/kild-update.run. Local settings go in $ETC_DIR/$UPD.env.
export HOME='/root'
EOF
		launcher_env "$UPD"
		cat <<EOF
echo \$\$ >/run/$UPD.pid
cd /
exec $BIN update apply --request --watch --name $NAME
EOF
		;;
	esac
}

# render_openrc server|agent|update: /etc/init.d/<service> for OpenRC.
render_openrc() {
	_ro_svc=$(svc_of "$1")
	cat <<EOF
#!/sbin/openrc-run
# $(svc_desc "$1"), as an OpenRC service.
# supervise-daemon runs the launcher, $LIB_DIR/$_ro_svc.run, and starts
# it again ${RESPAWN_DELAY}s after it exits. Written by scripts/install.sh and rewritten on
# every install; the copy for default paths is deploy/openrc/$(svc_copy "$1"). Local
# settings go in $ETC_DIR/$_ro_svc.env.
export KILD_SERVER_INIT=openrc

description="$(svc_desc "$1")"
supervisor=supervise-daemon
command=$LIB_DIR/$_ro_svc.run
pidfile=/run/$_ro_svc.supervisor.pid
output_log=$LOG_DIR/$_ro_svc.log
error_log=$LOG_DIR/$_ro_svc.log
respawn_delay=$RESPAWN_DELAY
respawn_max=0
EOF
	case $1 in
	server)
		cat <<EOF
# Time to finish open requests before SIGKILL.
retry="TERM/$STOP_WAIT/KILL/5"

depend() {
	after network-online $AGENT
}
EOF
		;;
	agent)
		cat <<EOF
# Stopping or restarting the agent leaves its workloads running (it adopts them
# again when it starts): supervise-daemon signals the agent alone, and OpenRC
# must not kill what else is in the service's cgroup.
rc_cgroup_cleanup="NO"

depend() {
	after network-online
	want cgroups
}
EOF
		;;
	*)
		cat <<EOF

depend() {
	after network-online
}
EOF
		;;
	esac
}

# render_runit server|agent|update [log]: <service>/run, or <service>/log/run.
render_runit() {
	_rr_svc=$(svc_of "$1")
	if [ "${2:-}" = log ]; then
		cat <<EOF
#!/bin/sh
# Log of the $_rr_svc service: svlogd keeps $LOG_DIR/$_rr_svc/current and
# rotates it (1 MB a file, 10 files; a file named config in that directory
# changes it, see svlogd(8)). Written by scripts/install.sh.
mkdir -p $LOG_DIR/$_rr_svc
exec svlogd -tt $LOG_DIR/$_rr_svc
EOF
		return 0
	fi
	cat <<EOF
#!/bin/sh
# $(svc_desc "$1"), as a runit service.
# runsv runs this, and again one second after it exits. The work is in the
# launcher. Written by scripts/install.sh and rewritten on every install; the
# copy for default paths is deploy/runit/$(svc_copy "$1")/run. Local settings go in
# $ETC_DIR/$_rr_svc.env.
exec 2>&1
export KILD_SERVER_INIT=runit
exec $LIB_DIR/$_rr_svc.run
EOF
}

# render_sysv server|agent|update: /etc/init.d/<service> for SysVinit.
render_sysv() {
	_rs_svc=$(svc_of "$1")
	printf '#!/bin/sh\n### BEGIN INIT INFO\n# Provides:          %s\n' "$_rs_svc"
	# shellcheck disable=SC2016 # $network and friends are LSB facility names
	printf '# Required-Start:    $network $remote_fs $syslog\n# Required-Stop:     $network $remote_fs $syslog\n'
	[ "$1" = server ] && printf '# Should-Start:      %s\n' "$AGENT"
	printf '# Default-Start:     2 3 4 5\n# Default-Stop:      0 1 6\n# Short-Description: %s\n### END INIT INFO\n' "$(svc_desc "$1")"
	cat <<EOF
# $(svc_desc "$1"), as a SysVinit service.
# SysVinit does not restart a service that exits, so \`start\` leaves a small
# loop in the background that runs the launcher, $LIB_DIR/$_rs_svc.run,
# and again ${RESPAWN_DELAY}s after it exits. Written by scripts/install.sh and rewritten on
# every install; the copy for default paths is deploy/sysvinit/$(svc_copy "$1"). Local
# settings go in $ETC_DIR/$_rs_svc.env.
export KILD_SERVER_INIT=sysvinit
NAME=$_rs_svc
RUN=$LIB_DIR/$_rs_svc.run
LOG=$LOG_DIR/$_rs_svc.log
LOOP=/run/$_rs_svc.loop.pid # the loop
PID=/run/$_rs_svc.pid # kild, written by the launcher
RESPAWN=$RESPAWN_DELAY
STOP_WAIT=$STOP_WAIT
EOF
	cat <<'EOF'

# shortcut: a pid file is trusted when its process exists (/run is emptied at
# boot); upgrade to a /proc/<pid>/comm check if recycled pids ever bite.
alive() { [ -r "$1" ] && kill -0 "$(cat "$1")" 2>/dev/null; }

case ${1:-} in
start)
	if alive "$LOOP" || alive "$PID"; then
		echo "$NAME is already running"
		exit 0
	fi
	echo "Starting $NAME"
	setsid "$0" run </dev/null >/dev/null 2>&1 &
	;;
run)
	# The loop `start` leaves behind. TERM stops kild (and only kild: the
	# agent's workloads keep running), then the loop.
	echo $$ >"$LOOP"
	exec >>"$LOG" 2>&1
	child=''
	trap 'kill "$child" 2>/dev/null; wait; exit 0' TERM INT
	while :; do
		"$RUN" &
		child=$!
		wait "$child"
		rc=$?
		echo "$(date '+%Y-%m-%d %H:%M:%S') $NAME exited with status $rc; starting it again in ${RESPAWN}s"
		sleep "$RESPAWN" &
		child=$!
		wait "$child"
	done
	;;
stop)
	if ! alive "$LOOP" && ! alive "$PID"; then
		echo "$NAME is not running"
		rm -f "$LOOP" "$PID"
		exit 0
	fi
	echo "Stopping $NAME"
	# The loop passes TERM on to kild; without a loop, tell kild itself.
	if alive "$LOOP"; then kill "$(cat "$LOOP")"; else kill "$(cat "$PID")"; fi
	i=0
	while alive "$LOOP" || alive "$PID"; do
		if [ "$i" -ge "$STOP_WAIT" ]; then
			for f in "$LOOP" "$PID"; do alive "$f" && kill -KILL "$(cat "$f")"; done
			break
		fi
		i=$((i + 1))
		sleep 1
	done
	rm -f "$LOOP" "$PID"
	;;
restart | force-reload)
	"$0" stop
	"$0" start
	;;
status)
	if alive "$PID"; then
		echo "$NAME is running (pid $(cat "$PID"))"
	elif alive "$LOOP"; then
		echo "$NAME exited and is being started again (see $LOG)"
		exit 1
	else
		echo "$NAME is not running"
		exit 3
	fi
	;;
*)
	echo "Usage: $0 {start|stop|restart|status}" >&2
	exit 2
	;;
esac
EOF
}

# render_service server|agent|update: the service file for $INIT.
render_service() {
	case $INIT in
	openrc) render_openrc "$1" ;;
	runit) render_runit "$1" ;;
	sysvinit) render_sysv "$1" ;;
	*) case $1 in server) render_server_unit ;; agent) render_agent_unit ;; *) render_update_unit ;; esac ;;
	esac
}

# render_logrotate: OpenRC and SysVinit write plain log files that only grow.
# copytruncate, as k3s does: the services keep their log open.
render_logrotate() {
	cat <<EOF
# Logs of the Kild services. Written once by scripts/install.sh; yours to edit.
$LOG_DIR/$NAME.log $LOG_DIR/$AGENT.log $LOG_DIR/$UPD.log {
	weekly
	rotate 4
	missingok
	notifempty
	compress
	copytruncate
}
EOF
}

# render_env_file SVC: the local settings file, written once.
render_env_file() {
	cat <<EOF
# Local settings of the $1 service: one KEY=value per line, read when it
# starts (after a change: $(svc_hint restart "$1")). The installer never
# overwrites this file. For example:
#HTTPS_PROXY=http://proxy.example:3128
EOF
}

# ----------------------------------------------------------------- state -----
# <data>/.install-state: key=value lines. Parsed with sed, never sourced (the
# data dir belongs to the service user).
state_get() { $SUDO sed -n "s/^$1=//p" "$STATE" 2>/dev/null | head -n 1; }
state_write() {
	[ "$DRY" = 1 ] && return 0
	$SUDO test -d "$DATA_DIR" || return 0
	printf 'step=%s\nversion=%s\nprevious_version=%s\nbinary_sha256=%s\nuser=%s\nuser_created=%s\nsubuid_range=%s\nsubgid_range=%s\nport=%s\nupdated=%s\n' \
		"$1" "${NEW_VER:-}" "${OLD_VER:-}" "${NEW_SHA:-${OLD_SHA:-}}" "$SVC_USER" "${USER_CREATED:-0}" "${SUBUID_RANGE:-}" "${SUBGID_RANGE:-}" "$PORT" \
		"$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$STAGE/state"
	# The id of the join token that made this machine a node, never its secret.
	[ -n "${JOINED_WITH:-}" ] && printf 'joined_with=%s\n' "$JOINED_WITH" >>"$STAGE/state"
	# shortcut: rm+cp in a dir the service user owns has a tiny symlink race; fine
	# while the installer runs as root only on install/upgrade, revisit for a daemon.
	$SUDO rm -f "$STATE" && $SUDO cp "$STAGE/state" "$STATE" && $SUDO chmod 0644 "$STATE"
}
# state_range KEY: the range FROM-TO, and nothing else: the shell counts with it, as root.
state_range() { state_get "$1" | grep -x '[0-9]\{1,10\}-[0-9]\{1,10\}'; }
# step NAME: record progress, honour the test interruption knob.
step() {
	CUR=$1
	state_write "$1"
	if [ "${KILD_INSTALL_FAIL_AT:-}" = "$1" ]; then
		warn "$1" "Simulated interruption at step '$1' (KILD_INSTALL_FAIL_AT)"
		exit 130
	fi
}

# --------------------------------------------------- what is here already ----
# A rerun changes only what it is told to: every option that was not given stays
# what the install on this machine has. What the installer wrote is the memory: the
# service files, the launchers and the marker, all root's. An installer that builds
# its files from the flags of each run alone resets the rest without a word; k3s does,
# and asks people to repeat every flag (docs.k3s.io/installation/configuration).
# The state file counts only for a run that stopped halfway: the service user can write it.

# find_service SVC: SERVICE is the file that runs it, CONF the one with its settings
# (a unit is both; the other init systems run a launcher).
find_service() {
	_fs_f=''
	[ -n "${KILD_UNIT_DIR:-}" ] || _fs_f=$(systemctl show -p FragmentPath "$1.service" 2>/dev/null | sed -n 's/^FragmentPath=//p')
	case $_fs_f in /run/*) _fs_f='' ;; esac # made from an init script
	for SERVICE in "$_fs_f" "${KILD_UNIT_DIR:-/etc/systemd/system}/$1.service"; do
		CONF=$SERVICE
		grep -qs '^ExecStart=.*/usr/local/bin/kild ' "$SERVICE" && return 0
	done
	for SERVICE in "${KILD_UNIT_DIR:-/etc/init.d}/$1" "${KILD_UNIT_DIR:-/etc/sv}/$1/run" "/etc/runit/sv/$1/run"; do
		CONF=$(sed -n "s#^[A-Za-z= ]*\(/.*/$1\.run\)\$#\1#p" "$SERVICE" 2>/dev/null | head -n 1)
		[ -n "$CONF" ] && [ -r "$CONF" ] && return 0
	done
	SERVICE='' CONF=''
	return 1
}
# conf_env KEY: KEY as the service has it. systemd knows an admin's drop-in too.
conf_env() {
	[ -n "$CONF" ] || return 0
	_ce=$(systemctl show -p Environment "$MAIN.service" 2>/dev/null | sed 's/^Environment=//' | tr ' ' '\n' | sed -n "s/^\"\{0,1\}$1=//p" | sed 's/"$//' | tail -n 1)
	[ -n "$_ce" ] || _ce=$(sed -n "s/^Environment=$1=//p; s/^export $1='\(.*\)'\$/\1/p" "$CONF" 2>/dev/null | tail -n 1)
	printf '%s' "$_ce"
}
# json_get KEY FILE: a value of a file that the installer wrote.
json_get() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p; s/.*\"$1\":\([^\",}]*\)[,}].*/\1/p" "$2" 2>/dev/null | head -n 1; }
marker_get() { json_get "$1" "$MARKER"; }
is_port() { case $1 in '' | *[!0-9]* | ??????*) return 1 ;; esac; [ "$1" -ge 1 ] && [ "$1" -le 65535 ]; }

# keep OPTION VAR VALUE: VAR is VALUE, what the install has, unless OPTION was given.
# KEPT is what that changed.
keep() {
	if given "$1" || [ -z "$3" ]; then return 0; fi
	eval "_kp=\$$2"
	[ "$_kp" = "$3" ] && return 0
	eval "$2=\$3"
	KEPT="$KEPT --$1 $(printf '%s' "$3" | sed 's#//[^/@]*@#//#')" # no password of a mirror
}

# keep_base URL: keep for the download base. A folder that is gone is none.
keep_base() {
	case $1 in file://*) [ -d "${1#file://}" ] || return 0 ;; esac
	keep base-url BASE_URL "$1"
}

# find_name: without --name, and with no install called kild, the one that is here is meant.
find_name() {
	_fn_role=server
	[ "$NODE" = 1 ] && _fn_role=node
	if [ -e "$PREFIX/etc/kild/instances/kild.json" ] || find_service kild || find_service kild-agent; then return 0; fi
	_fn=''
	for _fn_f in "$PREFIX"/etc/kild/instances/*.json; do
		[ -f "$_fn_f" ] || continue
		_fn_is=server
		grep -q '"node":true' "$_fn_f" && _fn_is=node
		[ "$_fn_is" = "$_fn_role" ] || continue
		_fn_f=${_fn_f##*/}
		_fn="$_fn ${_fn_f%.json}"
	done
	# A kild that was never finished, or whose data an uninstall kept, may be meant too.
	_fn_d=$PREFIX/var/lib/kild
	[ "$NODE" = 1 ] && _fn_d=$_fn_d-agent
	[ -n "$_fn" ] && [ -d "$_fn_d" ] && _fn="$_fn kild"
	# shellcheck disable=SC2086 # list of names
	set -- $_fn
	case $# in
	0) ;;
	1) keep name NAME "$1" ;;
	*)
		_fn=$(for _fn_f in "$@"; do printf '%s, ' "$_fn_f"; done)
		_fn_c=$(NAME=$1; given data-dir || DATA_DIR=''; set_paths; again_flags)
		fail host which-name "This machine has more than one Kild: ${_fn%, }" \
			"Without --name the installer cannot know which one this is about, and it will not guess." \
			"Name it (--name kild is the one with the default name):" "sh install.sh$_fn_c"
		;;
	esac
}

# remember: fill in what was not given. Everything it reads is readable without root.
remember() {
	if ! given name && [ "$UNINSTALL" = 0 ]; then find_name; fi
	MAIN=$NAME
	[ "$NODE" = 1 ] && MAIN=$NAME-agent
	find_service "$MAIN" || find_service "$NAME-agent"
	_rm_prefix='' _rm_data='' _rm_last=''
	for _rm_w in $(sed -n 's/^ExecStart=[-@:+!]*//p; s/^exec //p' "$CONF" 2>/dev/null | head -n 1); do
		case $_rm_w in
		*/usr/local/bin/kild) _rm_prefix=${_rm_w%/usr/local/bin/kild} ;;
		--data=*) _rm_data=${_rm_w#--data=} ;;
		esac
		[ "$_rm_last" = --data ] && _rm_data=$_rm_w
		_rm_last=$_rm_w
	done
	case $_rm_data in /*) ;; *) _rm_data='' ;; esac
	# A Kild without services can stand in a folder of its own beside one of the same name
	# with services: those, and the data they name, are not this one's.
	if given prefix && [ -n "$CONF" ] && [ "$_rm_prefix" != "${PREFIX%/}" ] &&
		{ [ "$UNINSTALL" = 1 ] || [ "$INIT" = none ] || [ -f "${PREFIX%/}/etc/kild/instances/$NAME.json" ]; }; then
		OTHERS=1 SERVICE='' CONF='' _rm_prefix='' _rm_data=''
	fi
	keep prefix PREFIX "$_rm_prefix"
	case $SERVICE in
	'') ;;
	*.service)
		if [ "${SERVICE%/*}" != /etc/systemd/system ] && grep -q 'Written by scripts/install.sh' "$SERVICE"; then
			KILD_UNIT_DIR=${KILD_UNIT_DIR:-${SERVICE%/*}}
		fi
		;;
	*)
		KILD_LIB_DIR=${KILD_LIB_DIR:-${CONF%/*}}
		# The log of runit's services is a service of its own beside them.
		[ -n "${KILD_LOG_DIR:-}" ] || KILD_LOG_DIR=$(sed -n "s#^[A-Za-z_= -]*\(/.*\)/$NAME\(-agent\)\{0,1\}\(\.log\)\{0,1\}\$#\1#p" "${SERVICE%/run}/log/run" "$SERVICE" 2>/dev/null | head -n 1)
		if ! given respawn; then
			_rm_v=$(sed -n 's/^respawn_delay=//p; s/^RESPAWN=//p' "$SERVICE" | head -n 1)
			case $_rm_v in '' | *[!0-9]*) ;; *) RESPAWN_DELAY=$_rm_v ;; esac
		fi
		if ! given stop-wait; then
			_rm_v=$(sed -n 's#^retry="TERM/\([0-9]*\)/.*#\1#p; s/^STOP_WAIT=//p' "$SERVICE" | head -n 1)
			case $_rm_v in '' | *[!0-9]*) ;; *) STOP_WAIT=$_rm_v ;; esac
		fi
		;;
	esac
	# The defaults follow the name and the prefix, so these two come first.
	given data-dir || DATA_DIR=''
	given master-key-file || MASTER_KEY_FILE=''
	set_paths
	if [ "$NODE" = 0 ] && ! grep -qs '"node":true' "$MARKER"; then
		[ -n "$_rm_data" ] || _rm_data=$(marker_get dataDir)
		keep data-dir DATA_DIR "$_rm_data"
		_rm_v=$(sed -n "s/^User=//p; s/^export USER='\(.*\)'\$/\1/p" "$CONF" 2>/dev/null | head -n 1)
		[ -n "$_rm_v" ] || _rm_v=$(marker_get user)
		keep user SVC_USER "$_rm_v"
		keep master-key-file MASTER_KEY_FILE "$(sed -n 's/^LoadCredential=kild-master-key://p; s/^if \[ -f \(.*\) ]; then$/\1/p' "$CONF" 2>/dev/null | head -n 1)"
		_rm_v=$(conf_env KILD_PORT)
		is_port "$_rm_v" || _rm_v=$(marker_get port)
		is_port "$_rm_v" && keep port PORT "$_rm_v"
	fi
	set_paths
	[ "$UNINSTALL" = 1 ] && return 0

	keep_base "$(conf_env KILD_UPDATE_BASE_URL)"
	if [ "$VERSION" = latest ] && [ -z "$BINARY" ] && [ -x "$BIN" ]; then
		case $(version_of "$BIN") in *-nightly*) keep channel CHANNEL nightly ;; *-*) keep channel CHANNEL beta ;; esac
	fi
	_rm_v=$(marker_get init)
	case $_rm_v in
	none) if ! given init; then keep init INIT none; NO_SYSTEMD=1; fi ;;
	openrc | runit | sysvinit)
		[ "$_rm_v" = runit ] && [ -z "${KILD_RUNIT_SVDIR:-}" ] && SV_ACTIVE=$(marker_get svcDir)
		# A host that changed its init system gets services for the new one.
		if [ "$(detect_init)" = none ] || [ -e "/run/$MAIN.pid" ]; then keep init INIT "$_rm_v"; fi
		;;
	esac
	_rm_fwd=${KILD_UNIT_DIR:-/etc/systemd/system}/$FWD.service
	if [ -f "$_rm_fwd" ]; then
		_rm_last=$IFS IFS='|'
		# shellcheck disable=SC2046 # four words
		set -- $(sed -n "s/^ExecStart=.* -c '\([^ ]*\) -C \([^ ]*\) -i \([^ ]*\) .* -C [^ ]* -i \([^ ]*\) -j ACCEPT.*/\1|\2|\3|\4/p" "$_rm_fwd")
		IFS=$_rm_last
		if [ $# = 4 ]; then
			IPT=${KILD_IPTABLES:-$1} FWD_CHAIN=${KILD_DOCKER_CHAIN:-$2} FWD_MATCH=${KILD_BRIDGE_MATCH:-$3} FWD_MESH=${KILD_MESH_MATCH:-$4}
		fi
	elif ! given docker-forward && [ "$(marker_get dockerForward)" = false ]; then
		DOCKER_FWD=0 KEPT="$KEPT --no-docker-forward"
	fi
	if [ "$NODE" = 0 ] && ! given no-agent && [ "$_rm_v" != none ] && [ "$(marker_get agent)" = false ] && ! (find_service "$AGENT"); then
		NO_AGENT=1 KEPT="$KEPT --no-agent"
	fi
	return 0
}

# remember_rest: what only root can read, and what it would be wrong to go on without.
remember_rest() {
	CUR=keep
	if [ "$NODE" = 0 ]; then
		[ "$OTHERS" = 1 ] || find_service "$NAME" || :
		_rr_step=$(state_get step)
		# The launcher reads $NAME.env last, so a port there is the one it listens on.
		_rr_v=''
		case $CONF in *.run) _rr_v=$($SUDO sed -n "s/^ *\(export \)\{0,1\}KILD_PORT=[\"']\{0,1\}\([0-9]*\).*/\2/p" "$ETC_DIR/$NAME.env" 2>/dev/null | tail -n 1) ;; esac
		# From the step start on the service is newer than that file, and systemd knows its drop-ins.
		case ${CONF:+has}:$_rr_step in *: | has:done | has:start | has:health) ;; *) is_port "$_rr_v" || _rr_v=$(state_get port) ;; esac
		is_port "$_rr_v" && keep port PORT "$_rr_v"
		if [ -z "$CONF$(marker_get user)" ] && [ -n "$_rr_step" ]; then
			_rr_v=$($SUDO stat -L -c %U "$DATA_DIR" 2>/dev/null)
			case $_rr_v in root | UNKNOWN | -* | *[!a-z0-9_-]*) ;; *) keep user SVC_USER "$_rr_v" ;; esac
		fi
		_rr_v=$(sed -n 's/^LoadCredential=kild-master-key://p' "$CONF" 2>/dev/null | head -n 1)
		if [ -n "$_rr_v" ] && ! $SUDO test -f "$MASTER_KEY_FILE" && ! $SUDO test -f "$DATA_DIR/keys/master.key" && { [ -n "$SUDO" ] || [ "$(id -u)" = 0 ]; }; then
			fail keep master-key-missing "The master key of this server is gone: $MASTER_KEY_FILE" \
				"$NAME starts with the key in $_rr_v (LoadCredential in its unit). Without it nothing can read the secrets in its database, and there is none in $DATA_DIR/keys either." \
				"Put the file back from your backup. If you moved it, say where:" "sh install.sh --master-key-file /path/to/master.key$(same_flags)"
		fi
	fi
	[ -n "$KEPT" ] || return 0
	info keep "Kept from the install on this machine:$KEPT"
	case $KEPT in *--no-agent*) detail "Only an option changes it (--agent adds the agent)." ;; *) detail "Only an option changes it." ;; esac
}

# -------------------------------------------------------------- network ------
# download URL DEST: curl, wget or a file:// copy. Leaves the HTTP status in
# $STAGE/dl.code and the tool's message in $STAGE/dl.err.
download() {
	: >"$STAGE/dl.code"
	case $1 in
	file://*)
		if [ -f "${1#file://}" ]; then
			cp "${1#file://}" "$2" 2>"$STAGE/dl.err"
		else
			printf 'no such file: %s\n' "${1#file://}" >"$STAGE/dl.err"
			printf 404 >"$STAGE/dl.code"
			return 22
		fi
		;;
	*)
		if [ "$DL" = curl ]; then
			if [ -n "${GITHUB_TOKEN:-}" ] && case $1 in https://api.github.com/*) true ;; *) false ;; esac then
				curl -fsSL --connect-timeout "$NET_TIMEOUT" --retry 2 --retry-delay 1 -H "Authorization: Bearer $GITHUB_TOKEN" \
					-o "$2" -w '%{http_code}' "$1" >"$STAGE/dl.code" 2>"$STAGE/dl.err"
			else
				curl -fsSL --connect-timeout "$NET_TIMEOUT" --retry 2 --retry-delay 1 \
					-o "$2" -w '%{http_code}' "$1" >"$STAGE/dl.code" 2>"$STAGE/dl.err"
			fi
		else
			wget -q -T "$NET_TIMEOUT" -t 2 -O "$2" "$1" 2>"$STAGE/dl.err"
		fi
		;;
	esac
}

proxy_note() {
	_pn=${HTTPS_PROXY:-${https_proxy:-${ALL_PROXY:-${all_proxy:-}}}}
	[ -n "$_pn" ] && printf ' (through the proxy %s)' "$(printf '%s' "$_pn" | sed 's#^\([a-z0-9]*://\)*.*@#\1#')" # without its password
}

# net_fail LABEL WHAT URL RC: explain a failed download and exit.
net_fail() {
	_n_code=$(cat "$STAGE/dl.code" 2>/dev/null)
	_n_err=$(head -c 300 "$STAGE/dl.err" 2>/dev/null | tr '\n' ' ')
	_n_host=$(printf '%s' "$3" | sed 's#^[a-z]*://##; s#/.*##')
	case $3 in file://*)
		fail "$1" release-file-missing "$2" "There is no file at ${3#file://}. A file:// base must use the release layout <base>/v<version>/kild_<version>_linux_<arch>.tar.gz plus SHA256SUMS." \
			"Point --base-url at the directory holding v<version>/, or install one binary directly:" "sh install.sh --binary /path/to/kild$(again_flags binary)"
		;;
	esac
	case "$DL:$4:$_n_code" in
	*:22:404 | wget:8:*)
		fail "$1" release-not-found "$2" "$3 answered 404 Not Found. Either the version '$VERSION' was never released for linux/$ARCH or the base URL is wrong." \
			"Pick a version listed at https://github.com/$REPO/releases and pass it:" "sh install.sh --version <version>$(again_flags version)"
		;;
	*:22:403 | *:22:429)
		fail "$1" download-refused "$2" "$_n_host refused the request (HTTP $_n_code)$(proxy_note). A proxy or firewall may block it, or a rate limit applies." \
			"Retry in a few minutes, check the proxy, or download the release elsewhere and install it offline:" "sh install.sh --binary ./kild_<version>_linux_$ARCH.tar.gz$(again_flags binary)"
		;;
	curl:6:* | wget:4:*)
		_n_why="The name $_n_host could not be resolved$(proxy_note): no DNS, no internet, or a typo in --base-url."
		;;
	curl:7:*) _n_why="The connection to $_n_host was refused$(proxy_note): a firewall or a wrong --base-url." ;;
	curl:28:*) _n_why="The connection to $_n_host timed out after ${NET_TIMEOUT}s$(proxy_note): no internet route, or a firewall drops the traffic." ;;
	curl:35:* | curl:60:* | curl:51:* | curl:58:* | wget:5:*)
		_n_why="The TLS handshake with $_n_host failed$(proxy_note): an intercepting proxy, missing CA certificates, or a wrong clock (now: $(date -u +%Y-%m-%dT%H:%MZ))."
		;;
	*) _n_why="The download from $_n_host failed ($DL exit $4${_n_code:+, HTTP $_n_code})$(proxy_note): $_n_err" ;;
	esac
	fail "$1" network-unreachable "$2" "$_n_why" \
		"Behind a proxy, export it and rerun (curl and wget read it); with a firewall, allow $_n_host:443; offline, copy the release over and use --binary:" \
		"export HTTPS_PROXY=http://proxy.example:3128" "sh install.sh --binary ./kild_<version>_linux_$ARCH.tar.gz$(again_flags binary)"
}

# ------------------------------------------------------------- preflight -----
detect_os_arch() {
	CUR=host
	OS=${KILD_INSTALL_UNAME_S:-$(uname -s)}
	_m=${KILD_INSTALL_UNAME_M:-$(uname -m)}
	GOOS=linux
	_oa_who="Kild's server" _oa_sh=sh
	[ "$NODE" = 1 ] && _oa_who="A Kild node" _oa_sh="sh -s --$(same_flags)"
	case $OS in
	Linux) ;;
	Darwin) if [ "$CLI_MODE" = 1 ]; then GOOS=darwin; else fail host os-unsupported "$_oa_who needs Linux; this is macOS" "It manages Linux containers, cgroups and nftables, which macOS does not have." \
		"Install only the CLI here (it manages instances that run elsewhere), or run the server in a Linux VM (Lima: limactl start template://ubuntu):" \
		"curl -fsSL $SCRIPT_URL | sh -s -- --cli" "limactl shell default -- sh -c \"curl -fsSL $SCRIPT_URL | $_oa_sh\""; fi ;;
	MINGW* | MSYS* | CYGWIN* | Windows*)
		[ "$CLI_MODE" = 1 ] && fail host os-unsupported "This script installs the CLI on Linux and macOS; this is Windows" \
			"Windows has its own installer, which puts kild.exe in your user folder and on your PATH (no administrator)." \
			"Run this in PowerShell:" "irm ${SCRIPT_URL%.sh}.ps1 | iex"
		fail host os-unsupported "$_oa_who needs Linux; this is Windows" "It manages Linux containers, cgroups and nftables. Windows runs it inside WSL2." \
		"Install Ubuntu in WSL2 (PowerShell), enable systemd in it, then run the installer there:" "wsl --install -d Ubuntu" ;;
	*BSD | DragonFly | SunOS) fail host os-unsupported "$_oa_who needs Linux; this is $OS" "It relies on Linux cgroups v2, namespaces and nftables." \
		"Use a Linux VM (bhyve, or any cloud VM with Ubuntu/Debian) and run the installer there:" "curl -fsSL $SCRIPT_URL | $_oa_sh" ;;
	*) fail host os-unsupported "$_oa_who needs Linux; uname says '$OS'" "It relies on Linux cgroups v2, namespaces and nftables." \
		"Run the installer on a 64-bit Linux host (Ubuntu, Debian, Fedora, ...):" "curl -fsSL $SCRIPT_URL | $_oa_sh" ;;
	esac
	# A shell under Rosetta says x86_64 on Apple silicon.
	[ "$GOOS" = darwin ] && [ -z "${KILD_INSTALL_UNAME_M:-}" ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ] && _m=arm64
	case $_m in
	x86_64 | amd64) ARCH=amd64
		[ "$GOOS" = darwin ] && fail host arch-unsupported "Kild has no CLI for Intel Macs" "Its macOS builds are for Apple silicon only." \
			"Use the dashboard in your browser, which does the same, or install the CLI in a Linux VM (Lima: limactl start template://ubuntu):" "limactl shell default -- sh -c \"curl -fsSL $SCRIPT_URL | sh -s -- --cli\"" ;;
	aarch64 | arm64 | armv8*) ARCH=arm64 ;;
	riscv64) ARCH=riscv64 ;;
	i?86 | x86 | armv7* | armv6* | arm | armhf) fail host arch-unsupported "32-bit CPUs are not supported ($_m)" "Kild ships 64-bit builds only: amd64 and arm64 (riscv64 is experimental)." \
		"Use a 64-bit OS on this machine if the CPU allows it (check: grep -o -w lm /proc/cpuinfo | head -1), or another host." ;;
	*) fail host arch-unsupported "Unsupported CPU architecture: $_m" "Kild ships builds for amd64 and arm64 (riscv64 experimental) only." \
		"Run it on an amd64 or arm64 host, or build from source: GOOS=linux GOARCH=<arch> CGO_ENABLED=0 go build ./cmd/kild" ;;
	esac
}

# check_userland: a 64-bit kernel under a 32-bit system (Raspberry Pi OS has had both) passes uname, and
# its packages (containerd, runc) are 32-bit, so 64-bit containers fail much later. Byte 5 of an ELF file
# is its class: 1 for 32-bit, 2 for 64-bit. An install that is there is only told.
check_userland() {
	_cu=${KILD_INSTALL_ELF_CLASS:-$(od -An -tx1 -j4 -N1 /bin/sh 2>/dev/null | tr -d ' \n')}
	[ "$_cu" = 01 ] || return 0
	if [ -e "$BIN" ]; then
		warn host "This system is 32-bit on a 64-bit kernel ($_m): its containerd and runc cannot run 64-bit containers. Plan a move to a 64-bit system"
		return 0
	fi
	fail host userland-32bit "This system is 32-bit, on a 64-bit kernel ($_m)" \
		"The CPU and the kernel can run Kild, but the distribution's packages are 32-bit, and with them containerd and runc, which cannot run 64-bit containers." \
		"Install the 64-bit version of the distribution on this machine (Raspberry Pi OS: the 64-bit image), then run the installer again. To see what is installed:" "getconf LONG_BIT"
}

detect_distro() {
	_osr=${KILD_INSTALL_OS_RELEASE:-/etc/os-release}
	[ -f "$_osr" ] || _osr=/usr/lib/os-release
	D_ID='' D_LIKE='' D_NAME=''
	if [ -f "$_osr" ]; then
		D_ID=$(sed -n 's/^ID=//p' "$_osr" | tr -d '"' | head -n 1)
		D_LIKE=$(sed -n 's/^ID_LIKE=//p' "$_osr" | tr -d '"' | head -n 1)
		D_NAME=$(sed -n 's/^PRETTY_NAME=//p' "$_osr" | tr -d '"' | head -n 1)
	fi
	PKG=''
	KNOWN_DISTRO=0
	for _d in $D_ID $D_LIKE; do
		case $_d in
		debian | ubuntu | raspbian | linuxmint | pop) PKG=apt ;;
		fedora | rhel | centos | rocky | almalinux | amzn | ol) if have dnf || ! have yum; then PKG=dnf; else PKG=yum; fi ;;
		opensuse* | sles | suse) PKG=zypper ;;
		alpine) PKG=apk ;;
		arch | manjaro | endeavouros | artix) PKG=pacman ;;
		void) PKG=xbps ;;
		esac
		[ -n "$PKG" ] && KNOWN_DISTRO=1 && break
	done
	if [ -z "$PKG" ]; then
		for _p in apt-get:apt dnf:dnf yum:yum zypper:zypper apk:apk pacman:pacman xbps-install:xbps brew:brew; do
			if have "${_p%%:*}"; then PKG=${_p#*:} && break; fi
		done
	fi
	[ -z "$D_NAME" ] && D_NAME=${D_ID:-unknown Linux}
}

# pkg_cmd CMD…: the per-distro command that installs the packages for CMDs.
pkg_cmd() {
	_pk=''
	for _c in "$@"; do
		case "$PKG:$_c" in
		*:sha256sum | *:shasum) _c=coreutils ;;
		apt:useradd) _c=passwd ;;
		dnf:useradd | yum:useradd) _c=shadow-utils ;;
		*:useradd) _c=shadow ;;
		dnf:ss | yum:ss | dnf:ip | yum:ip) _c=iproute ;;
		*:ss | *:ip) _c=iproute2 ;;
		*:nft) _c=nftables ;;
		apt:newuidmap | apt:newgidmap) _c=uidmap ;;
		dnf:newuidmap | dnf:newgidmap | yum:newuidmap | yum:newgidmap) _c=shadow-utils ;;
		apk:newuidmap | apk:newgidmap) _c=shadow-uidmap ;;
		*:newuidmap | *:newgidmap) _c=shadow ;;
		*:awk) _c=gawk ;;
		apk:setpriv) ;; # its own package on Alpine
		*:setpriv | *:setsid) _c=util-linux ;;
		*:rc-service | *:rc-update | *:supervise-daemon) _c=openrc ;;
		*:sv | *:svlogd) _c=runit ;;
		esac
		case " $_pk " in *" $_c "*) ;; *) _pk="$_pk $_c" ;; esac
	done
	_pk=${_pk# }
	case $PKG in
	apt) printf 'sudo apt-get update && sudo apt-get install -y %s' "$_pk" ;;
	dnf) printf 'sudo dnf install -y %s' "$_pk" ;;
	yum) printf 'sudo yum install -y %s' "$_pk" ;;
	zypper) printf 'sudo zypper install -y %s' "$_pk" ;;
	apk) printf 'sudo apk add %s' "$_pk" ;;
	pacman) printf 'sudo pacman -S --needed --noconfirm %s' "$_pk" ;;
	xbps) printf 'sudo xbps-install -Sy %s' "$_pk" ;;
	brew) printf 'brew install %s' "$_pk" ;;
	*) printf 'install with your package manager: %s' "$_pk" ;;
	esac
}

# The test knobs force the answer both ways: 1 = yes, 0 = no, unset = detect.
is_wsl() {
	case ${KILD_INSTALL_WSL:-} in 1) return 0 ;; 0) return 1 ;; esac
	grep -qi microsoft /proc/sys/kernel/osrelease 2>/dev/null
}
is_container() {
	case ${KILD_INSTALL_CONTAINER:-} in 1) return 0 ;; 0) return 1 ;; esac
	[ -f /.dockerenv ] || [ -f /run/.containerenv ] && return 0
	have systemd-detect-virt && systemd-detect-virt -cq 2>/dev/null
}
has_systemd() {
	case ${KILD_INSTALL_NO_SYSTEMD:-} in 0) return 0 ;; esac
	! truthy "${KILD_INSTALL_NO_SYSTEMD:-}" && [ -d /run/systemd/system ] && have systemctl
}

# ------------------------------------------------------- init systems --------
# detect_init: the init system that runs this host. The same rules, in the
# same order, as core/initsys.Detect, which the server and `kild doctor` use.
detect_init() {
	if [ -n "${KILD_INSTALL_INIT:-}" ]; then
		printf '%s' "$KILD_INSTALL_INIT"
		return 0
	fi
	_di=$(cat /proc/1/comm 2>/dev/null)
	if has_systemd; then
		printf systemd
	elif [ -e /run/openrc/softlevel ]; then
		printf openrc
	elif [ "$_di" = runit ] || [ "$_di" = runsvdir ]; then
		printf runit
	elif [ "$_di" = init ] && [ -f /etc/inittab ] && [ -d /etc/init.d ]; then
		printf sysvinit
	else
		printf none
	fi
}
init_label() { case $INIT in openrc) printf OpenRC ;; runit) printf runit ;; sysvinit) printf SysVinit ;; none) printf none ;; *) printf systemd ;; esac; }

# init_paths: where $INIT keeps its service files (KILD_UNIT_DIR overrides),
# and for runit the directory runsvdir watches.
init_paths() {
	case $INIT in
	openrc | sysvinit) UNIT_DIR=${KILD_UNIT_DIR:-/etc/init.d} ;;
	runit)
		if [ -z "${KILD_UNIT_DIR:-}" ]; then
			UNIT_DIR=/etc/sv
			[ ! -d /etc/sv ] && [ -d /etc/runit/sv ] && UNIT_DIR=/etc/runit/sv # Artix
		fi
		SV_ACTIVE=${SV_ACTIVE:-${KILD_RUNIT_SVDIR:-${SVDIR:-}}}
		if [ -z "$SV_ACTIVE" ]; then
			SV_ACTIVE=/var/service # Void
			for _ip in /var/service /run/runit/service /etc/service; do
				[ -d "$_ip" ] && SV_ACTIVE=$_ip && break
			done
		fi
		;;
	esac
	# rc-service, sv and update-rc.d live in sbin, which a plain user's PATH may lack.
	case $INIT in openrc | runit | sysvinit) PATH=$PATH:/usr/local/sbin:/usr/sbin:/sbin ;; esac
	return 0
}

# find_setpriv: util-linux's setpriv, which can switch user. BusyBox has an
# applet of the same name without --reuid (Alpine's default), and OpenRC puts
# /bin first in a service's PATH, so the launcher gets the full path.
find_setpriv() {
	for _fs in "$(command -v setpriv 2>/dev/null)" /usr/bin/setpriv /bin/setpriv /usr/sbin/setpriv; do
		if [ -x "$_fs" ] && "$_fs" --help 2>&1 | grep -q -- --reuid; then
			SETPRIV=$_fs
			return 0
		fi
	done
	return 1
}

# quiet CMD…: run, keeping the init system's own chatter out of the output.
quiet() {
	if [ "$DRY" = 1 ]; then
		run "$@"
	else
		run "$@" >>"$STAGE/svc.log" 2>&1
	fi
}

# svc_file SVC: the file that says SVC is installed.
svc_file() {
	case $INIT in
	systemd) printf '%s' "$UNIT_DIR/$1.service" ;;
	runit) printf '%s' "$UNIT_DIR/$1/run" ;;
	*) printf '%s' "$UNIT_DIR/$1" ;;
	esac
}
# svc_active SVC: is it running? Without systemd: the pid its launcher wrote.
svc_active() {
	case $INIT in
	systemd) systemctl is-active --quiet "$1" 2>/dev/null ;;
	none) return 1 ;;
	*)
		_sa=$(cat "/run/$1.pid" 2>/dev/null)
		[ -n "$_sa" ] && [ "$(cat "/proc/$_sa/comm" 2>/dev/null)" = kild ]
		;;
	esac
}
# svc_ctl start|stop|restart SVC (core/initsys.Argv is the same table).
svc_ctl() {
	case $INIT in
	openrc) quiet rc-service "$2" "$1" ;;
	runit) quiet sv -w "$STOP_WAIT" "$1" "$SV_ACTIVE/$2" ;;
	sysvinit) quiet "$UNIT_DIR/$2" "$1" ;;
	*) run systemctl "$1" "$2" ;;
	esac
}
# svc_up SVC start|restart: bring it up. A runit service linked a moment ago
# is starting already; restarting it would only interrupt its first start.
svc_up() {
	case " $SV_LINKED " in *" $1 "*) return 0 ;; esac
	svc_ctl "$2" "$1"
}
# svc_enable SVC: start it at boot. runit starts it right away too.
svc_enable() {
	case $INIT in
	openrc) [ -e "/etc/runlevels/default/$1" ] || quiet rc-update add "$1" default ;;
	runit)
		if ! $SUDO test -e "$SV_ACTIVE/$1"; then
			run ln -s "$UNIT_DIR/$1" "$SV_ACTIVE/$1"
			SV_LINKED="$SV_LINKED $1"
		fi
		# runsvdir looks for new services every 5 s; sv needs its runsv.
		_se_i=0
		while [ "$DRY" = 0 ] && [ $_se_i -lt 10 ] && ! $SUDO test -e "$SV_ACTIVE/$1/supervise/ok"; do
			_se_i=$((_se_i + 1))
			sleep 1
		done
		;;
	sysvinit)
		if have update-rc.d; then
			quiet update-rc.d "$1" defaults
		elif have chkconfig; then
			quiet chkconfig --add "$1"
		else
			warn start "Cannot make $1 start at boot: neither update-rc.d nor chkconfig is installed"
			detail "It runs now. Link $UNIT_DIR/$1 into your runlevel directories (S and K links in /etc/rc?.d) the way your distribution does it."
		fi
		;;
	*) systemctl is-enabled --quiet "$1" 2>/dev/null || run systemctl enable --quiet "$1" ;;
	esac
}
# svc_remove SVC: stop it, forget it and delete its service file (not systemd).
svc_remove() {
	case $INIT in
	openrc)
		quiet rc-service "$1" stop
		[ -e "/etc/runlevels/default/$1" ] && quiet rc-update del "$1" default
		run rm -f "$UNIT_DIR/$1"
		;;
	runit)
		$SUDO test -e "$SV_ACTIVE/$1/supervise/ok" && quiet sv -w "$STOP_WAIT" force-stop "$SV_ACTIVE/$1"
		run rm -f "$SV_ACTIVE/$1"
		;;
	sysvinit)
		quiet "$UNIT_DIR/$1" stop
		if have update-rc.d; then quiet update-rc.d -f "$1" remove; elif have chkconfig; then quiet chkconfig --del "$1"; fi
		run rm -f "$UNIT_DIR/$1"
		;;
	esac
}
# svc_log SVC: the file its output goes to (not systemd: the journal).
svc_log() { case $INIT in runit) printf '%s' "$LOG_DIR/$1/current" ;; *) printf '%s' "$LOG_DIR/$1.log" ;; esac; }
# logs_cmd SVC N: the command that shows its last N log lines.
logs_cmd() {
	case $INIT in
	openrc | runit | sysvinit) printf 'sudo tail -n %s %s' "$2" "$(svc_log "$1")" ;;
	*) printf 'journalctl -u %s -n %s --no-pager' "$1" "$2" ;;
	esac
}
# svc_hint start|stop|restart|status|disable SVC: the command a person runs
# (the table of core/initsys.Hint).
svc_hint() {
	case $INIT:$1 in
	openrc:status) printf 'rc-service %s status' "$2" ;;
	openrc:disable) printf 'sudo rc-service %s stop; sudo rc-update del %s default' "$2" "$2" ;;
	openrc:*) printf 'sudo rc-service %s %s' "$2" "$1" ;;
	runit:start) printf 'sudo sv up %s' "$SV_ACTIVE/$2" ;;
	runit:stop) printf 'sudo sv down %s' "$SV_ACTIVE/$2" ;;
	runit:disable) printf 'sudo rm %s' "$SV_ACTIVE/$2" ;;
	runit:*) printf 'sudo sv %s %s' "$1" "$SV_ACTIVE/$2" ;;
	sysvinit:status) printf 'service %s status' "$2" ;;
	sysvinit:disable) printf 'sudo service %s stop; sudo update-rc.d %s remove' "$2" "$2" ;;
	sysvinit:*) printf 'sudo service %s %s' "$2" "$1" ;;
	*:status) printf 'systemctl status %s' "$2" ;;
	*:disable) printf 'sudo systemctl disable --now %s' "$2" ;;
	*) printf 'sudo systemctl %s %s' "$1" "$2" ;;
	esac
}

# put_changed FILE MODE <content: write FILE when it differs; notes the change.
put_changed() {
	cat >"$STAGE/new"
	$SUDO cmp -s "$STAGE/new" "$1" 2>/dev/null && return 0
	put "$1" "$2" <"$STAGE/new"
	_units_changed=1
}

# write_services KIND…: launchers, service files, settings files and log
# rotation for OpenRC, runit and SysVinit.
write_services() {
	_ws_dirs="$LIB_DIR $ETC_DIR $LOG_DIR"
	for _ws_k in "$@"; do
		[ "$INIT" = runit ] && _ws_dirs="$_ws_dirs $UNIT_DIR/$(svc_of "$_ws_k")/log"
	done
	# shellcheck disable=SC2086 # list of directories
	run mkdir -p $_ws_dirs
	for _ws_k in "$@"; do
		_ws_s=$(svc_of "$_ws_k")
		render_launcher "$_ws_k" >"$STAGE/unit"
		put_changed "$LIB_DIR/$_ws_s.run" 0755 <"$STAGE/unit"
		render_service "$_ws_k" >"$STAGE/unit"
		put_changed "$(svc_file "$_ws_s")" 0755 <"$STAGE/unit"
		if [ "$INIT" = runit ]; then
			render_runit "$_ws_k" log >"$STAGE/unit"
			put_changed "$UNIT_DIR/$_ws_s/log/run" 0755 <"$STAGE/unit"
		fi
		# Root only: a proxy URL or a token may hold a password.
		$SUDO test -e "$ETC_DIR/$_ws_s.env" || render_env_file "$_ws_s" | put "$ETC_DIR/$_ws_s.env" 0600
	done
	if [ "$INIT" != runit ] && [ -d "$PREFIX/etc/logrotate.d" ] && ! $SUDO test -e "$PREFIX/etc/logrotate.d/$NAME"; then
		render_logrotate | put "$PREFIX/etc/logrotate.d/$NAME" 0644
	fi
	return 0
}

check_host() {
	detect_distro
	# --init auto asks the host; a named init system is taken at its word.
	_ch_auto=0
	if [ "$INIT" = auto ]; then
		_ch_auto=1
		INIT=$(detect_init)
	fi
	init_paths
	SYSTEMD_V=''
	has_systemd && SYSTEMD_V=$(systemctl --version 2>/dev/null | awk 'NR==1{print $2}')
	CG=v2
	if [ "${KILD_INSTALL_CGROUP:-}" = v1 ] || [ ! -f /sys/fs/cgroup/cgroup.controllers ]; then CG=v1; fi
	_h="Linux $ARCH $DOT $D_NAME"
	[ -n "$SYSTEMD_V" ] && _h="$_h $DOT systemd $SYSTEMD_V"
	case $INIT in openrc | runit | sysvinit) _h="$_h $DOT $(init_label)" ;; esac
	[ "$CG" = v2 ] && _h="$_h $DOT cgroup v2"
	is_wsl && _h="$_h $DOT WSL"
	ok host "$_h"
	check_userland
	if [ "$ARCH" = riscv64 ]; then
		warn host "riscv64 is experimental: built and tested under emulation, not on a real machine"
		detail "Containers, Dockerfile builds and HTTPS work. gVisor, microVMs, Railpack builds and Deno functions have no riscv64 build and stay off; in some releases logs, metrics and image scanning do too. The whole list: kild doctor --group host"
	fi
	if [ "$KNOWN_DISTRO" = 0 ]; then
		warn host "Unknown distribution (${D_ID:-no /etc/os-release}): continuing, but package hints may be wrong"
	fi
	if { [ "$_ch_auto" = 1 ] && [ "$INIT" = none ]; } || { [ "$INIT" = systemd ] && [ -z "$SYSTEMD_V" ]; }; then
		if [ "$_ch_auto" = 0 ]; then
			fail host systemd-missing "--init systemd was given, but systemd is not running on this host" \
				"/run/systemd/system is missing or systemctl is not installed, so the units could not be started." \
				"Let the installer detect the init system (systemd, OpenRC, runit or SysVinit):" "sh install.sh --init auto$(again_flags init)"
		elif is_wsl; then
			fail host systemd-missing "systemd is not running in this WSL distro" \
				"Kild runs as two services of the init system, and WSL starts systemd only when /etc/wsl.conf asks for it." \
				"Enable it, restart WSL from Windows (PowerShell), then rerun the installer:" \
				"printf '[boot]\\nsystemd=true\\n' | sudo tee -a /etc/wsl.conf" "wsl --shutdown"
		elif is_container; then
			fail host systemd-missing "No init system is running (this looks like a container)" \
				"Kild installs services for systemd, OpenRC, runit or SysVinit; containers usually run none of them." \
				"Install only the binary and its data directory, then run Kild in the foreground:" "sh install.sh --init none$(again_flags init)"
		else
			fail host systemd-missing "No init system that Kild can install services for was found" \
				"Kild knows systemd, OpenRC, runit and SysVinit. Here /run/systemd/system and /run/openrc/softlevel are missing and PID 1 is '$(cat /proc/1/comm 2>/dev/null)', so another init (s6, dinit) is in charge." \
				"If one of the four does run your services, name it. Otherwise install the binary only and supervise 'kild server' and 'kild agent' with your init system:" \
				"sh install.sh --init openrc$(again_flags init)   # or runit, sysvinit" "sh install.sh --init none$(again_flags init)"
		fi
	fi
	if [ "$_ch_auto" = 0 ] && [ "$INIT" != none ] && [ "$INIT" != systemd ] && [ "$(detect_init)" != "$INIT" ]; then
		warn host "--init $INIT was given, but this host looks like it runs '$(detect_init)': writing $(init_label) services as asked"
	fi
	case $INIT in runit) _ch_dir=$SV_ACTIVE ;; openrc | sysvinit) _ch_dir=$UNIT_DIR ;; *) _ch_dir='' ;; esac
	if [ -n "$_ch_dir" ] && [ ! -d "$_ch_dir" ]; then
		if [ "$INIT" = runit ]; then
			fail host init-dir-missing "runit's service directory was not found ($_ch_dir)" \
				"runsvdir runs the services linked into one directory: /var/service on Void, /run/runit/service on Artix, /etc/service on Debian. None of them exists here." \
				"Name the directory your runsvdir watches (see it with: ps -o args= -C runsvdir), then rerun:" "KILD_RUNIT_SVDIR=/path/to/service sh install.sh --init runit$(again_flags init)"
		fi
		fail host init-dir-missing "$(init_label)'s service directory $_ch_dir does not exist" \
			"$(init_label) keeps its services there, so it does not seem to be installed on this host." \
			"Let the installer detect the init system, or name the directory it should write to:" "sh install.sh --init auto$(again_flags init)" "KILD_UNIT_DIR=/path/to/init.d sh install.sh --init $INIT$(again_flags init)"
	fi
	if [ "$CG" = v1 ]; then
		warn host "cgroup v2 is not mounted: container limits and metrics will not work"
		if is_container; then
			detail "Inside a container the host decides this. Run Kild on the host or a VM with cgroup v2."
		elif [ "$INIT" = openrc ]; then
			detail "Enable the unified hierarchy: set rc_cgroup_mode=\"unified\" in /etc/rc.conf and start the cgroups service at boot, then reboot:"
			cmdl "sudo sed -i 's/^#*rc_cgroup_mode=.*/rc_cgroup_mode=\"unified\"/' /etc/rc.conf && sudo rc-update add cgroups sysinit"
		elif [ "$INIT" = runit ] || [ "$INIT" = sysvinit ]; then
			detail "Mount cgroup v2 alone on /sys/fs/cgroup: boot the kernel with cgroup_no_v1=all (on Void, also set CGROUP_MODE=unified in /etc/rc.conf), then reboot."
		else
			detail "Enable the unified hierarchy: add systemd.unified_cgroup_hierarchy=1 to GRUB_CMDLINE_LINUX in /etc/default/grub, then regenerate the config and reboot:"
			cmdl "sudo update-grub   # Fedora/RHEL: sudo grub2-mkconfig -o /boot/grub2/grub.cfg"
		fi
	fi
}

need_root() {
	CUR=root
	_r_uid=$(id -u)
	if [ "$_r_uid" = 0 ]; then
		SUDO=''
		return
	fi
	if [ "$DRY" = 1 ]; then
		warn root "Not root: the dry run only reads; the real run needs root or sudo"
		SUDO=''
		return
	fi
	_r_again="curl -fsSL $SCRIPT_URL | sudo sh -s --$(again_flags)"
	if have sudo; then
		if sudo -n true 2>/dev/null; then
			SUDO=sudo
			ok root "Using sudo for changes (installs under /usr/local, /etc and $DATA_DIR)"
			return
		fi
		if { true </dev/tty; } 2>/dev/null && ! truthy "${KILD_INSTALL_NO_TTY:-}"; then
			info root "Root is needed to install the services; sudo will ask for your password"
			if sudo -v; then
				SUDO=sudo
				ok root "sudo works"
				return
			fi
			fail root sudo-denied "sudo did not grant root" "The password was wrong or $(id -un) is not allowed to use sudo." \
				"Rerun as root, or ask an admin to add you to the sudo group:" "su -c 'sh install.sh$(again_flags)'" "$_r_again"
		fi
		fail root sudo-needs-terminal "Not running as root, and sudo needs a password but there is no terminal to ask on" \
			"The installer writes service files and starts services. sudo -n failed and stdin/tty are not interactive." \
			"Run it as root (or with a passwordless sudo rule) from an interactive shell:" "$_r_again"
	fi
	if have doas && doas -n true 2>/dev/null; then
		SUDO=doas
		ok root "Using doas for changes"
		return
	fi
	fail root not-root "Not running as root and sudo is not installed" \
		"The installer writes service files and starts services, which needs root." \
		"Rerun as root (su asks for the root password):" "su -c 'sh install.sh$(again_flags)'" "curl -fsSL $SCRIPT_URL | su -c 'sh -s --$(again_flags)'"
}

check_deps() {
	CUR=deps
	_missing=''
	DL=''
	if have curl; then DL=curl; elif have wget; then DL=wget; else _missing="curl"; fi
	have sha256sum || have shasum || _missing="$_missing sha256sum"
	_tar=0
	if [ -z "$BINARY" ]; then _tar=1; else case $BINARY in *.tar.gz | *.tgz) _tar=1 ;; esac; fi
	if [ "$_tar" = 1 ]; then
		have tar || _missing="$_missing tar"
		have gzip || _missing="$_missing gzip"
	fi
	for _c in awk sed grep mktemp df; do have "$_c" || _missing="$_missing $_c"; done
	if [ "$NO_SYSTEMD" = 0 ] && [ "$UNINSTALL" = 0 ] && [ "$CLI_MODE" = 0 ] && [ "$NODE" = 0 ] && ! id "$SVC_USER" >/dev/null 2>&1; then
		have useradd || _missing="$_missing useradd"
	fi
	# What the services of the other init systems run with (D194).
	_init_need='' _dep_init=''
	if [ "$UNINSTALL" = 0 ] && [ "$CLI_MODE" = 0 ]; then
		case $INIT in
		openrc) _init_need="rc-service rc-update supervise-daemon" ;;
		runit) _init_need="sv svlogd" ;;
		sysvinit) _init_need="setsid" ;;
		esac
	fi
	if [ -n "$_init_need" ]; then
		for _c in $_init_need; do have "$_c" || _missing="$_missing $_c"; done
		_dep_init=" The $(init_label) services also need $(printf '%s' "$_init_need" | sed 's/ /, /g')."
		if [ "$NODE" = 0 ]; then # the agent stays root
			find_setpriv || _missing="$_missing setpriv"
			_dep_init=" The $(init_label) services also need $(printf '%s' "$_init_need" | sed 's/ /, /g'), and setpriv from util-linux to run the server without root (BusyBox's setpriv cannot switch user)."
		fi
	fi
	_missing=${_missing# }
	if [ -n "$_missing" ]; then
		# shellcheck disable=SC2086 # word splitting of the command list is intended
		print_error deps missing-deps "Missing commands: $_missing" \
			"The installer needs curl (or wget) to download and health-check, sha256sum to verify, tar and gzip to unpack, and useradd to create the service user.$_dep_init" \
			"Install them, then rerun:" "$(pkg_cmd $_missing)"
		# shellcheck disable=SC2086 # word list
		if [ -z "${DEPS_FIXED:-}" ] && pkg_fix deps $_missing; then
			DEPS_FIXED=1
			check_deps
			return
		fi
		exit 1
	fi
	_d="$DL $DOT $(if have sha256sum; then printf sha256sum; else printf shasum; fi)"
	[ "$_tar" = 1 ] && _d="$_d $DOT tar $DOT gzip"
	if have cosign; then _d="$_d $DOT cosign"; fi
	ok deps "$_d"
	[ "$CLI_MODE" = 1 ] && return 0 # the rest is for the server
	# net/bridge needs these; the server itself does not, so only warn.
	_netmiss=''
	for _c in ip nft; do have "$_c" || _netmiss="$_netmiss $_c"; done
	if [ -n "$_netmiss" ]; then
		warn deps "Missing${_netmiss}: Kild installs, but the network bridge component (container networking) will not start"
		detail "Install them (now or later, then restart $MAIN):"
		# shellcheck disable=SC2086 # word list
		cmdl "$(pkg_cmd $_netmiss)"
		# shellcheck disable=SC2086 # word list
		pkg_fix deps $_netmiss
	fi
	[ "$NODE" = 1 ] && return 0 # its agent is root, and gives builds what these are for
	# Rootless BuildKit (builds) needs these; again only a warning.
	_bmiss=''
	for _c in newuidmap newgidmap; do have "$_c" || _bmiss="$_bmiss $_c"; done
	if [ -n "$_bmiss" ]; then
		warn deps "Missing${_bmiss}: Kild installs, but builds (rootless BuildKit) will fail"
		detail "Install them (now or later):"
		# shellcheck disable=SC2086 # word list
		cmdl "$(pkg_cmd $_bmiss)"
		# shellcheck disable=SC2086 # word list
		pkg_fix deps $_bmiss
	fi
	_aa=${KILD_INSTALL_USERNS_RESTRICT:-$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)}
	if [ "$_aa" = 1 ]; then
		warn deps "AppArmor blocks unprivileged user namespaces (Ubuntu 23.10+ default): builds (rootless BuildKit) will fail"
		detail "Allow them (moby/buildkit docs/rootless.md), now and after reboots:"
		_aa_fix="echo 'kernel.apparmor_restrict_unprivileged_userns=0' | sudo tee /etc/sysctl.d/60-kild-userns.conf && sudo sysctl --system"
		cmdl "$_aa_fix"
		# ask, not safe: it relaxes a security default, so --yes never does it.
		if fixit deps ask "$_aa_fix"; then
			if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" = 1 ]; then
				warn deps "AppArmor still blocks unprivileged user namespaces: builds will fail until it allows them"
			else
				ok deps "AppArmor allows unprivileged user namespaces (rootless builds work)"
			fi
		fi
	fi
}

check_resources() {
	CUR=disk
	_cr_what="The binary, database, build cache and images live under $DATA_DIR." _cr_disk=", pick a bigger disk with --data-dir, or lower the floor:"
	_cr_need="The server, the agent and one build" _cr_for="builds and images"
	if [ "$NODE" = 1 ]; then
		_cr_what="Images live in containerd's directory, usually /var/lib/containerd, and sandbox files and snapshots under $DATA_DIR." _cr_disk=", or lower the floor:"
		_cr_need="The agent, containerd and one sandbox" _cr_for="images and sandboxes"
	fi
	_dir=$DATA_DIR
	while [ ! -d "$_dir" ]; do _dir=$(dirname "$_dir"); done
	_free=$(disk_free "$_dir")
	if [ -n "$_free" ]; then
		if [ "$_free" -lt "$MIN_DISK_MB" ]; then
			# The cleanup commands for this host: the journal, then the package cache.
			set --
			have journalctl && set -- "sudo journalctl --vacuum-size=200M"
			case $PKG in
			apt) set -- "$@" "sudo apt-get clean" ;;
			dnf | yum) set -- "$@" "sudo $PKG clean all" ;;
			zypper) set -- "$@" "sudo zypper clean --all" ;;
			pacman) set -- "$@" "sudo pacman -Sc --noconfirm" ;;
			esac
			print_error disk low-disk "Only $(human_mb "$_free") free on $_dir; Kild needs at least $(human_mb "$MIN_DISK_MB")" \
				"$_cr_what" \
				"Free space (see what is big: du -xh $_dir | sort -h | tail)$_cr_disk" \
				"$@" "KILD_INSTALL_MIN_DISK_MB=512 sh install.sh$(again_flags)"
			# ask, not safe: it deletes old logs and cached packages.
			fixit disk ask "$@" || exit 1
			_free=$(disk_free "$_dir")
			[ "${_free:-0}" -ge "$MIN_DISK_MB" ] ||
				fail disk low-disk "Still only $(human_mb "${_free:-0}") free on $_dir after the cleanup; Kild needs $(human_mb "$MIN_DISK_MB")" \
					"$_cr_what" \
					"Free more space (see what is big: du -xh $_dir | sort -h | tail)$_cr_disk" \
					"KILD_INSTALL_MIN_DISK_MB=512 sh install.sh$(again_flags)"
		fi
		if [ "$_free" -lt "$REC_DISK_MB" ]; then
			warn disk "$(human_mb "$_free") free on $_dir; $(human_mb "$REC_DISK_MB")+ is recommended for $_cr_for"
		else
			ok disk "$(human_mb "$_free") free on $_dir"
		fi
	fi
	CUR=mem
	_mem=$(awk '/^MemTotal:/{print int($2/1024)}' /proc/meminfo 2>/dev/null)
	_swap=$(awk '/^SwapTotal:/{print int($2/1024)}' /proc/meminfo 2>/dev/null)
	if [ -n "$_mem" ]; then
		_swapfix="sudo fallocate -l 2G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab"
		if [ "$_mem" -lt "$MIN_MEM_MB" ]; then
			fail mem low-memory "Only $(human_mb "$_mem") of RAM; Kild needs at least $(human_mb "$MIN_MEM_MB")" \
				"$_cr_need need that much to run without being killed by the kernel." \
				"Use a bigger machine, or add swap (it helps builds, not speed) and lower the floor:" "$_swapfix" "KILD_INSTALL_MIN_MEM_MB=256 sh install.sh$(again_flags)"
		elif [ "$_mem" -lt "$REC_MEM_MB" ]; then
			warn mem "$(human_mb "$_mem") RAM, ${_swap:-0} MB swap; $(human_mb "$REC_MEM_MB")+ is recommended"
			if [ "${_swap:-0}" = 0 ]; then
				detail "No swap: programs are killed when memory runs out. Add 2 GB of swap:"
				cmdl "$_swapfix"
				# Not offered where it cannot work or could clobber a file: WSL and
				# containers get swap from outside, and an existing /swapfile is someone's.
				if ! is_wsl && ! is_container && [ ! -e /swapfile ] && fixit mem ask "$_swapfix"; then
					ok mem "$(awk '/^SwapTotal:/{print int($2/1024)}' /proc/meminfo) MB swap now (kept after reboots in /etc/fstab)"
				fi
			fi
		else
			ok mem "$(human_mb "$_mem") RAM $DOT ${_swap:-0} MB swap"
		fi
	fi
}

disk_free() { df -Pk "$1" 2>/dev/null | awk 'NR==2{print int($4/1024)}'; }

# port_user PORT: "name pid" of the listener, "? ?" when unknown, empty when free.
port_user() {
	_pu=$($SUDO ss -ltnpH "( sport = :$1 )" 2>/dev/null | head -n 1)
	[ -z "$_pu" ] && return 0
	_pu_n=$(printf '%s' "$_pu" | sed -n 's/.*users:(("\([^"]*\)",pid=\([0-9]*\).*/\1 \2/p')
	printf '%s' "${_pu_n:-? ?}"
}

check_ports() {
	CUR=ports
	if ! have ss; then
		warn ports "Cannot check ports (ss from iproute2 is missing): $(pkg_cmd ss)"
		pkg_fix ports ss || return
	fi
	_pt=$(port_user "$PORT")
	if [ -n "$_pt" ]; then
		_pt_name=${_pt% *} _pt_pid=${_pt#* }
		# Our own running server holds it on a rerun or upgrade: fine.
		if [ "$_pt_name" = kild ] && svc_active "$NAME"; then
			ok ports "$PORT is served by the running $NAME"
		else
			_pt_free=$PORT
			_pt_i=0
			while [ $_pt_i -lt 50 ]; do
				_pt_free=$((_pt_free + 1)) _pt_i=$((_pt_i + 1))
				[ -z "$(port_user $_pt_free)" ] && break
			done
			_pt_who="another program"
			[ "$_pt_name" != '?' ] && _pt_who="$_pt_name (pid $_pt_pid)"
			if ! given port && can_prompt && confirm ports "Port $PORT is used by $_pt_who. Use $_pt_free instead?" n; then
				PORT=$_pt_free
				ok ports "Using port $PORT"
			else
				fail ports port-in-use "Port $PORT is already used by $_pt_who" \
					"Kild's dashboard and API listen on one TCP port, and two programs cannot share it." \
					"Pick a free port (the next free one is $_pt_free), or stop the other program:" "sh install.sh --port $_pt_free$(again_flags port)"
			fi
		fi
	else
		ok ports "$PORT is free"
	fi
	for _pp in $WARN_PORTS; do
		_pw=$(port_user "$_pp")
		[ -z "$_pw" ] && continue
		_pw_name=${_pw% *} _pw_pid=${_pw#* }
		[ "$_pw_name" = kild ] && continue
		_pw_unit=''
		[ "$_pw_pid" != '?' ] && _pw_unit=$(ps -o unit= -p "$_pw_pid" 2>/dev/null | sed 's/ //g; s/\.service$//')
		case $_pw_unit in '' | *.scope | -*) _pw_unit=$_pw_name ;; esac
		warn ports "Port $_pp is used by $_pw_name${_pw_pid:+ (pid $_pw_pid)}: Kild's router cannot serve HTTPS until it is free"
		detail "Kild works without it (dashboard on :$PORT). To let Kild route your apps, stop the other web server:"
		cmdl "$(svc_hint disable "$_pw_unit")"
		# risky: it stops a web server that may be serving sites; default no, never --yes.
		if fixit ports risky "$(svc_hint disable "$_pw_unit")"; then
			if [ -z "$(port_user "$_pp")" ]; then
				ok ports "Port $_pp is free now"
			else
				warn ports "Port $_pp is still in use: another unit or a socket holds it (see: sudo ss -ltnp 'sport = :$_pp')"
			fi
		fi
	done
}

check_net() {
	CUR=net
	case $BASE_URL in file://*) return 0 ;; esac
	_np_out=''
	if [ "$DL" = curl ]; then
		_np_out=$(curl -sS -o /dev/null -I --connect-timeout "$NET_TIMEOUT" --max-time $((NET_TIMEOUT * 2)) -w '%{http_code} %{time_total}' "$BASE_URL/" 2>"$STAGE/dl.err")
		_np_rc=$?
		_np_code=${_np_out% *}
		if [ "$_np_code" = 000 ] || [ -z "$_np_code" ]; then
			printf '' >"$STAGE/dl.code"
			net_fail net "Cannot reach the release server" "$BASE_URL" "$_np_rc"
		fi
		_np_ms=$(printf '%s' "${_np_out#* }" | awk '{printf "%d", $1*1000}')
		ok net "$(printf '%s' "$BASE_URL" | sed 's#^[a-z]*://##; s#/.*##') reachable ($_np_ms ms)$(proxy_note)"
	else
		wget -q --spider -T "$NET_TIMEOUT" -t 1 "$BASE_URL/" 2>"$STAGE/dl.err"
		_np_rc=$?
		# 8 = the server answered with an error status: it is reachable.
		if [ "$_np_rc" != 0 ] && [ "$_np_rc" != 8 ]; then
			net_fail net "Cannot reach the release server" "$BASE_URL" "$_np_rc"
		fi
		ok net "$(printf '%s' "$BASE_URL" | sed 's#^[a-z]*://##; s#/.*##') reachable$(proxy_note)"
	fi
}

# ---------------------------------------------------------- fetch/verify -----
# older A B: is version A older than B? A prerelease is older than its release (sort: ~ is).
older() { [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sed 's/-/~/' | sort -V 2>/dev/null | head -n 1 | sed 's/~/-/')" = "$1" ]; }
resolve_version() {
	CUR=fetch
	_rv_st=''
	[ "$VERSION" != latest ] && return 0
	if [ "$BASE_URL" = "$GITHUB_BASE_URL" ] && [ "$CHANNEL" = stable ]; then
		# The /releases/latest page redirects to /releases/tag/v<version>: no API, no rate limit.
		_rv_url=https://github.com/$REPO/releases/latest
		: >"$STAGE/dl.code"
		if [ "$DL" = curl ]; then
			_rv_loc=$(curl -fsSIL -o /dev/null --connect-timeout "$NET_TIMEOUT" -w '%{url_effective}' "$_rv_url" 2>"$STAGE/dl.err") ||
				net_fail fetch "Cannot find the latest kild release" "$_rv_url" $?
		else
			_rv_loc=$(wget -S --spider -T "$NET_TIMEOUT" -t 2 "$_rv_url" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1)
			[ -n "$_rv_loc" ] || { wget -q --spider -T "$NET_TIMEOUT" "$_rv_url" 2>"$STAGE/dl.err"; net_fail fetch "Cannot find the latest kild release" "$_rv_url" 4; }
		fi
		case $_rv_loc in */tag/v[0-9]*) VERSION=${_rv_loc##*/tag/} ;; *) VERSION='' ;; esac # not a release of its parts (f-wasm-v…)
	elif [ "$BASE_URL" = "$GITHUB_BASE_URL" ]; then
		_rv_url="$API_URL?per_page=30"
		if ! download "$_rv_url" "$STAGE/latest.json"; then
			_rv_rc=$?
			case "$(cat "$STAGE/dl.code" 2>/dev/null)" in
			403 | 429)
				fail fetch github-rate-limited "GitHub refused to say which version is latest (rate limit)" \
					"Anonymous GitHub API calls are limited to 60 per hour per IP address, and this address used them up (shared NAT, CI)." \
					"Name the version (see https://github.com/$REPO/releases), or use a token:" "sh install.sh --version <version>$(again_flags version)" "GITHUB_TOKEN=<token> sh install.sh$(again_flags)"
				;;
			esac
			net_fail fetch "Cannot find the latest kild release" "$_rv_url" "$_rv_rc"
		fi
		_rv_pat='-nightly'
		[ "$CHANNEL" = beta ] && _rv_pat='-beta\|-rc'
		sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' "$STAGE/latest.json" >"$STAGE/tags"
		VERSION=$(grep -e "$_rv_pat" "$STAGE/tags" | head -n 1)
		_rv_st=$(grep -x 'v[0-9.]*' "$STAGE/tags" | head -n 1)
	else
		if [ "$CHANNEL" != stable ] && download "$BASE_URL/stable.txt" "$STAGE/stable.txt"; then
			_rv_st=$(head -n 1 "$STAGE/stable.txt" | tr -d ' \r')
		fi
		if download "$BASE_URL/$CHANNEL.txt" "$STAGE/latest.txt"; then
			VERSION=$(head -n 1 "$STAGE/latest.txt" | tr -d ' \r')
		else
			_rv_rc=$?
			[ -n "$_rv_st" ] || net_fail fetch "Cannot find the latest kild release" "$BASE_URL/$CHANNEL.txt" "$_rv_rc"
			VERSION=''
		fi
	fi
	# A channel takes stable releases too, as the updater does: the last beta is older than
	# its release, and a mirror need not have every channel.
	VERSION=${VERSION#v} _rv_st=${_rv_st#v}
	if [ -n "$_rv_st" ] && { [ -z "$VERSION" ] || older "$VERSION" "$_rv_st"; }; then VERSION=$_rv_st; fi
	# Only a channel or a version that somebody names goes back to an older one.
	case $OLD_VER in
	[0-9]*) if [ -n "$VERSION" ] && ! given channel && older "$VERSION" "$OLD_VER"; then VERSION=$OLD_VER; fi ;;
	esac
	if [ -z "$VERSION" ]; then
		fail fetch no-release "No $CHANNEL release of kild was found" "The release list had no tag for the $CHANNEL channel." \
			"Pick a version from https://github.com/$REPO/releases:" "sh install.sh --version <version>$(again_flags version)"
	fi
}

# verify_sums FILE NAME SUMS: check FILE (published as NAME) against SUMS.
verify_sums() {
	_vs_want=$(awk -v f="$2" '$2==f || $2=="*"f {print $1; exit}' "$3")
	if [ -z "$_vs_want" ]; then
		fail verify checksum-missing "$(basename "$3") has no line for $2" \
			"The checksum list does not belong to this file (wrong version or a renamed file)." \
			"Use the SHA256SUMS published with the same release, or pass the hash:" "sh install.sh --sha256 <sha256>$(again_flags sha256)"
	fi
	verify_hash "$1" "$_vs_want" "$2"
}

# verify_hash FILE WANT NAME
verify_hash() {
	_vh_got=$(sha256_of "$1")
	if [ "$_vh_got" != "$2" ]; then
		[ -z "$BINARY" ] && rm -f "$1"
		fail verify checksum-mismatch "Checksum mismatch for $3: the file is not what was published" \
			"Expected sha256 $2, got $_vh_got. A truncated or corrupted download, a proxy rewriting traffic, or tampering. The download was deleted." \
			"Rerun the installer. If it fails again, verify by hand and report it:" \
			"curl -fsSLO $BASE_URL/v$VERSION/$3 && curl -fsSLO $BASE_URL/v$VERSION/SHA256SUMS && sha256sum --ignore-missing -c SHA256SUMS"
	fi
	VERIFIED=$_vh_got
}

# verify_sig DIR: cosign keyless check of DIR/SHA256SUMS.
verify_sig() {
	CUR=sign
	_vg=$1
	if [ -f "$_vg/SHA256SUMS.sigstore.json" ]; then
		set -- --bundle "$_vg/SHA256SUMS.sigstore.json"
	elif [ -f "$_vg/SHA256SUMS.sig" ] && [ -f "$_vg/SHA256SUMS.pem" ]; then
		set -- --certificate "$_vg/SHA256SUMS.pem" --signature "$_vg/SHA256SUMS.sig"
	else
		set --
	fi
	if [ $# = 0 ]; then
		if [ "$REQUIRE_SIG" = 1 ]; then
			fail sign signature-missing "No signature published next to SHA256SUMS" "--require-signature needs SHA256SUMS.sigstore.json (or .sig + .pem) from the release." \
				"Use an official release, or drop the requirement:" "sh install.sh --version <signed version>$(again_flags version)"
		fi
		warn sign "Not signed: no SHA256SUMS.sigstore.json next to the checksums (checksum still verified)"
		return 0
	fi
	if ! have cosign; then
		if [ "$REQUIRE_SIG" = 1 ]; then
			fail sign cosign-missing "cosign is not installed, so the signature cannot be checked" "--require-signature (or KILD_REQUIRE_SIGNATURE=1) asks for a verified cosign signature." \
				"Install cosign, then rerun:" "https://docs.sigstore.dev/cosign/system_config/installation/"
		fi
		warn sign "Signature not checked: cosign is not installed (checksum verified; add --require-signature to insist)"
		return 0
	fi
	if cosign verify-blob "$@" \
		--certificate-identity-regexp "$COSIGN_IDENTITY" --certificate-oidc-issuer "$COSIGN_ISSUER" \
		"$_vg/SHA256SUMS" >"$STAGE/cosign.log" 2>&1; then
		ok sign "Signature verified (cosign, GitHub Actions release workflow)"
	else
		fail sign signature-invalid "The cosign signature of SHA256SUMS does not verify" \
			"$(tail -n 1 "$STAGE/cosign.log") The checksums were not signed by Kild's release workflow, or they were changed after signing." \
			"Do not install this file. Download the release again from https://github.com/$REPO/releases and rerun; report it if it repeats."
	fi
}

# fetch_release: download + verify into $STAGE/x/kild.
fetch_release() {
	CUR=fetch
	_fr_dir=$BASE_URL/v$VERSION
	_fr_tar=kild_${VERSION}_linux_$ARCH.tar.gz
	[ "$CLI_MODE" = 1 ] && _fr_tar=kild-cli_${VERSION}_${GOOS}_$ARCH.tar.gz
	if [ "$DRY" = 1 ]; then
		info fetch "would download $_fr_dir/$_fr_tar and SHA256SUMS, verify, unpack"
		return 0
	fi
	mkdir -p "$STAGE/rel" "$STAGE/x"
	spin fetch "Downloading $_fr_tar" download "$_fr_dir/$_fr_tar" "$STAGE/rel/$_fr_tar" ||
		net_fail fetch "Could not download kild $VERSION" "$_fr_dir/$_fr_tar" $?
	download "$_fr_dir/SHA256SUMS" "$STAGE/rel/SHA256SUMS" || net_fail fetch "Could not download SHA256SUMS" "$_fr_dir/SHA256SUMS" $?
	for _fr_s in sigstore.json sig pem; do
		download "$_fr_dir/SHA256SUMS.$_fr_s" "$STAGE/rel/SHA256SUMS.$_fr_s" || rm -f "$STAGE/rel/SHA256SUMS.$_fr_s"
	done
	_fr_size=$(wc -c <"$STAGE/rel/$_fr_tar" | awk '{printf "%.1f MB", $1/1048576}')
	ok fetch "$_fr_tar ($_fr_size)"
	CUR=verify
	verify_sums "$STAGE/rel/$_fr_tar" "$_fr_tar" "$STAGE/rel/SHA256SUMS"
	ok verify "sha256 $(printf '%s' "$VERIFIED" | cut -c1-16)... matches SHA256SUMS"
	verify_sig "$STAGE/rel"
	unpack "$STAGE/rel/$_fr_tar"
}

unpack() {
	if ! tar -xzf "$1" -C "$STAGE/x" 2>"$STAGE/tar.err"; then
		fail fetch unpack-failed "Could not unpack $(basename "$1")" "$(head -n 1 "$STAGE/tar.err") The archive is damaged or not a .tar.gz." \
			"Download it again; if you passed --binary, check that the file is the release archive."
	fi
	NEW_FILE=$STAGE/x/kild
	[ -f "$NEW_FILE" ] || NEW_FILE=$(find "$STAGE/x" -type f -name kild | head -n 1)
	if [ -z "$NEW_FILE" ] || [ ! -f "$NEW_FILE" ]; then
		fail fetch unpack-failed "$(basename "$1") has no kild binary inside" "The archive layout is not the release layout (kild at the root of the archive)." \
			"Use the kild_<version>_linux_<arch>.tar.gz file from the release."
	fi
}

# use_local_binary: --binary PATH (a kild binary or a release tarball).
use_local_binary() {
	CUR=fetch
	if [ ! -f "$BINARY" ]; then
		fail fetch binary-missing "No file at $BINARY" "--binary must point to a kild binary or a kild_<version>_linux_<arch>.tar.gz." \
			"Check the path (it is resolved from the current directory):" "ls -l $BINARY"
	fi
	CUR=verify
	_lb_sums=$(dirname "$BINARY")/SHA256SUMS
	if [ -n "$SHA256" ]; then
		verify_hash "$BINARY" "$SHA256" "$(basename "$BINARY")"
		ok verify "sha256 matches --sha256"
	elif [ -f "$_lb_sums" ]; then
		verify_sums "$BINARY" "$(basename "$BINARY")" "$_lb_sums"
		ok verify "sha256 matches $(basename "$_lb_sums") next to it"
		verify_sig "$(dirname "$BINARY")"
	else
		[ "$REQUIRE_SIG" = 1 ] && fail verify signature-missing "Cannot verify $BINARY" "--require-signature needs a SHA256SUMS (+ .sig/.pem) next to the file." \
			"Put the release's SHA256SUMS and SHA256SUMS.sigstore.json next to it, or pass --sha256."
		warn verify "Not verified: no SHA256SUMS next to $(basename "$BINARY") and no --sha256 (you vouch for this file)"
	fi
	case $BINARY in
	*.tar.gz | *.tgz) mkdir -p "$STAGE/x" && unpack "$BINARY" ;;
	*) NEW_FILE=$BINARY ;;
	esac
	ok fetch "Using local file $BINARY"
}

# check_runs FILE: the binary starts on this machine and reports its version.
check_runs() {
	_cr_out=$("$1" version 2>&1)
	_cr_rc=$?
	if [ $_cr_rc != 0 ]; then
		case $_cr_out in
		*"Exec format"* | *"exec format"* | *"cannot execute binary"* | *"Syntax error"*)
			_cr_why="It is built for another CPU or OS (this host is linux/$ARCH): $(printf '%s' "$_cr_out" | head -n 1)"
			;;
		*"ermission denied"*) _cr_why="It cannot be executed here, likely because $(dirname "$1") is mounted noexec: $_cr_out" ;;
		*) _cr_why="'kild version' exited with $_cr_rc: $(printf '%s' "$_cr_out" | head -n 2 | tr '\n' ' ')" ;;
		esac
		fail binary binary-broken "The new kild binary does not run" "$_cr_why" \
			"Use the build for linux/$ARCH (kild_<version>_linux_$ARCH.tar.gz). With noexec /tmp, set TMPDIR to a dir that allows exec:" "TMPDIR=/var/tmp sh install.sh$(again_flags)"
	fi
}

# ---------------------------------------------------------------- health -----
http_get() {
	if [ "$DL" = curl ]; then curl -fsS --max-time 2 -o "$2" "$1" 2>/dev/null; else wget -q -T 2 -t 1 -O "$2" "$1" 2>/dev/null; fi
}
# healthy: the server answers its health check; on a node its agent answers.
healthy() {
	if [ "$NODE" = 1 ]; then
		agent_status
		return
	fi
	http_get "http://127.0.0.1:$PORT/v1/health" "$STAGE/health.json" && grep -q '"status": *"ok"' "$STAGE/health.json"
}
# wait_health: 0 healthy, 1 timeout, 2 the unit failed/keeps restarting.
wait_health() {
	_wh_end=$(($(date +%s) + HEALTH_TIMEOUT))
	while :; do
		healthy && return 0
		if [ "$INIT" = systemd ]; then
			[ "$(systemctl is-active "$MAIN" 2>/dev/null)" = failed ] && return 2
			_wh_n=$(systemctl show -p NRestarts --value "$MAIN" 2>/dev/null)
			[ "${_wh_n:-0}" -ge 2 ] 2>/dev/null && return 2
		fi
		[ "$(date +%s)" -ge "$_wh_end" ] && return 1
		sleep 1
	done
}
health_version() { sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$STAGE/health.json" | sed 's/+.*//'; }

show_journal() {
	detail "Last log lines of $MAIN:"
	if [ "$INIT" = systemd ]; then
		$SUDO journalctl -u "$MAIN" -n 12 --no-pager -o cat 2>/dev/null
	else
		$SUDO tail -n 12 "$(svc_log "$MAIN")" 2>/dev/null
	fi | while IFS= read -r _sj; do
		printf '           %s%s%s\n' "$DIM" "$(printf '%s' "$_sj" | cut -c1-$((W - 12)))" "$RST"
	done
}

# ----------------------------------------------------------------- subids ---
# Rootless BuildKit maps a build's users into the service user's subordinate
# ID range (/etc/subuid, /etc/subgid; read by newuidmap/newgidmap).

# subid_has FILE USER: USER (by name or uid) already has a range in FILE.
subid_has() {
	_sh_uid=$(id -u "$2" 2>/dev/null)
	awk -F: -v u="$2" -v id="${_sh_uid:--1}" '$1 == u || $1 == id { f = 1 } END { exit !f }' "$1" 2>/dev/null
}
# subid_next: the first ID >= 100000 past every range in both files, so the
# new range overlaps none of them.
subid_next() {
	cat /etc/subuid /etc/subgid 2>/dev/null | awk -F: 'BEGIN { m = 100000 }
		NF >= 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ { e = $2 + $3; if (e > m) m = e }
		END { printf "%.0f\n", m }'
}
usermod_subids() { usermod --help 2>&1 | grep -q -- --add-subuids; }
# subid_edit add|del FILE LINE: for usermod without --add/--del-subuids (old
# shadow-utils, busybox). In place, so the file keeps its owner and mode.
# shortcut: serialised by our own flock only, not shadow's /etc/subuid.lock;
# fine for an installer run, upgrade if something else edits these files concurrently.
subid_edit() {
	if [ "$DRY" = 1 ]; then
		printf '%s%6s%s %s%s would %s%s "%s" in %s\n' "$DIM" "$CUR" "$RST" "$DIM" "$G_INFO" "$1" "$RST" "$3" "$2"
		return 0
	fi
	# shellcheck disable=SC2016 # the script is for sh -c, its $1..$3 are its own
	_ed='if [ "$1" = add ]; then printf "%s\n" "$3" >>"$2"; else { grep -vxF -- "$3" "$2" || [ $? = 1 ]; } >"$2.kild-tmp" && cat "$2.kild-tmp" >"$2" && rm -f "$2.kild-tmp"; fi'
	_ed_lock=/run/lock
	[ -d "$_ed_lock" ] || _ed_lock=/tmp
	if have flock; then
		$SUDO flock "$_ed_lock/kild-subid.lock" sh -c "$_ed" sh "$@"
	else
		$SUDO sh -c "$_ed" sh "$@"
	fi
}

# subid_ensure: give the service user a range in each file that lacks one.
subid_ensure() {
	CUR=subid
	_se_u=0 _se_g=0
	subid_has /etc/subuid "$SVC_USER" || _se_u=1
	subid_has /etc/subgid "$SVC_USER" || _se_g=1
	if [ "$_se_u$_se_g" = 00 ]; then
		ok subid "$SVC_USER has subordinate UID/GID ranges (rootless builds)"
		return 0
	fi
	_se_s=$(subid_next)
	_se_r=$_se_s-$(awk -v s="$_se_s" -v c="$SUBID_COUNT" 'BEGIN { printf "%.0f", s + c - 1 }')
	: >"$STAGE/subid.err"
	if usermod_subids; then
		set --
		[ "$_se_u" = 1 ] && set -- "$@" --add-subuids "$_se_r"
		[ "$_se_g" = 1 ] && set -- "$@" --add-subgids "$_se_r"
		run usermod "$@" "$SVC_USER" 2>"$STAGE/subid.err"
		_se_rc=$?
	else
		_se_rc=0
		[ "$_se_u" = 1 ] && { subid_edit add /etc/subuid "$SVC_USER:$_se_s:$SUBID_COUNT" 2>>"$STAGE/subid.err" || _se_rc=1; }
		[ "$_se_g" = 1 ] && { subid_edit add /etc/subgid "$SVC_USER:$_se_s:$SUBID_COUNT" 2>>"$STAGE/subid.err" || _se_rc=1; }
	fi
	if [ "$_se_rc" != 0 ]; then
		print_error subid subid-failed "Could not give $SVC_USER a subordinate UID/GID range" \
			"$(head -c 300 "$STAGE/subid.err" | tr '\n' ' ')Rootless BuildKit maps each build's users into this range; without it every build fails (the dashboard and deploys of ready images still work)." \
			"Add it by hand (any free $SUBID_COUNT-wide range), then restart $NAME:" "sudo usermod --add-subuids $_se_r --add-subgids $_se_r $SVC_USER"
		return 0
	fi
	[ "$_se_u" = 1 ] && SUBUID_RANGE=$_se_r
	[ "$_se_g" = 1 ] && SUBGID_RANGE=$_se_r
	ok subid "Gave $SVC_USER subordinate IDs $_se_r ($SUBID_COUNT, for rootless builds)"
}

# subid_remove: undo only the ranges this installer recorded in .install-state.
subid_remove() {
	for _sr in "uid:${SUBUID_RANGE:-}" "gid:${SUBGID_RANGE:-}"; do
		_sr_k=${_sr%%:*} _sr_r=${_sr#*:}
		[ -z "$_sr_r" ] && continue
		_sr_s=${_sr_r%-*}
		_sr_line="$SVC_USER:$_sr_s:$((${_sr_r#*-} - _sr_s + 1))"
		grep -qxF -- "$_sr_line" "/etc/sub$_sr_k" 2>/dev/null || continue
		if usermod_subids; then
			run usermod "--del-sub${_sr_k}s" "$_sr_r" "$SVC_USER"
		else
			subid_edit del "/etc/sub$_sr_k" "$_sr_line"
		fi
		ok remove "Removed the sub${_sr_k} range $_sr_r of $SVC_USER (added by the installer)"
	done
	SUBUID_RANGE='' SUBGID_RANGE=''
}

# ---------------------------------------------------------- docker forward ---
has_docker() { have docker || [ -S /var/run/docker.sock ] || systemctl cat docker.service >/dev/null 2>&1; }
forward_drops() { $SUDO "$IPT" -S FORWARD 2>/dev/null | grep -q -- '^-P FORWARD DROP'; }

# docker_forward: on a Docker host with FORWARD DROP, install $FWD (asks first).
docker_forward() {
	CUR=docker
	if [ "$INIT" != systemd ]; then
		# The fix is a unit tied to docker.service, which only systemd can run.
		if [ "$DOCKER_FWD" != 0 ] && has_docker && have "$IPT" && forward_drops; then
			warn docker "Docker's FORWARD policy is DROP: Kild containers will have no internet until Kild's bridges are allowed through"
			detail "Under systemd the installer adds a unit for this; $(init_label) has no equivalent. Add the three rules yourself, and again whenever Docker restarts:"
			cmdl "sudo $IPT -I $FWD_CHAIN -i $FWD_MATCH -j ACCEPT"
			cmdl "sudo $IPT -I $FWD_CHAIN -o $FWD_MATCH -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"
			cmdl "sudo $IPT -I $FWD_CHAIN -i $FWD_MESH -j ACCEPT"
		fi
		return 0
	fi
	_df_unit=$UNIT_DIR/$FWD.service
	_df_want=0
	_df_have=0
	$SUDO test -f "$_df_unit" && _df_have=1
	if [ "$_df_have" = 1 ] && [ "$DOCKER_FWD" != 0 ]; then
		_df_want=1
	elif has_docker && have "$IPT" && forward_drops; then
		case $DOCKER_FWD in
		1) _df_want=1 ;;
		0) [ "$_df_have" = 0 ] && info docker "Docker's FORWARD policy is DROP; not adding the Kild rules (--no-docker-forward): container egress will be dropped" ;;
		*)
			if [ "$YES" = 1 ]; then
				_df_want=1
			elif can_prompt; then
				info docker "Docker sets the firewall's FORWARD policy to DROP, which also drops your Kild containers' internet traffic."
				if confirm docker "Add three rules to $FWD_CHAIN so Kild's bridges get through?" y; then _df_want=1; else DOCKER_FWD=0; fi
			else
				warn docker "Docker's FORWARD policy is DROP: Kild containers will have no internet until Kild's bridges are allowed through"
				detail "Rerun with the fix (three $FWD_CHAIN rules, kept by $FWD.service), or keep it off with --no-docker-forward:"
				cmdl "sh install.sh --docker-forward$(same_flags)"
			fi
			;;
		esac
	fi
	if [ "$_df_want" = 0 ]; then
		if [ "$_df_have" = 1 ]; then
			run systemctl disable --now --quiet "$FWD"
			run rm -f "$_df_unit"
			run systemctl daemon-reload
			ok docker "Removed $FWD.service and its $FWD_CHAIN rules (--no-docker-forward)"
		fi
		return 0
	fi
	render_fwd_unit >"$STAGE/fwd.unit"
	_df_changed=0
	if ! $SUDO cmp -s "$STAGE/fwd.unit" "$_df_unit" 2>/dev/null; then
		put "$_df_unit" 0644 <"$STAGE/fwd.unit"
		run systemctl daemon-reload
		_df_changed=1
	fi
	systemctl is-enabled --quiet "$FWD" 2>/dev/null || run systemctl enable --quiet "$FWD"
	if [ "$_df_changed" = 1 ] && [ "$_df_have" = 1 ]; then
		# Old rules out (ExecStop of the previous unit), new ones in.
		run systemctl restart "$FWD"
	else
		run systemctl start "$FWD"
	fi
	_df_rc=$?
	if [ "$_df_rc" != 0 ]; then
		warn docker "$FWD.service could not apply the $FWD_CHAIN rules (is Docker running?): container egress may be dropped"
		cmdl "journalctl -u $FWD -n 20 --no-pager"
		return 0
	fi
	ok docker "Kild's bridges ($FWD_MATCH) pass Docker's FORWARD DROP ($FWD.service)"
}

# ----------------------------------------------------------------- extras ----
# Optional add-ons, only with --with (never asked): today Tailscale, which n/ts
# and e/ts use (D109). A failed extra never fails the install: Kild is fine
# without it, and the warning says how to retry.
with_has() { case ",$WITH," in *",$1,"*) return 0 ;; esac; return 1; }

# ts_field KEY CMD…: the first "KEY": "value" in CMD's JSON output.
ts_field() {
	_tf_k=$1
	shift
	"$@" 2>/dev/null | sed -n "s/^[[:space:]]*\"$_tf_k\": *\"\([^\"]*\)\".*/\1/p" | head -n 1
}
ts_version() { tailscale version 2>/dev/null | head -n 1; }
ts_install() { run sh "$STAGE/tailscale-install.sh" >"$STAGE/tailscale.log" 2>&1; }
# ts_svc: the service tailscaled is here. Alpine's package calls it tailscale.
ts_svc() { if [ "$INIT" = openrc ] && [ -e "$UNIT_DIR/tailscale" ]; then printf tailscale; else printf tailscaled; fi; }
# ts_start: tailscaled runs now and after a restart; why not is in $STAGE/ts.err.
ts_start() {
	: >"$STAGE/ts.err"
	if has_systemd; then
		systemctl is-active --quiet tailscaled 2>/dev/null || run systemctl enable --now --quiet tailscaled 2>"$STAGE/ts.err"
		return
	fi
	[ -z "$(ts_field BackendState tailscale status --json)" ] || return 0
	case $INIT in
	openrc | runit | sysvinit)
		if [ ! -e "$UNIT_DIR/$(ts_svc)" ]; then
			echo "there is no service for it in $UNIT_DIR" >"$STAGE/ts.err"
			return 1
		fi
		svc_enable "$(ts_svc)"
		svc_ctl start "$(ts_svc)" || { tail -n 3 "$STAGE/svc.log" >"$STAGE/ts.err" && return 1; }
		;;
	*)
		echo "it does not run, and nothing on this machine starts services" >"$STAGE/ts.err"
		return 1
		;;
	esac
}
# ts_start_cmd: what a person runs to start it, now and after a restart.
ts_start_cmd() {
	_tc=$(ts_svc)
	if has_systemd; then
		printf 'sudo systemctl enable --now tailscaled'
		return
	elif [ "$INIT" = none ] || [ ! -e "$UNIT_DIR/$_tc" ]; then
		printf "sudo sh -c 'tailscaled >/var/log/tailscaled.log 2>&1 &'"
		return
	fi
	case $INIT in
	openrc) printf 'sudo rc-update add %s default && ' "$_tc" ;;
	runit)
		if ! $SUDO test -e "$SV_ACTIVE/$_tc"; then # runsvdir starts it then, within 5 s
			printf 'sudo ln -s %s %s && sleep 6' "$UNIT_DIR/$_tc" "$SV_ACTIVE/"
			return
		fi
		;;
	sysvinit) if have update-rc.d; then printf 'sudo update-rc.d %s defaults && ' "$_tc"; elif have chkconfig; then printf 'sudo chkconfig --add %s && ' "$_tc"; fi ;;
	esac
	svc_hint start "$_tc"
}
# ts_why_cmd: what shows why it does not run.
ts_why_cmd() { if has_systemd; then printf 'journalctl -u tailscaled -n 30 --no-pager'; else ts_start_cmd; fi; }

# extra_tailscale USER: install Tailscale if missing, start it, make USER its operator.
extra_tailscale() {
	CUR=extras
	_ts_op=$1
	if have tailscale; then
		ok extras "Tailscale $(ts_version) is installed"
	elif [ "$DRY" = 1 ]; then
		info extras "would install Tailscale with its official script ($TS_SCRIPT_URL)"
	elif is_container && [ ! -c /dev/net/tun ]; then
		warn extras "Not installing Tailscale: this container has no /dev/net/tun, which tailscaled needs (Kild is fine without it)"
		detail "Install Tailscale on the host instead, or give the container the TUN device and NET_ADMIN (docker run --device /dev/net/tun --cap-add NET_ADMIN), then rerun:"
		cmdl "sh install.sh --with tailscale$(same_flags)"
		return 0
	else
		if ! download "$TS_SCRIPT_URL" "$STAGE/tailscale-install.sh"; then
			warn extras "Could not download Tailscale's installer from $TS_SCRIPT_URL: Kild is installed, Tailscale is not"
			detail "No internet, or a proxy or firewall blocks tailscale.com$(proxy_note) ($(head -c 160 "$STAGE/dl.err" 2>/dev/null | tr '\n' ' ')). Fix the connection and rerun (or install Tailscale your own way, https://tailscale.com/download/linux, then rerun):"
			cmdl "sh install.sh --with tailscale$(same_flags)"
			return 0
		fi
		if ! spin extras "Installing Tailscale with its official script" ts_install; then
			warn extras "Tailscale's own installer failed: Kild is installed, Tailscale is not"
			tail -n 6 "$STAGE/tailscale.log" 2>/dev/null | while IFS= read -r _ts_l; do detail "$_ts_l"; done
			detail "It supports most distributions and amd64/arm64 (https://tailscale.com/download/linux). Fix what it says, or install Tailscale by hand, then rerun:"
			cmdl "sh install.sh --with tailscale$(same_flags)"
			return 0
		fi
		ok extras "Installed Tailscale $(ts_version)"
	fi
	if [ "$DRY" = 1 ]; then
		info extras "would start tailscaled and make $_ts_op its operator"
		return 0
	fi
	if ! ts_start; then
		warn extras "tailscaled did not start: $(head -c 200 "$STAGE/ts.err" | tr '\n' ' ')"
		cmdl "$(ts_why_cmd)"
		return 0
	fi
	_ts_state=$(ts_field BackendState tailscale status --json)
	if [ "$(ts_field OperatorUser $SUDO tailscale debug prefs)" = "$_ts_op" ]; then
		ok extras "$_ts_op is Tailscale's operator, so Kild can manage it without root"
	elif [ "$_ts_state" = Running ]; then
		if run tailscale set --operator="$_ts_op" 2>"$STAGE/ts.err"; then
			ok extras "Made $_ts_op Tailscale's operator, so Kild can manage it without root"
		else
			warn extras "Could not make $_ts_op Tailscale's operator: $(head -c 200 "$STAGE/ts.err" | tr '\n' ' ')"
			detail "Until it is, n/ts cannot publish anything. Run:"
			cmdl "sudo tailscale set --operator=$_ts_op"
		fi
	fi
	if [ "$_ts_state" = Running ]; then
		ok extras "On the tailnet as $(ts_field DNSName tailscale status --json | sed 's/\.$//')"
	else
		# tailscale up takes --operator too: one command logs in and stores it
		# (set --operator alone fails with "profiles access denied" before a login).
		TS_NEXT="sudo tailscale up --operator=$_ts_op"
		warn extras "Tailscale is installed but not logged in${_ts_state:+ ($_ts_state)}: log in to finish"
		cmdl "$TS_NEXT"
		# live: it prints a login link and waits for the browser, so it needs the terminal.
		if fixit extras live "$TS_NEXT" && [ "$(ts_field BackendState tailscale status --json)" = Running ]; then
			TS_NEXT=''
			ok extras "On the tailnet as $(ts_field DNSName tailscale status --json | sed 's/\.$//')"
		fi
	fi
	detail "For HTTPS names and Funnel, turn on MagicDNS and HTTPS Certificates in the admin console: https://login.tailscale.com/admin/dns"
}

# uninstall_tailscale: hand back the operator; remove Tailscale only when named in --with.
uninstall_tailscale() {
	have tailscale || return 0
	CUR=extras
	if [ "$(ts_field OperatorUser $SUDO tailscale debug prefs)" = "$SVC_USER" ]; then
		run tailscale set --operator= 2>/dev/null && ok extras "$SVC_USER is no longer Tailscale's operator"
	fi
	if ! with_has tailscale; then
		info extras "Tailscale stays installed (to remove it too: sh install.sh --uninstall --with tailscale$(same_flags))"
		return 0
	fi
	if [ "$YES" = 0 ]; then
		if ! can_prompt; then
			warn extras "Kept Tailscale: removing it needs a confirmation, and there is no terminal"
			cmdl "sh install.sh --uninstall --with tailscale --yes$(same_flags)"
			return 0
		fi
		confirm extras "Also remove Tailscale? If you reach this host over Tailscale (SSH), you lose that connection" n ||
			{ info extras "Kept Tailscale"; return 0; }
	fi
	detect_distro
	case $PKG in
	apt) set -- apt-get remove -y tailscale ;;
	dnf | yum | zypper) set -- "$PKG" remove -y tailscale ;;
	apk) set -- apk del tailscale ;;
	pacman) set -- pacman -R --noconfirm tailscale ;;
	*)
		warn extras "Kept Tailscale: no known package manager here, so remove it the way you installed it"
		return 0
		;;
	esac
	if run "$@" >"$STAGE/ts.err" 2>&1; then
		ok extras "Removed Tailscale"
	else
		warn extras "Could not remove Tailscale: $(tail -n 2 "$STAGE/ts.err" | tr '\n' ' ')"
		cmdl "sudo $*"
	fi
}

# units_systemd: the units step of install_flow under systemd.
units_systemd() {
	render_server_unit >"$STAGE/server.unit"
	if ! $SUDO cmp -s "$STAGE/server.unit" "$UNIT_DIR/$NAME.service" 2>/dev/null; then
		put "$UNIT_DIR/$NAME.service" 0644 <"$STAGE/server.unit"
		_units_changed=1
	fi
	if [ "$_agent" = 1 ]; then
		render_agent_unit >"$STAGE/agent.unit"
		if ! $SUDO cmp -s "$STAGE/agent.unit" "$UNIT_DIR/$AGENT.service" 2>/dev/null; then
			put "$UNIT_DIR/$AGENT.service" 0644 <"$STAGE/agent.unit"
			_units_changed=1
		fi
	fi
	if [ "$_upd" = 1 ]; then
		render_update_unit >"$STAGE/update.unit"
		render_update_path_unit >"$STAGE/update.path"
		for _uf in update.unit:$UPD.service update.path:$UPD.path; do
			if ! $SUDO cmp -s "$STAGE/${_uf%%:*}" "$UNIT_DIR/${_uf#*:}" 2>/dev/null; then
				put "$UNIT_DIR/${_uf#*:}" 0644 <"$STAGE/${_uf%%:*}"
				_units_changed=1
			fi
		done
	fi
	[ "$_units_changed" = 1 ] && run systemctl daemon-reload
	_ul="$NAME.service"
	[ "$_agent" = 1 ] && _ul="$_ul, $AGENT.service"
	if [ "$_units_changed" = 1 ]; then ok units "Wrote $_ul in $UNIT_DIR"; else ok units "$_ul unchanged"; fi
	if [ "$_agent" = 0 ] && [ "$NO_AGENT" = 0 ]; then
		warn units "Agent unit skipped: this kild has no 'agent' command yet (containers need it)"
		detail "Once a kild with the agent is installed, rerun the installer with --agent and it adds $AGENT.service."
	fi
	$SUDO test -f "$MASTER_KEY_FILE" && info units "Master key comes from $MASTER_KEY_FILE (LoadCredential)"
	if [ "$_upd" = 1 ]; then
		if run systemctl enable --now --quiet "$UPD.path" 2>/dev/null; then
			ok units "One-click updates on ($UPD.path)"
		else
			warn units "$UPD.path did not start: the dashboard cannot start updates (sudo kild update still works)"
			cmdl "systemctl status $UPD.path --no-pager"
		fi
	fi
}

# units_other: the same step for OpenRC, runit and SysVinit (D194).
units_other() {
	set -- server
	[ "$_agent" = 1 ] && set -- "$@" agent
	[ "$_upd" = 1 ] && set -- "$@" update
	write_services "$@"
	_ul=$NAME
	[ "$_agent" = 1 ] && _ul="$_ul, $AGENT"
	if [ "$_units_changed" = 1 ]; then
		ok units "Wrote the $(init_label) services $_ul in $UNIT_DIR (launchers in $LIB_DIR)"
	else
		ok units "$(init_label) services $_ul unchanged"
	fi
	if [ "$_agent" = 0 ] && [ "$NO_AGENT" = 0 ]; then
		warn units "Agent service skipped: this kild has no 'agent' command yet (containers need it)"
		detail "Once a kild with the agent is installed, rerun the installer with --agent and it adds the $AGENT service."
	fi
	$SUDO test -f "$MASTER_KEY_FILE" && info units "Master key comes from $MASTER_KEY_FILE (the server gets a private copy in /run/$NAME-server)"
	if [ "$_upd" = 1 ]; then
		# The watcher that hands the dashboard's update requests to root.
		svc_enable "$UPD"
		_uo_verb=start
		if [ "$_changed_bin" = 1 ] || [ "$_units_changed" = 1 ]; then _uo_verb=restart; fi
		if svc_up "$UPD" "$_uo_verb"; then
			ok units "One-click updates on (the $UPD service watches $DATA_DIR/update)"
		else
			warn units "$UPD did not start: the dashboard cannot start updates (sudo kild update still works)"
			cmdl "$(logs_cmd "$UPD" 20)"
		fi
	fi
	return 0
}

# ----------------------------------------------------------------- install ---
# get_binary: what is installed here, and the wanted kild, downloaded and
# checked, in $NEW_FILE. Sets _skip_fetch, _changed_bin and _upgrade.
get_binary() {
	OLD_VER='' OLD_SHA='' NEW_VER='' NEW_SHA='' NEW_FILE='' USER_CREATED=0
	SUBUID_RANGE=$(state_range subuid_range)
	SUBGID_RANGE=$(state_range subgid_range)
	if [ -x "$BIN" ]; then
		OLD_VER=$(version_of "$BIN")
		OLD_SHA=$(sha256_of "$BIN")
	fi
	_st_step=$(state_get step)
	_st_sha=$(state_get binary_sha256)
	USER_CREATED=$(state_get user_created)
	USER_CREATED=${USER_CREATED:-0}
	CUR=state
	case $_st_step in
	'' | done) ;;
	uninstalled) info state "Reusing the data kept by an earlier --uninstall in $DATA_DIR" ;;
	*) warn state "A previous run stopped during '$_st_step' ($(state_get updated), version $(state_get version)): finishing it now" ;;
	esac

	# Same version, binary intact, nothing forced: skip the download entirely.
	_skip_fetch=0
	if [ -z "$BINARY" ] && [ "$FORCE" = 0 ] && [ -n "$OLD_VER" ] && [ "$VERSION" = "$OLD_VER" ] && [ "$_st_sha" = "$OLD_SHA" ]; then
		_skip_fetch=1
	fi
	if [ -n "$_st_sha" ] && [ -n "$OLD_SHA" ] && [ "$_st_sha" != "$OLD_SHA" ]; then
		warn state "$BIN changed since it was installed (sha256 differs): reinstalling it"
	fi

	if [ "$_skip_fetch" = 1 ]; then
		NEW_VER=$OLD_VER NEW_SHA=$OLD_SHA
		ok fetch "kild $OLD_VER is installed and its binary matches the recorded sha256: no download"
	elif [ -n "$BINARY" ]; then
		use_local_binary
	else
		check_net
		resolve_version
		if [ "$FORCE" = 0 ] && [ "$VERSION" = "$OLD_VER" ] && [ "$_st_sha" = "$OLD_SHA" ] && [ -n "$OLD_SHA" ]; then
			_skip_fetch=1
			NEW_VER=$OLD_VER NEW_SHA=$OLD_SHA
			ok fetch "kild $OLD_VER (latest $CHANNEL) is installed and its binary matches: no download"
		else
			fetch_release
		fi
	fi
	if [ "$_skip_fetch" = 0 ] && [ "$DRY" = 0 ]; then
		CUR=binary
		check_runs "$NEW_FILE"
		NEW_VER=$(version_of "$NEW_FILE")
		NEW_SHA=$(sha256_of "$NEW_FILE")
		if [ -z "$BINARY" ] && [ "$NEW_VER" != "$VERSION" ]; then
			warn binary "The release says $VERSION but the binary reports $NEW_VER"
		fi
	fi
	[ "$DRY" = 1 ] && [ -z "$NEW_VER" ] && NEW_VER=$VERSION

	_changed_bin=0
	[ "$NEW_SHA" != "$OLD_SHA" ] || [ "$FORCE" = 1 ] && [ "$_skip_fetch" = 0 ] && _changed_bin=1
	[ "$DRY" = 1 ] && [ "$_skip_fetch" = 0 ] && _changed_bin=1
	_upgrade=0
	[ "$_changed_bin" = 1 ] && [ -n "$OLD_VER" ] && _upgrade=1
	return 0
}

# swap_binary: the binary step. The one before stays as kild.previous.
swap_binary() {
	step binary
	if [ "$_changed_bin" = 1 ]; then
		if [ "$DRY" = 1 ]; then
			run install -m 0755 "kild-$NEW_VER" "$BIN"
		else
			if ! { run cp "$NEW_FILE" "$BIN_DIR/.kild.new" && run chmod 0755 "$BIN_DIR/.kild.new" && run chown 0:0 "$BIN_DIR/.kild.new"; }; then
				fail binary install-failed "Could not write the new binary to $BIN_DIR" "Copying it failed: a read-only filesystem or a full disk." \
					"Check free space and that the directory is writable, then rerun:" "df -h $BIN_DIR && sudo touch $BIN_DIR/.kild-test && sudo rm $BIN_DIR/.kild-test"
			fi
			check_runs "$BIN_DIR/.kild.new"
			if [ -n "$OLD_VER" ]; then
				run cp -p "$BIN" "$BIN_DIR/.kild.previous.new" && run mv -f "$BIN_DIR/.kild.previous.new" "$BIN_DIR/kild.previous"
			fi
			run mv -f "$BIN_DIR/.kild.new" "$BIN"
		fi
		if [ -n "$OLD_VER" ]; then
			ok binary "$BIN is kild $NEW_VER (previous kept as kild.previous)"
		else
			ok binary "$BIN is kild $NEW_VER"
		fi
	else
		ok binary "$BIN is kild $NEW_VER (unchanged)"
	fi
}

install_flow() {
	get_binary
	# Plan, and one confirmation when someone is at the terminal.
	rail
	CUR=plan
	if [ "$_upgrade" = 1 ] && [ "$OLD_VER" != "$NEW_VER" ]; then
		info plan "Upgrade kild $OLD_VER -> $NEW_VER (database snapshot first, automatic rollback)"
		if older "$NEW_VER" "$OLD_VER"; then
			warn plan "This is a downgrade: an older kild may not read a newer database (a snapshot is taken first)"
		fi
	elif [ "$_changed_bin" = 1 ] && [ -n "$OLD_VER" ]; then
		info plan "Reinstall kild $NEW_VER"
	elif [ "$_changed_bin" = 1 ]; then
		info plan "Install kild $NEW_VER to $BIN"
	else
		info plan "kild $NEW_VER is installed: check the files, units and service, fix what is off"
	fi
	if [ "$INIT" = systemd ]; then
		info plan "data $DATA_DIR $DOT port $PORT $DOT user $SVC_USER $DOT unit $NAME"
	elif [ "$NO_SYSTEMD" = 0 ]; then
		info plan "data $DATA_DIR $DOT port $PORT $DOT user $SVC_USER $DOT $(init_label) service $NAME"
	else
		info plan "data $DATA_DIR $DOT no services (--init none)"
	fi
	if [ "$DRY" = 0 ] && can_prompt; then
		confirm plan "Continue?" y || { info plan "Cancelled; nothing was changed"; exit 0; }
	fi
	rail

	# user -------------------------------------------------------------------
	step user
	if [ "$NO_SYSTEMD" = 0 ]; then
		if id "$SVC_USER" >/dev/null 2>&1; then
			ok user "$SVC_USER exists"
		else
			_nl=/usr/sbin/nologin
			[ -x "$_nl" ] || _nl=/sbin/nologin
			[ -x "$_nl" ] || _nl=/bin/false
			if ! run useradd --system --user-group --home-dir "$DATA_DIR" --no-create-home --shell "$_nl" "$SVC_USER" 2>"$STAGE/useradd.err"; then
				fail user useradd-failed "Could not create the service user $SVC_USER" "$(cat "$STAGE/useradd.err")" \
					"Create it yourself, or pass an existing user:" "sudo useradd --system --user-group --no-create-home --shell $_nl $SVC_USER" "sh install.sh --user <existing user>"
			fi
			USER_CREATED=1
			ok user "Created system user $SVC_USER (no login, no home)"
		fi
		subid_ensure
	fi

	# files ------------------------------------------------------------------
	step dirs
	CUR=files
	_owner=root:root
	[ "$NO_SYSTEMD" = 0 ] && _owner=$SVC_USER:$SVC_USER
	_mk=''
	for _dd in "$BIN_DIR" "$DATA_DIR"; do $SUDO test -d "$_dd" || _mk="$_mk $_dd"; done
	# shellcheck disable=SC2086 # list of directories
	[ -n "$_mk" ] && run mkdir -p $_mk
	_cur_owner=$($SUDO stat -c %U:%G "$DATA_DIR" 2>/dev/null)
	if [ "$_cur_owner" != "$_owner" ]; then
		if [ -n "$_cur_owner" ] && [ -n "$($SUDO find "$DATA_DIR" -mindepth 1 -maxdepth 1 2>/dev/null | head -n 1)" ]; then
			run chown -R "$_owner" "$DATA_DIR"
		else
			run chown "$_owner" "$DATA_DIR"
		fi
	fi
	run chmod 0750 "$DATA_DIR"
	ok files "$DATA_DIR ($_owner, 0750)"
	state_write dirs

	# snapshot + stop (upgrade) ---------------------------------------------
	_was_active=0
	if svc_active "$NAME"; then _was_active=1; fi
	SNAP=''
	if [ "$_upgrade" = 1 ]; then
		step snapshot
		CUR=backup
		if [ "$_was_active" = 1 ]; then
			svc_ctl stop "$NAME"
			ok backup "Stopped $NAME so the database copy is consistent"
		fi
		if $SUDO test -f "$DATA_DIR/kild.db"; then
			SNAP=$DATA_DIR/backups/kild-${OLD_VER:-unknown}-$(date -u +%Y%m%dT%H%M%SZ).db
			run mkdir -p "$DATA_DIR/backups"
			run chmod 0700 "$DATA_DIR/backups"
			run cp -p "$DATA_DIR/kild.db" "$SNAP"
			for _w in wal shm; do
				if $SUDO test -f "$DATA_DIR/kild.db-$_w"; then run cp -p "$DATA_DIR/kild.db-$_w" "$SNAP-$_w"; fi
			done
			ok backup "Database snapshot: $SNAP"
		else
			info backup "No database yet: nothing to snapshot"
		fi
	fi

	# binary -----------------------------------------------------------------
	swap_binary

	if with_has tailscale; then
		_ts_user=$SVC_USER
		[ "$NO_SYSTEMD" = 1 ] && _ts_user=${SUDO_USER:-$(id -un)}
		extra_tailscale "$_ts_user"
	fi

	if [ "$NO_SYSTEMD" = 1 ]; then
		NEW_SHA=${NEW_SHA:-$OLD_SHA}
		step 'done'
		write_marker
		rail
		_ns_run="$BIN server --data $DATA_DIR --listen :$PORT"
		panel "kild $NEW_VER is installed" <<EOF
No services were written (--init none).
Start the server in the foreground (as an unprivileged user):
>$_ns_run
It prints the one-time setup link, then answers on
>http://localhost:$PORT
Deploying containers also needs the agent, as root:
>$BIN agent
Supervise both commands with your init system (s6, dinit, a
container entrypoint) to keep them running. To update: stop
them, rerun this installer with --force, start them again.
Uninstall: sh install.sh --uninstall$(same_flags)
EOF
		return 0
	fi

	# units ------------------------------------------------------------------
	step units
	_agent=0
	if [ "$NO_AGENT" = 0 ]; then
		if [ "$DRY" = 1 ] || "$BIN" agent --help 2>/dev/null | grep -q 'kild agent'; then _agent=1; fi
	fi
	_units_changed=0
	_upd=0
	if [ "$DRY" = 1 ] || "$BIN" update --help 2>/dev/null | grep -q 'kild update'; then _upd=1; fi
	if [ "$INIT" = systemd ]; then units_systemd; else units_other; fi
	docker_forward

	# start ------------------------------------------------------------------
	step start
	_en=$NAME
	[ "$_agent" = 1 ] && _en="$AGENT $NAME"
	if [ "$INIT" = systemd ]; then
		# shellcheck disable=SC2086 # unit list
		systemctl is-enabled --quiet $_en 2>/dev/null || run systemctl enable --quiet $_en
	elif [ "$NO_START" = 0 ] || [ "$INIT" != runit ]; then
		for _e in $_en; do svc_enable "$_e"; done
	fi
	if [ "$NO_START" = 1 ]; then
		NEW_SHA=${NEW_SHA:-$OLD_SHA}
		step 'done'
		_ns_cmd=$(svc_hint start "$NAME")
		if [ "$INIT" = runit ]; then
			# runit has no "enabled but stopped": a linked service starts at once.
			ok start "Wrote $_en; not linked into $SV_ACTIVE yet (--no-start)"
			_ns_cmd="sudo ln -s$(for _e in $_en; do printf ' %s' "$UNIT_DIR/$_e"; done) $SV_ACTIVE/"
		else
			ok start "Enabled $_en; not started (--no-start)"
		fi
		write_marker
		rail
		panel "kild $NEW_VER is installed" <<EOF
Start it when you are ready:
>$_ns_cmd
Then this installer (rerun) or 'sudo cat $DATA_DIR/setup-link'
shows the one-time setup link.
EOF
		return 0
	fi
	if [ "$_agent" = 1 ]; then
		if [ "$_changed_bin" = 1 ] || [ "$_units_changed" = 1 ]; then svc_up "$AGENT" restart; else svc_up "$AGENT" start; fi
	fi
	if [ "$_changed_bin" = 1 ] || [ "$_units_changed" = 1 ] || [ "$_was_active" = 0 ]; then
		[ "$INIT" = systemd ] && run systemctl reset-failed "$NAME" 2>/dev/null
		svc_up "$NAME" restart
		ok start "Started $_en"
	else
		ok start "$NAME is running (unchanged)"
	fi
	if [ "$DRY" = 1 ]; then
		info health "would wait up to ${HEALTH_TIMEOUT}s for http://127.0.0.1:$PORT/v1/health and print the setup link"
		rail
		ok 'done' "Dry run complete: nothing was changed"
		return 0
	fi

	# health -----------------------------------------------------------------
	step health
	spin health "Waiting for http://127.0.0.1:$PORT/v1/health" wait_health
	_hr=$?
	if [ $_hr != 0 ]; then
		if [ "$_upgrade" = 1 ] && $SUDO test -f "$BIN_DIR/kild.previous"; then
			_why="kild $NEW_VER did not become healthy within ${HEALTH_TIMEOUT}s"
			[ $_hr = 2 ] && _why="kild $NEW_VER crashed on start (the unit failed or keeps restarting)"
			warn health "$_why: rolling back to $OLD_VER"
			show_journal
			svc_ctl stop "$NAME"
			run cp -p "$BIN_DIR/kild.previous" "$BIN_DIR/.kild.rollback" && run mv -f "$BIN_DIR/.kild.rollback" "$BIN"
			[ "$INIT" = systemd ] && run systemctl reset-failed "$NAME" 2>/dev/null
			svc_ctl start "$NAME"
			NEW_VER=$OLD_VER NEW_SHA=$OLD_SHA
			if spin health "Waiting for kild $OLD_VER" wait_health; then
				state_write 'done'
				fail health upgrade-rolled-back "Upgrade to ${VERSION} failed; kild $OLD_VER is back and healthy" \
					"$_why. Your data is untouched${SNAP:+; the pre-upgrade database copy is $SNAP}." \
					"Read the new version's logs above or in full, and report them; retry later with --version:" "$(logs_cmd "$NAME" 50)"
			fi
			fail health rollback-failed "Upgrade failed and the previous version does not start either" \
				"Both kild ${VERSION} and $OLD_VER failed the health check: the problem is likely the host or the data, not the binary." \
				"Read the logs; to restore the pre-upgrade database, stop the service and copy the snapshot back:" \
				"$(logs_cmd "$NAME" 50)" "$(svc_hint stop "$NAME") && sudo cp -p ${SNAP:-<snapshot>} $DATA_DIR/kild.db && $(svc_hint start "$NAME")"
		fi
		show_journal
		_why="The service did not answer on http://127.0.0.1:$PORT/v1/health within ${HEALTH_TIMEOUT}s."
		[ $_hr = 2 ] && _why="The service crashed on start (the unit failed or keeps restarting)."
		fail health health-failed "kild $NEW_VER is installed but not healthy" "$_why See the log lines above." \
			"Read the full log, fix the cause, then rerun this installer (it resumes); a slow host can wait longer:" \
			"$(logs_cmd "$NAME" 50)" "KILD_HEALTH_TIMEOUT=180 sh install.sh$(again_flags)"
	fi
	_hv=$(health_version)
	ok health "Healthy $DOT kild ${_hv:-$NEW_VER} answers on :$PORT"
	[ -n "$_hv" ] && [ "$_hv" != "$NEW_VER" ] && warn health "It reports version $_hv, expected $NEW_VER"
	if [ "$_agent" = 1 ]; then
		if svc_active "$AGENT"; then
			ok health "$AGENT is running"
		else
			warn health "$AGENT is not running: the dashboard works, deploying containers does not"
			detail "See why (containerd missing is the usual cause), fix it, then: $(svc_hint restart "$AGENT")"
			cmdl "$(logs_cmd "$AGENT" 50)"
		fi
	fi
	step 'done'
	write_marker
	finish_panel
}

# json_str S: S escaped for a JSON string.
json_str() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }

# write_marker: $MARKER_DIR/<name>.json, written last by a server install (a
# rerun rewrites it). kild reads it to run in instance mode; --uninstall
# removes it.
write_marker() {
	CUR=marker
	run mkdir -p "$MARKER_DIR"
	# init, user and agent tell the updater how to restart the services; without
	# systemd it also needs the service directory and the server's environment
	# files, which it cannot ask the init system for (core/initsys.Marker).
	_wm_agent=false
	[ "${_agent:-0}" = 1 ] && _wm_agent=true
	_wm_more=''
	[ "$NODE" = 1 ] && _wm_more=',"node":true' # an agent and no server
	case $INIT in
	openrc | runit | sysvinit)
		_wm_dir=$UNIT_DIR
		[ "$INIT" = runit ] && _wm_dir=$SV_ACTIVE
		_wm_more=$_wm_more$(printf ',"svcDir":"%s","envFiles":["%s","%s"]' "$(json_str "$_wm_dir")" "$(json_str "$LIB_DIR/$MAIN.run")" "$(json_str "$ETC_DIR/$MAIN.env")")
		;;
	esac
	[ "$DOCKER_FWD" = 0 ] && _wm_more="$_wm_more,\"dockerForward\":false" # a no that a rerun keeps
	printf '{"name":"%s","bin":"%s","dataDir":"%s","port":%s,"version":"%s","init":"%s","user":"%s","agent":%s%s}\n' \
		"$(json_str "$NAME")" "$(json_str "$BIN")" "$(json_str "$DATA_DIR")" "$PORT" "$(json_str "$NEW_VER")" \
		"$INIT" "$(json_str "$SVC_USER")" "$_wm_agent" "$_wm_more" | put "$MARKER" 0644
	ok marker "$MARKER: the kild CLI runs in instance mode here"
}

local_ip() {
	have ip || return 0
	ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="src"){print $(i+1); exit}}'
}

finish_panel() {
	_link=''
	_i=0
	while [ $_i -lt 10 ]; do
		_link=$($SUDO cat "$DATA_DIR/setup-link" 2>/dev/null | head -n 1)
		[ -n "$_link" ] && break
		_i=$((_i + 1))
		sleep 0.3 2>/dev/null || sleep 1
	done
	_kd=kild
	case ":$PATH:" in *":$BIN_DIR:"*) ;; *) _kd=$BIN ;; esac
	_ip=$(local_ip)
	rail
	{
		if [ -n "$_link" ]; then
			printf '%s\n' "Open this link to create the owner account (works once):" ">$_link"
			case $_link in *//localhost:*)
				[ -n "$_ip" ] && printf '%s\n' ">$(printf '%s' "$_link" | sed "s#//localhost:#//$_ip:#")"
				;;
			esac
		else
			printf '%s\n' "Setup is already done. Open the dashboard:" ">http://localhost:$PORT"
			[ -n "$_ip" ] && printf '%s\n' ">http://$_ip:$PORT"
		fi
		printf '%s\n' ''
		[ -n "$TS_NEXT" ] && printf '%-12s%s\n' 'Tailscale' "$TS_NEXT"
		printf '%-12s%s\n' 'Check host' "$_kd doctor"
		printf '%-12s%s\n' 'Status' "$(svc_hint status "$NAME")"
		if [ "$INIT" = systemd ]; then
			printf '%-12s%s\n' 'Logs' "journalctl -u $NAME -f"
		else
			printf '%-12s%s\n' 'Logs' "sudo tail -f $(svc_log "$NAME")"
		fi
		printf '%-12s%s\n' 'Uninstall' "sh install.sh --uninstall$(same_flags)"
	} | panel "kild $NEW_VER is running"
	printf '\n'
}

# ------------------------------------------------------------------- node ----
# --node (D350): this machine runs work for another Kild. It gets the agent
# and nothing else: no server, database, port, service user or setup link. The
# agent starts first and joins after that, so the last lines can say that it is
# connected, and a token is never spent on a machine that cannot run it. What
# counts afterwards is the certificate the join brought: a rerun repairs or
# upgrades, with the spent token or without one.

# node_paths: the agent's state directory, for root only, holds this machine's
# certificate, and the installer's own notes too.
node_paths() {
	NODE=1 MAIN=$AGENT SVC_USER=root PORT=0
	DATA_DIR=$AGENT_DIR
	STATE=$DATA_DIR/.install-state
	IDENTITY=$AGENT_DIR/node/identity.json # core/nodes/link.IdentityPath
}
node_here() { $SUDO grep -q '"node":true' "$MARKER" 2>/dev/null; }
server_here() {
	node_here && return 1
	$SUDO test -f "$MARKER" || $SUDO test -e "$(svc_file "$NAME")"
}
# node_name: the node this machine is, empty when it is none or its file is damaged.
node_name() { NODE_NAME=$($SUDO sed -n 's/^ *"name": *"\([^"]*\)".*/\1/p' "$IDENTITY" 2>/dev/null | head -n 1); }

# as_agent CMD...: run CMD as root with the settings of this install's agent service.
# shortcut: a drop-in or an env file that moves agent.state.dir or the socket is
# not read; read them here if someone needs that on a node.
as_agent() {
	# shellcheck disable=SC2046 # KEY=value words
	$SUDO env $(agent_env agent | sed -n 's/^Environment=//p') KILD_INSTANCE_MARKER_DIR="$MARKER_DIR" "$@"
}
agent_status() { as_agent "$BIN" agent status --config "$ETC_DIR/agent.yaml" >"$STAGE/status" 2>&1; }

# check_role: one machine is a server or a node, never both under one name. It
# also tells a first join from a rerun: NODE_JOIN, NODE_NAME, JOINED_WITH.
check_role() {
	CUR=node
	if [ "$NODE" = 0 ]; then
		node_here || return 0
		fail node is-node "This machine is a node of another Kild" "Its agent runs here ($MARKER), and a server beside it would share its containers and ports." \
			"Repair or upgrade the node with the first command. To make it a server instead, stop being a node with the second one, then rerun this installer:" \
			"curl -fsSL $SCRIPT_URL | sh -s -- --node$(name_flags)" "sudo kild agent leave && curl -fsSL $SCRIPT_URL | sh -s -- --uninstall --node --yes$(name_flags)"
	fi
	if server_here; then
		fail node is-server "A Kild server is already installed on this machine" "A server's own machine runs sandboxes without joining: it is always in its list of nodes. A second agent beside it would share its containers and ports." \
			"Run this command on the machine that should become a node. To turn this one into a node of another Kild, remove its server first (the data stays):" "sh install.sh --uninstall$(name_flags)"
	fi
	node_name
	JOINED_WITH=$(state_get joined_with)
	_token_id=${JOIN_TOKEN#kjn1_*_} # kjn1_<hash>_<id>_<secret>: the id is no secret
	_token_id=${_token_id%_*}
	NODE_JOIN=1
	if [ -n "$NODE_NAME" ]; then
		NODE_JOIN=0
		# --replace joins again, but not twice with one token: that is a rerun.
		[ "$JOIN_REPLACE" = 1 ] && [ "$_token_id" != "$JOINED_WITH" ] && NODE_JOIN=1
		return 0
	fi
	[ -n "$JOIN_TOKEN" ] && return 0
	if [ "$DRY" = 1 ]; then
		warn node "No --token: a real run needs one, unless this machine is a node already$([ "$(id -u)" = 0 ] || printf ' (only root can see that)')"
		return 0
	fi
	_cn_why="It proves to the server that this machine may join, and this machine is no node yet."
	$SUDO test -e "$IDENTITY" && _cn_why="This machine was a node, but its certificate file $IDENTITY is damaged, so it has to join again (with --replace)."
	usage_error "The join token is missing" "$_cn_why" "kild nodes add" "On the server open Settings, Nodes, Add a node and copy the whole command, or make it there with:"
}

# containerd_cmd, runsc_cmd: the commands of plugins/hostreq, word for word
# (scripts/units_test.go compares them).
containerd_cmd() {
	_cc_on='sudo systemctl enable --now containerd'
	[ "$INIT" = systemd ] || _cc_on=$(svc_hint start containerd)
	case "$PKG: $D_ID $D_LIKE " in
	dnf:*" rhel "* | dnf:*" centos "* | dnf:*" rocky "* | dnf:*" almalinux "*)
		printf '%s' "sudo dnf install -y dnf-plugins-core && sudo dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo && sudo dnf install -y containerd.io && $_cc_on"
		;;
	apk:*) printf 'sudo apk add containerd containerd-openrc && sudo rc-update add containerd default && sudo rc-service containerd start' ;;
	*) printf '%s && %s' "$(pkg_cmd containerd)" "$_cc_on" ;;
	esac
}
runsc_cmd() {
	case $PKG in
	apt)
		cat <<'EOF'
sudo apt-get update && sudo apt-get install -y apt-transport-https ca-certificates curl gnupg && curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor --yes -o /usr/share/keyrings/gvisor-archive-keyring.gpg && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" | sudo tee /etc/apt/sources.list.d/gvisor.list >/dev/null && sudo apt-get update && sudo apt-get install -y runsc
EOF
		;;
	*)
		cat <<'EOF'
ARCH=$(uname -m) && URL=https://storage.googleapis.com/gvisor/releases/release/latest/$ARCH && cd "$(mktemp -d)" && curl -fsSLO "$URL/gvisor.tar.zstd" -O "$URL/gvisor.tar.zstd.sha512" && sha512sum -c gvisor.tar.zstd.sha512 && sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin
EOF
		;;
	esac
}
# need WHAT WHY KIND CMD: something a node wants, with its fix and the offer to run it.
need() {
	warn needs "$1: this machine joins, but $2"
	detail "Do this now or later:"
	cmdl "$4"
	[ -n "$PKG" ] && fixit needs "$3" "$4"
}
# node_needs: what sandboxes need here. A gap is shown and never stops the join:
# the server lists it too, under the node, until it is closed.
node_needs() {
	CUR=needs
	if [ "$JOIN_BUILDS" = 1 ]; then
		ok needs "it builds images without containerd and gVisor"
		return 0
	fi
	_nn_ok=1
	if ! have containerd-shim-runc-v2 && ! $SUDO test -S /run/containerd/containerd.sock; then
		_nn_kind=safe
		# Docker's repository is one more party to trust: never unasked.
		case $(containerd_cmd) in *docker.com*) _nn_kind=ask ;; esac
		need "containerd is not installed" "no sandbox can run here without it" "$_nn_kind" "$(containerd_cmd)" || _nn_ok=0
	elif ! $SUDO test -S /run/containerd/containerd.sock; then
		_nn_cmd=$(svc_hint start containerd)
		[ "$INIT" = systemd ] && _nn_cmd='sudo systemctl enable --now containerd'
		need "containerd is installed but not running" "no sandbox can run here until it does" safe "$_nn_cmd" || _nn_ok=0
	fi
	if ! have crun && ! have runc; then
		need "Neither crun nor runc is installed" "containers cannot start here without one of them" safe "$(pkg_cmd crun)" || _nn_ok=0
	fi
	if ! have runsc && [ "$ARCH" != riscv64 ]; then # gVisor has no riscv64 build
		# ask: it adds gVisor's own repository, or puts its binary in /usr/local/bin.
		need "gVisor (runsc) is not installed" "sandboxes use it unless they ask for another runtime" ask "$(runsc_cmd)" || _nn_ok=0
	fi
	[ "$_nn_ok" = 1 ] && ok needs "containerd $DOT crun or runc$([ "$ARCH" = riscv64 ] || printf ' %s gVisor' "$DOT")"
	return 0
}

# with_token CMD...: run CMD as root with the join token in its environment, and
# the proxy this shell gets out through. Both reach it through a pipe from this
# shell, because sudo drops the environment, and a file, a log or a command line
# (which every user of this machine can read) would keep or show them.
with_token() {
	# shellcheck disable=SC2016 # expanded by the inner sh
	printf '%s\n' "$JOIN_TOKEN" "${HTTPS_PROXY:-${https_proxy:-${ALL_PROXY:-${all_proxy:-}}}}" "${NO_PROXY:-${no_proxy:-}}" | as_agent sh -c '
		IFS= read -r KILD_JOIN_TOKEN && IFS= read -r _p && IFS= read -r _n && export KILD_JOIN_TOKEN
		[ -z "$_p" ] || export HTTPS_PROXY="$_p" NO_PROXY="$_n"
		exec "$0" "$@" </dev/null' "$@"
}

# node_tailnet: a command for tailscale brings this machine onto the tailnet first when
# it is on none, and asks before it does (D464). Where it is signed in nothing is asked
# and nothing changes. What else can be wrong with Tailscale the check in node_reach says.
node_tailnet() {
	CUR=net
	_nt_state=missing _nt_up="sudo tailscale up${TS_LOGIN:+ --login-server=$TS_LOGIN}" _nt_first=''
	if have tailscale; then
		_nt_state=$(ts_field BackendState tailscale status --json)
	elif [ -e /sys/class/net/tailscale0 ] || { is_container && [ ! -c /dev/net/tun ]; }; then
		return 0 # it runs in a container beside this, or cannot run here: the check explains
	fi
	_nt_what="This machine is on no tailnet"
	case $_nt_state in
	Running | Starting | NeedsMachineAuth) return 0 ;;
	missing)
		_nt_ask="Install Tailscale and sign in to the tailnet of that Kild?"
		_nt_first="curl -fsSL $TS_SCRIPT_URL | sh"
		;;
	Stopped)
		# Without a flag it changes no setting, and does not ask for the ones it has.
		_nt_what="Tailscale is switched off on this machine" _nt_ask="Switch it on?" _nt_up="sudo tailscale up"
		;;
	'')
		_nt_what="Tailscale does not run on this machine" _nt_ask="Start it, and sign in if it is on no tailnet?"
		_nt_first=$(ts_start_cmd)
		;;
	*) _nt_ask="Sign in to the tailnet of that Kild?" ;;
	esac
	if [ "$DRY" = 1 ]; then
		info net "$_nt_what; would ask: $_nt_ask"
		return 0
	fi
	if ! can_prompt; then
		_nt_why="There is no terminal to ask in whether to change that." _nt_fix="Run this, then the same command again. The join token was not used:"
		[ "$YES" = 1 ] && _nt_why="This command has no key that signs it in, and a link needs a terminal."
		[ "$_nt_state" = Stopped ] && _nt_why="Somebody did that on purpose, so only somebody at a terminal changes it."
		if [ -n "$TS_KEY" ] && [ "$_nt_state" != Stopped ]; then
			_nt_fix="Run the same command again with --yes at its end, or this and then the same command. The join token was not used:"
		fi
		{ [ "$YES" = 1 ] && [ -n "$TS_KEY" ] && [ "$_nt_state" != Stopped ]; } ||
			fail net tailnet-needed "$_nt_what, so nothing was installed" "$_nt_why" "$_nt_fix" "${_nt_first:+$_nt_first && }$_nt_up"
	fi
	confirm net "$_nt_what. $_nt_ask" y || return 0 # the check says what is missing, and waits for it
	if [ "$_nt_state" = missing ]; then
		download "$TS_SCRIPT_URL" "$STAGE/tailscale-install.sh" ||
			fail net tailscale-download "Could not download Tailscale's installer, so nothing was installed" \
				"$TS_SCRIPT_URL did not answer: no internet, or a proxy or firewall blocks it$(proxy_note) ($(head -c 160 "$STAGE/dl.err" 2>/dev/null | tr '\n' ' '))." \
				"Fix the connection, or install Tailscale your own way (https://tailscale.com/download/linux), then run the same command again. The join token was not used."
		if ! spin net "Installing Tailscale with its official script" ts_install; then
			tail -n 6 "$STAGE/tailscale.log" 2>/dev/null | while IFS= read -r _nt_l; do detail "$_nt_l"; done
			fail net tailscale-install "Tailscale's own installer failed, so Kild was not installed" "The lines above are what it said." \
				"Fix that, or install Tailscale by hand (https://tailscale.com/download/linux), then run the same command again. The join token was not used."
		fi
		ok net "Installed Tailscale $(ts_version)"
		TS_STAYS="Kild was not installed, but Tailscale was"
	fi
	ts_start || ts_down
	_nt_n=0
	while [ "$_nt_n" -lt 10 ]; do # it needs a moment after its start
		_nt_state=$(ts_field BackendState tailscale status --json)
		case $_nt_state in '' | NoState) ;; *) break ;; esac
		_nt_n=$((_nt_n + 1))
		sleep 1
	done
	if [ -z "$_nt_state" ]; then
		echo "it does not answer" >"$STAGE/ts.err"
		ts_down
	fi
	if [ -n "$TS_KEY" ] && [ "$_nt_state" != Stopped ] && ! ts_joined; then
		if ! spin net "Signing in to the tailnet" ts_key_up; then
			warn net "The key of this command did not sign this machine in: $(sed 's/tskey-[A-Za-z0-9-]*/tskey-.../g' "$STAGE/ts.log" | tail -n 3 | tr '\n' ' ' | cut -c1-300)"
			detail "It works once, and as long as the command does."
		fi
	fi
	TS_KEY=''
	if ! ts_joined && can_prompt; then
		info net "Running $_nt_up; follow what it prints"
		fix_sh "$_nt_up" </dev/tty
	fi
	ts_joined || fail net tailnet-needed "This machine is still on no tailnet, so Kild was not installed" "Signing in did not finish." \
		"Run this, then the same command again. The join token was not used:" "$_nt_up"
	ok net "On the tailnet as $(ts_field DNSName tailscale status --json | sed 's/\.$//')"
	TS_STAYS="Kild was not installed, but this machine is on the tailnet now"
}
# ts_down: tailscaled does not run, and nobody can sign in without it.
ts_down() {
	fail net tailscaled-down "tailscaled did not start, so Kild was not installed" "It says: $(head -c 200 "$STAGE/ts.err" | tr '\n' ' ')" \
		"Start it, or read why it does not, then run the same command again. The join token was not used:" "$(ts_why_cmd)"
}
# ts_joined: signed in; one that waits for an approval counts, the check in node_reach says so.
ts_joined() { case $(ts_field BackendState tailscale status --json) in Running | Starting | NeedsMachineAuth) ;; *) return 1 ;; esac }
# ts_key_up: sign in with TS_KEY. It goes through a pipe: a command line is for everybody to read.
ts_key_up() {
	printf '%s\n' "$TS_KEY" | run tailscale up --auth-key=file:/dev/stdin --timeout="${TS_UP_TIMEOUT}s" ${TS_LOGIN:+--login-server="$TS_LOGIN"} >"$STAGE/ts.log" 2>&1
}

# node_reach: does this machine get to the server, is it that Kild, and does
# nothing in front of it ask for a login? The new binary looks before anything is
# installed. It checks the certificate the token names, and for tailscale whether
# this machine's own Tailscale can be used at all. Where that or TCP is blocked it
# says so to the server and, on a terminal, waits there: it goes on once the way
# is open or somebody picked HTTP. It prints the way to join by.
node_reach() {
	CUR=server
	"$_nf_bin" agent join --help 2>/dev/null | grep -q -- --check || return 0 # an older version
	_nr=$(with_token "$_nf_bin" agent join --config "$ETC_DIR/agent.yaml" ${JOIN_VIA:+--via "$JOIN_VIA"} --server "$JOIN_SERVERS" --check) && {
		case $_nr in tcp | http | tailscale) JOIN_VIA=$_nr ;; esac
		return 0
	}
	fail server server-unreachable "This machine cannot join yet, so ${TS_STAYS:-nothing was installed}" "The lines above say why." \
		"Fix that and rerun the same command. The join token was not used:" "sh install.sh$(again_flags)"
}

# node_join: trade the token for this machine's certificate.
node_join() {
	_nj_wait=${JOIN_WAIT}s
	{ [ "$NO_START" = 1 ] || [ "$NO_SYSTEMD" = 1 ]; } && _nj_wait=0
	set -- agent join --config "$ETC_DIR/agent.yaml" ${JOIN_VIA:+--via "$JOIN_VIA"} --server "${JOIN_SERVERS:-<address>}" --wait "$_nj_wait"
	[ "$JOIN_REPLACE" = 1 ] && set -- "$@" --replace
	[ "$JOIN_SEPARATE" = 1 ] && set -- "$@" --separate
	if [ "$DRY" = 1 ]; then
		run "$BIN" "$@"
		return 0
	fi
	with_token "$BIN" "$@"
}

# node_link SECONDS: NODE_STATE (connected, connecting, refused), NODE_SERVER
# and NODE_WHY from `kild agent status`, waiting that long for a connection.
node_link() {
	_nl_end=$(($(date +%s) + $1))
	NODE_STATE='' NODE_SERVER='' NODE_WHY='' _nl_said=0
	while :; do
		agent_status
		# "  ✓ edge-1 (nd_1) connected to 10.0.0.1:7443", and below it the reason when it is not.
		_nl=$(sed -n '/^node of another Kild:/{n;p;n;p;}' "$STAGE/status")
		_nl_first=$(printf '%s\n' "$_nl" | head -n 1)
		if [ -n "$_nl_first" ]; then
			NODE_NAME=$(printf '%s' "$_nl_first" | awk '{print $2}')
			NODE_STATE=$(printf '%s' "$_nl_first" | awk '{print $4}')
			NODE_SERVER=${_nl_first##* to }
			NODE_WHY=$(printf '%s\n' "$_nl" | sed -n '2s/^    //p')
		fi
		case $NODE_STATE in connected | refused) return 0 ;; esac
		[ "$(date +%s)" -ge "$_nl_end" ] && return 0
		[ "$_nl_said" = 1 ] || info join "Waiting up to $1s for the connection to the server"
		_nl_said=1
		sleep 1
	done
}

# node_unhealthy: the agent did not answer; back to the kild before when there is one.
node_unhealthy() {
	_nu_why="Its agent did not answer within ${HEALTH_TIMEOUT}s."
	[ "$1" = 2 ] && _nu_why="Its agent crashed on start (the service failed or keeps restarting)."
	show_journal
	if [ "$_upgrade" = 1 ] && $SUDO test -f "$BIN_DIR/kild.previous"; then
		_nu_ver=$NEW_VER
		warn health "kild $NEW_VER does not work here: rolling back to $OLD_VER"
		run cp -p "$BIN_DIR/kild.previous" "$BIN_DIR/.kild.rollback" && run mv -f "$BIN_DIR/.kild.rollback" "$BIN"
		[ "$INIT" = systemd ] && run systemctl reset-failed "$MAIN" 2>/dev/null
		svc_ctl restart "$MAIN"
		NEW_VER=$OLD_VER NEW_SHA=$OLD_SHA
		if spin health "Waiting for kild $OLD_VER" wait_health; then
			state_write 'done'
			fail health upgrade-rolled-back "Upgrade to $_nu_ver failed; kild $OLD_VER is back and its agent answers" "$_nu_why What runs on this node was left alone." \
				"Read the agent's log, and report it; retry later with --version:" "$(logs_cmd "$MAIN" 50)"
		fi
		fail health rollback-failed "Upgrade failed and the previous version does not start either" \
			"Both kild $_nu_ver and $OLD_VER failed the same check: the problem is likely this machine, not the binary." \
			"Read the agent's log, fix what it says, then rerun the installer:" "$(logs_cmd "$MAIN" 50)"
	fi
	[ "$NODE_JOIN" = 1 ] && _nu_why="$_nu_why The join token was not used."
	fail health health-failed "kild $NEW_VER is installed but its agent does not work" "$_nu_why See the log lines above." \
		"Read the full log, fix the cause, then rerun the same command (it goes on from here); a slow machine can wait longer:" \
		"$(logs_cmd "$MAIN" 50)" "KILD_HEALTH_TIMEOUT=180 sh install.sh$(again_flags)"
}

node_flow() {
	get_binary
	_nf_bin=$BIN
	[ "$_skip_fetch" = 0 ] && _nf_bin=$NEW_FILE
	if [ "$DRY" = 0 ] && ! "$_nf_bin" agent join --help 2>/dev/null | grep -q -- --server; then
		fail node node-unsupported "kild $NEW_VER cannot be a node" "It has no 'kild agent join' command: nodes came with a later version." \
			"Install the version the server runs (on the server: kild version). Nothing was changed here:" "sh install.sh --version <version>$(again_flags version)"
	fi
	[ "$NODE_JOIN" = 1 ] && [ "$JOIN_VIA" = tailscale ] && node_tailnet
	[ "$NODE_JOIN" = 1 ] && [ "$DRY" = 0 ] && node_reach
	node_needs

	rail
	CUR=plan
	if [ "$_upgrade" = 1 ] && [ "$OLD_VER" != "$NEW_VER" ]; then
		info plan "Change kild $OLD_VER to $NEW_VER (what runs here keeps running, automatic rollback)"
	elif [ "$_changed_bin" = 1 ]; then
		info plan "Install kild $NEW_VER to $BIN: the agent only, no server"
	else
		info plan "kild $NEW_VER is installed: check the files and the $MAIN service, fix what is off"
	fi
	if [ "$NODE_JOIN" = 1 ]; then
		# Of a command for tcp or tailscale the https:// address is only where a blocked machine says so.
		_nf_way=$(printf '%s' "$JOIN_VIA" | tr '[:lower:]' '[:upper:]')
		case $JOIN_VIA in
		http) _nf_only='/:\/\//!d' ;;
		tcp) _nf_only='/:\/\//d' ;;
		tailscale) _nf_only='/:\/\//d' _nf_way=Tailscale ;;
		*) _nf_only='' ;;
		esac
		info plan "Join the Kild at $(printf '%s' "${JOIN_SERVERS:-<address>}" | tr ',' '\n' | sed "$_nf_only" | tr '\n' ',' | sed 's/,$//; s/,/, /g')${_nf_way:+ over $_nf_way}${NODE_NAME:+ in the place of node $NODE_NAME}"
	else
		info plan "Stay node $NODE_NAME: nothing to join"
	fi
	if [ "$DRY" = 0 ] && can_prompt; then
		confirm plan "Continue?" y || { info plan "Cancelled; ${TS_STAYS:-nothing was changed}"; exit 0; }
	fi
	rail

	step dirs
	CUR=files
	$SUDO test -d "$BIN_DIR" || run mkdir -p "$BIN_DIR"
	run mkdir -p "$DATA_DIR"
	run chmod 0700 "$DATA_DIR"
	ok files "$DATA_DIR (root, 0700)"
	state_write dirs
	swap_binary

	_agent=1 _units_changed=0
	if [ "$NO_SYSTEMD" = 0 ]; then
		step units
		if [ "$INIT" = systemd ]; then
			render_agent_unit >"$STAGE/unit"
			put_changed "$(svc_file "$MAIN")" 0644 <"$STAGE/unit"
			[ "$_units_changed" = 1 ] && run systemctl daemon-reload
		else
			write_services agent
		fi
		if [ "$_units_changed" = 1 ]; then ok units "Wrote $(svc_file "$MAIN")"; else ok units "$(svc_file "$MAIN") unchanged"; fi
		docker_forward
	fi
	write_marker

	if [ "$NO_SYSTEMD" = 0 ]; then
		step start
		# runit starts a linked service at once, so --no-start leaves it unlinked.
		{ [ "$NO_START" = 0 ] || [ "$INIT" != runit ]; } && svc_enable "$MAIN"
		if [ "$NO_START" = 1 ]; then
			ok start "$MAIN is set up; not started (--no-start)"
		elif [ "$_changed_bin" = 1 ] || [ "$_units_changed" = 1 ]; then
			[ "$INIT" = systemd ] && run systemctl reset-failed "$MAIN" 2>/dev/null
			svc_up "$MAIN" restart
			ok start "Started $MAIN"
		else
			svc_up "$MAIN" start
			ok start "$MAIN is set up (unchanged)"
		fi
	fi
	_nf_up=1
	{ [ "$NO_START" = 1 ] || [ "$NO_SYSTEMD" = 1 ]; } && _nf_up=0
	if [ "$DRY" = 1 ]; then
		CUR=join
		[ "$NODE_JOIN" = 1 ] && node_join
		rail
		ok 'done' "Dry run complete: nothing was changed"
		return 0
	fi
	if [ "$_nf_up" = 1 ]; then
		step health
		spin health "Waiting for the agent to answer" wait_health
		_nf_rc=$?
		[ "$_nf_rc" = 0 ] || node_unhealthy "$_nf_rc"
		ok health "The agent answers $DOT kild $NEW_VER"
	fi

	if [ "$NODE_JOIN" = 1 ]; then
		step join
		if ! node_join; then
			fail join join-failed "Kild's agent is installed, but this machine did not join" "The lines above say why." \
				"Fix that and rerun the same command: it goes on from here. A token that was used or has expired needs a new command, from Settings, Nodes on the server or from:" "kild nodes add"
		fi
		JOINED_WITH=$_token_id
		node_name
	elif [ -n "$JOIN_TOKEN" ] && [ "$JOINED_WITH" != "$_token_id" ]; then
		warn join "This machine is node $NODE_NAME already, so the join token was not needed"
		detail "To join the same Kild again, make a command for that on the server: kild nodes add --replace $NODE_NAME"
		detail "To join another Kild instead, add --replace:"
		cmdl "sh install.sh$(JOIN_REPLACE=1 && same_flags)"
	else
		ok join "This machine is node $NODE_NAME already"
	fi
	step 'done'

	if [ "$_nf_up" = 1 ]; then
		# `kild agent join` has waited already.
		if [ "$NODE_JOIN" = 1 ]; then node_link 0; else node_link "$JOIN_WAIT"; fi
		if [ "$NODE_STATE" = refused ]; then
			fail join refused "The server refuses node $NODE_NAME" "${NODE_WHY:-It was removed there.}" \
				"If it was removed there, make a new command on the server (Settings, Nodes, Add a node) and run it here with --replace. To clean up instead:" "sudo kild agent leave"
		fi
	fi
	node_panel
}

node_panel() {
	_kd=kild
	case ":$PATH:" in *":$BIN_DIR:"*) ;; *) _kd=$BIN ;; esac
	_np_env=$(agent_env agent | sed -n 's/^Environment=//p' | tr '\n' ' ')
	rail
	{
		if [ "$_nf_up" = 0 ]; then
			_np_title="node $NODE_NAME is installed"
			printf '%s\n' 'It connects to the server as soon as its agent runs:'
			if [ "$NO_SYSTEMD" = 1 ]; then
				printf '>sudo %s%s agent --config %s\n%s\n' "${_np_env:+env $_np_env }" "$BIN" "$ETC_DIR/agent.yaml" 'Keep it running with your own init system or supervisor.'
			elif [ "$INIT" = runit ]; then
				printf '>sudo ln -s %s %s/\n' "$UNIT_DIR/$MAIN" "$SV_ACTIVE"
			else
				printf '>%s\n' "$(svc_hint start "$MAIN")"
			fi
		elif [ "$NODE_STATE" = connected ]; then
			_np_title="node $NODE_NAME is connected"
			printf '%s\n' "Its server is $NODE_SERVER. See there what it is ready for:" ">kild nodes show $NODE_NAME"
		else
			_np_title="node $NODE_NAME is not connected yet"
			printf '%s\n' 'Its agent keeps trying by itself. See why it waits:' ">sudo $_kd agent status"
		fi
		printf '%s\n' ''
		printf '%-12s%s\n' 'Status' "sudo $_kd agent status"
		[ "$NO_SYSTEMD" = 0 ] && printf '%-12s%s\n' 'Logs' "$(logs_cmd "$MAIN" 50)"
		printf '%-12s%s\n' 'Upgrade' "curl -fsSL $SCRIPT_URL | sh -s -- --node$(name_flags)"
		printf '%-12s%s\n' 'Remove' "kild nodes remove $NODE_NAME (on the server), then here:"
		printf '%-12s%s\n' '' "sh install.sh --uninstall --node$(name_flags)"
	} >"$STAGE/panel"
	panel "$_np_title" <"$STAGE/panel"
	printf '\n'
}

# --------------------------------------------------------------- uninstall ---
# uninstall_role: a node is removed as a node, also when --node was left out;
# --node never removes a server.
uninstall_role() {
	if [ "$NODE" = 0 ]; then
		node_here && node_paths
		return 0
	fi
	if server_here || $SUDO test -e "$UNIT_DIR/$NAME.service"; then
		fail remove is-server "This machine runs a Kild server, not a node" "--uninstall --node removes only the agent of a machine that joined another Kild." \
			"To remove the server (its data stays), leave --node out:" "sh install.sh --uninstall$(name_flags)"
	fi
}

# swapfile_path: the swap file that Kild's agent made here (D475), or nothing.
swapfile_path() { $SUDO sed -n 's/.*"path": *"\([^"\\]*\/kild-swap\/swapfile\)".*/\1/p' "$AGENT_DIR/swap.json" 2>/dev/null | head -n 1; }
# swapfile_remove: one in use cannot be deleted, so what is in it goes back into memory first.
swapfile_remove() {
	_sf=$(swapfile_path)
	[ -n "$_sf" ] || return 0
	_sf_is=$($SUDO readlink -f "$_sf" 2>/dev/null) # as the kernel lists it
	if grep -qF "${_sf_is:-$_sf} " /proc/swaps 2>/dev/null; then
		info remove "Turning off Kild's swap file, which can take a few minutes"
		if ! run swapoff "$_sf"; then
			_swap_stays=1
			warn remove "$_sf could not be turned off, most likely because there is too little free memory for what is in it"
			detail "It stays on, and so does its folder, until this machine restarts. Delete it then:"
			cmdl "sudo rm -rf '${_sf%/swapfile}'"
			return 0
		fi
	fi
	run rm -rf "${_sf%/swapfile}" && ok remove "Deleted Kild's swap file"
}

uninstall_flow() {
	CUR=remove
	uninstall_role
	_uf_del="the database, secrets and every build" _uf_stop="Kild's dashboard and API (your data stays in $DATA_DIR)" _uf_what=Kild
	if [ "$NODE" = 1 ]; then
		_uf_del="this node's certificate, sandbox files, snapshots and build caches"
		_uf_stop="Kild's agent, so its server cannot reach this machine any more (files stay in $DATA_DIR)" _uf_what="Kild's agent"
		node_name
		JOINED_WITH=$(state_get joined_with)
		# Its way does not say it, that is tcp on the disk: an address of a tailnet does.
		have tailscale && $SUDO grep -Eq '"(100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|\[fd7a:115c:a1e0:)' "$IDENTITY" 2>/dev/null && ts_joined && TS_STAYS=1
		if [ -n "$NODE_NAME" ]; then
			warn remove "This machine is still node $NODE_NAME of another Kild"
			detail "Its services and sandboxes keep running after an uninstall, and then nothing manages them. Clean up first: remove the node on the server, and when the server is gone, leave it from here:"
			cmdl "kild nodes remove $NODE_NAME   # on the server"
			cmdl "sudo kild agent leave"
		fi
	fi
	if [ "$PURGE" = 1 ]; then
		# Never rm -rf something that is not plainly a Kild data dir.
		case $DATA_DIR in
		/ | /bin | /boot | /dev | /etc | /home | /lib* | /opt | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /usr/* | /var | /var/lib | /var/lib/ | /mnt | /media | "${HOME:-/root}")
			fail remove unsafe-purge "Refusing to delete $DATA_DIR" "It is a system directory, not a Kild data directory." \
				"Delete the Kild files inside it by hand, or pass the real data dir:" "sh install.sh --uninstall --purge --data-dir /var/lib/kild"
			;;
		esac
		if [ "$YES" = 0 ]; then
			if ! can_prompt; then
				fail remove confirmation-needed "Purge needs a typed confirmation, and there is no terminal" \
					"--purge deletes $DATA_DIR ($_uf_del) for good." \
					"Rerun from a terminal, or confirm on the command line:" "sh install.sh --uninstall --purge --yes$(same_flags)"
			fi
			warn remove "This deletes $DATA_DIR: $_uf_del. It cannot be undone."
			ask_typed remove "Type 'delete $DATA_DIR' to confirm:" "delete $DATA_DIR" ||
				{ info remove "Not confirmed; nothing was changed"; exit 1; }
		fi
	elif [ "$YES" = 0 ]; then
		if ! can_prompt; then
			fail remove confirmation-needed "Uninstall needs a confirmation, and there is no terminal" \
				"It stops $_uf_stop." \
				"Rerun from a terminal, or confirm on the command line:" "sh install.sh --uninstall --yes$(same_flags)"
		fi
		confirm remove "Stop and remove $_uf_what? Data in $DATA_DIR stays" n || { info remove "Cancelled; nothing was changed"; exit 0; }
	fi
	# The service user can write the state file. The name in it counts only when the data is that
	# user's, and that the installer made the user only when its home is the data folder, as it makes them.
	_ucreated=0
	_su=$(state_get user)
	if [ -n "$_su" ] && [ "$($SUDO stat -L -c %U "$DATA_DIR" 2>/dev/null)" = "$_su" ]; then
		SVC_USER=$_su
		[ "$(state_get user_created)" = 1 ] && [ "$(awk -F: -v u="$_su" '$1 == u {print $6; exit}' /etc/passwd 2>/dev/null)" = "$DATA_DIR" ] && _ucreated=1
	fi
	SUBUID_RANGE=$(state_range subuid_range)
	SUBGID_RANGE=$(state_range subgid_range)
	_found=0
	# The init system the install was made for: its marker knows (D194).
	if [ "$INIT" = auto ]; then
		INIT=$($SUDO sed -n 's/.*"init":"\([a-z]*\)".*/\1/p' "$MARKER" 2>/dev/null | head -n 1)
		[ -z "$INIT" ] && INIT=$(detect_init)
	fi
	[ "$INIT" = runit ] && [ -z "${KILD_RUNIT_SVDIR:-}" ] && SV_ACTIVE=$($SUDO sed -n 's/.*"svcDir":"\([^"]*\)".*/\1/p' "$MARKER" 2>/dev/null | head -n 1)
	init_paths
	if [ "$OTHERS" = 1 ]; then
		: # the services of this name are another install's
	elif [ "$INIT" = openrc ] || [ "$INIT" = runit ] || [ "$INIT" = sysvinit ]; then
		for _u in "$UPD" "$NAME" "$AGENT"; do
			$SUDO test -e "$(svc_file "$_u")" || continue
			_found=1
			svc_remove "$_u"
			ok remove "Stopped and removed the $(init_label) service $_u"
			[ "$_u" = "$AGENT" ] && [ "$NODE" = 0 ] && detail "Workloads started by the agent keep running; remove them in the dashboard first if you want them gone."
		done
		if [ "$_found" = 1 ]; then
			if [ "$INIT" = runit ]; then
				# runsvdir drops an unlinked service within 5 s; its runsv then exits.
				[ "$DRY" = 1 ] || sleep 6
				run rm -rf "$UNIT_DIR/$UPD" "$UNIT_DIR/$NAME" "$UNIT_DIR/$AGENT"
			fi
			run rm -f "$LIB_DIR/$UPD.run" "$LIB_DIR/$NAME.run" "$LIB_DIR/$AGENT.run" "$PREFIX/etc/logrotate.d/$NAME"
			run rmdir "$LIB_DIR" 2>/dev/null || :
		fi
	elif has_systemd; then
		if [ -f "$UNIT_DIR/$UPD.path" ]; then
			run systemctl disable --now --quiet "$UPD.path" 2>/dev/null
			run rm -f "$UNIT_DIR/$UPD.path"
		fi
		for _u in "$UPD" "$NAME" "$AGENT" "$FWD"; do
			if [ -f "$UNIT_DIR/$_u.service" ]; then
				_found=1
				run systemctl disable --now --quiet "$_u" 2>/dev/null
				run rm -f "$UNIT_DIR/$_u.service"
				ok remove "Stopped and removed $_u.service"
				[ "$_u" = "$AGENT" ] && [ "$NODE" = 0 ] && detail "Workloads started by the agent keep running (KillMode=process); remove them in the dashboard first if you want them gone."
			fi
		done
		if [ "$_found" = 1 ]; then
			run systemctl daemon-reload
			run systemctl reset-failed "$NAME" "$AGENT" 2>/dev/null
		fi
	fi
	_uf_by=$(grep -lsF "\"bin\":\"$(json_str "$BIN")\"" "$MARKER_DIR"/*.json | grep -vxF -- "$MARKER" | head -n 1)
	if [ -n "$_uf_by" ]; then
		_uf_by=${_uf_by##*/}
		info remove "Kept $BIN: ${_uf_by%.json} on this machine runs it too"
	elif [ -e "$BIN" ] || [ -e "$BIN_DIR/kild.previous" ]; then
		_found=1
		run rm -f "$BIN" "$BIN_DIR/kild.previous" "$BIN_DIR/.kild.new"
		ok remove "Removed $BIN"
	fi
	if [ -n "$SUBUID_RANGE$SUBGID_RANGE" ]; then
		_found=1
		subid_remove
	fi
	if $SUDO test -f "$MARKER"; then
		_found=1
		run rm -f "$MARKER"
		run rmdir "$MARKER_DIR" 2>/dev/null || :
		ok remove "Removed $MARKER (the CLI on this host is back in user mode)"
	fi
	if [ "$NODE" = 0 ]; then
		uninstall_tailscale
	elif [ -n "$TS_STAYS" ]; then
		info remove "Tailscale stays as it is, so this machine is still on the tailnet. To take it off that too:"
		cmdl "sudo tailscale logout"
	fi
	if [ "$_found" = 0 ] && [ "$PURGE" = 0 ]; then
		info remove "Nothing to remove: no $NAME units in $UNIT_DIR and no $BIN$( [ -n "$(same_flags)" ] || printf ' (installed with --name/--prefix? pass the same flags)')"
		exit 0
	fi
	if [ "$PURGE" = 1 ]; then
		# Kild's emulators of other processors (D391). Without --purge they stay for what keeps running, until the next restart of the machine.
		for _h in /proc/sys/fs/binfmt_misc/kild-qemu-*; do
			[ -e "$_h" ] || continue
			run sh -c 'echo -1 >"$1"' sh "$_h" && ok remove "Turned off the emulator ${_h##*/}"
		done
		_swap_stays='' _left=''
		swapfile_remove
		run rm -rf "$DATA_DIR" "$AGENT_DIR" "$AGENT_DIR-builds" || _left=1 # the last is what a node built for its server (agent.builds.dir)
		# $ETC_DIR is /etc/kild for the default name: keep the other instances' markers.
		if $SUDO test -d "$ETC_DIR/instances"; then
			run find "$ETC_DIR" -mindepth 1 -maxdepth 1 ! -name instances -exec rm -rf {} +
		else
			run rm -rf "$ETC_DIR"
		fi
		_gone="$DATA_DIR$([ "$NODE" = 1 ] || printf ', %s' "$AGENT_DIR") and $ETC_DIR"
		if [ -n "$_left" ] && [ -z "$_swap_stays" ]; then
			warn remove "Not all of $_gone could be deleted. What is left, and why, is above"
		else
			ok remove "Deleted $_gone$([ -z "$_swap_stays" ] || printf ', except for the swap file')"
		fi
		if [ "$_ucreated" = 1 ] && id "$SVC_USER" >/dev/null 2>&1; then
			run userdel "$SVC_USER" && ok remove "Removed the service user $SVC_USER"
		fi
	else
		NEW_VER=$(state_get version) OLD_VER='' NEW_SHA='' USER_CREATED=${_ucreated:-0}
		state_write uninstalled
		_sf=$(swapfile_path)
		if [ -n "$_sf" ]; then
			info remove "The swap file $_sf stays in use until this machine restarts, and on its disk after that. To delete it now:"
			cmdl "sudo swapoff '$_sf'; sudo rm '$_sf'"
		fi
		info remove "Kept $DATA_DIR (delete it with: sh install.sh --uninstall --purge$(same_flags))"
		[ -n "${NODE_NAME:-}" ] && detail "This node's certificate is in there: rerun the installer with --node and it is node $NODE_NAME again."
	fi
	[ -n "${NODE_NAME:-}" ] && info remove "If the server still lists this machine, remove it there: kild nodes remove $NODE_NAME"
	rail
	ok 'done' "Kild is uninstalled$([ "$DRY" = 1 ] && printf ' (dry run: nothing was changed)')"
}

# --------------------------------------------------------------- CLI only ----
# --cli: the client-only kild for one user, to manage instances that run
# elsewhere. No root, no units, no data directory; the download, sha256 and
# cosign checks are the server install's. Like rustup's and deno's installers:
# a per-user bin directory (~/.local/bin, the XDG user bin), the PATH line
# printed rather than rc files edited, a rerun upgrades in place, and the new
# binary goes in with one rename (atomic; a running kild keeps its old file).

cli_paths() {
	if [ -n "$INSTALL_DIR" ]; then
		CLI_DIR=${INSTALL_DIR%/}
	elif [ "$SYSTEM" = 1 ]; then
		CLI_DIR=$PREFIX/usr/local/bin
	else
		[ -n "${HOME:-}" ] || fail cli no-home "HOME is not set, so there is no ~/.local/bin to install into" \
			"The CLI installs for the current user, under its home directory." \
			"Set HOME, or pick a directory:" "sh install.sh --cli --install-dir /path/to/bin"
		CLI_DIR=$HOME/.local/bin
	fi
	CLI_BIN=$CLI_DIR/kild
	CLI_METHOD=$CLI_DIR/.kild-install.json
}

# cli_is_instance_bin: CLI_BIN is the full binary of this host's instance.
cli_is_instance_bin() {
	[ "$CLI_BIN" = "$BIN" ] && { [ -f "$MARKER" ] || [ -f "$UNIT_DIR/$NAME.service" ]; }
}

# cli_root: --system, or a directory this user cannot write, needs root; the
# default install never does.
cli_root() {
	CUR=root
	SUDO=''
	_cr_dir=$CLI_DIR
	while [ ! -d "$_cr_dir" ]; do _cr_dir=$(dirname "$_cr_dir"); done
	if [ -w "$_cr_dir" ] && { [ ! -e "$CLI_BIN" ] || [ -w "$CLI_BIN" ]; }; then
		return 0
	fi
	if [ "$DRY" = 1 ]; then
		warn root "$CLI_DIR needs root; the dry run only reads"
		return 0
	fi
	if [ "$(id -u)" != 0 ] && have sudo; then
		if sudo -n true 2>/dev/null; then
			SUDO=sudo
			ok root "Using sudo to write $CLI_DIR"
			return 0
		fi
		if { true </dev/tty; } 2>/dev/null && ! truthy "${KILD_INSTALL_NO_TTY:-}"; then
			info root "$CLI_DIR needs root; sudo will ask for your password"
			if sudo -v; then
				SUDO=sudo
				return 0
			fi
		fi
	fi
	_cr_why="$(id -un) may not write there."
	[ "$SYSTEM" = 1 ] && _cr_why="--system installs for every user in $CLI_DIR, which needs root (sudo)."
	fail root cli-not-writable "Cannot write to $CLI_DIR" "$_cr_why" \
		"Install for yourself only (no root needed), or rerun with root:" \
		"curl -fsSL $SCRIPT_URL | sh -s -- --cli" "curl -fsSL $SCRIPT_URL | sudo sh -s -- --cli --system"
}

# cli_method: the marker next to the binary that tells `kild update` the
# install is the script's (not a package manager's), and its channel and mirror.
cli_method() {
	_cm_extra=''
	[ "$CHANNEL" != stable ] && _cm_extra="$_cm_extra,\"channel\":\"$(json_str "$CHANNEL")\""
	[ "$BASE_URL" != "$DEFAULT_BASE_URL" ] && _cm_extra="$_cm_extra,\"baseUrl\":\"$(json_str "$BASE_URL")\""
	_cm_owner=0:0
	[ -z "$SUDO" ] && _cm_owner="$(id -u):$(id -g)"
	printf '{"method":"script"%s}\n' "$_cm_extra" | put "$CLI_METHOD" 0644 "$_cm_owner"
}

# cli_path_hint: say how to get CLI_DIR on PATH, or which other kild wins.
cli_path_hint() {
	CUR=path
	KILD_CMD=kild
	case ":$PATH:" in
	*":$CLI_DIR:"*)
		_ph=$(command -v kild 2>/dev/null)
		if [ -n "$_ph" ] && [ "$_ph" != "$CLI_BIN" ]; then
			warn path "Another kild comes first on your PATH: $_ph"
			detail "Typing kild runs that one. Remove it, or move $CLI_DIR earlier in PATH."
		fi
		;;
	*)
		KILD_CMD=$CLI_BIN
		warn path "$CLI_DIR is not on your PATH yet"
		case ${SHELL:-} in
		*/fish)
			detail "Run this once:"
			cmdl "fish_add_path $CLI_DIR"
			;;
		*/zsh)
			detail "Add it, then open a new terminal:"
			cmdl "echo 'export PATH=\"$CLI_DIR:\$PATH\"' >> ~/.zshrc"
			;;
		*)
			detail "Add it, then open a new terminal:"
			cmdl "echo 'export PATH=\"$CLI_DIR:\$PATH\"' >> ~/.bashrc"
			;;
		esac
		;;
	esac
}

cli_flow() {
	cli_paths
	if [ "$UNINSTALL" = 1 ]; then
		cli_uninstall
		return 0
	fi
	# As with a server, what nobody names stays as it is.
	_cf_c=$(json_get channel "$CLI_METHOD")
	case $_cf_c in beta | nightly) keep channel CHANNEL "$_cf_c" ;; esac
	keep_base "$(json_get baseUrl "$CLI_METHOD")"
	[ -n "$KEPT" ] && info cli "Kept from the install that is here:$KEPT"
	if cli_is_instance_bin; then
		fail cli instance-binary "$CLI_BIN is this machine's Kild instance" \
			"Its full kild already works as the CLI, and the client-only build in its place would stop the server." \
			"Let it manage other instances too, or install the CLI for your user only:" "kild mode user" "curl -fsSL $SCRIPT_URL | sh -s -- --cli"
	fi
	cli_root
	check_deps
	CUR=disk
	for _cd in "$CLI_DIR" "${TMPDIR:-/tmp}"; do
		while [ ! -d "$_cd" ]; do _cd=$(dirname "$_cd"); done
		_cf=$(disk_free "$_cd")
		if [ -n "$_cf" ] && [ "$_cf" -lt "$MIN_CLI_DISK_MB" ]; then
			fail disk disk-low "Only $_cf MB free on the disk holding $_cd" \
				"The download and the unpacked kild need about $MIN_CLI_DISK_MB MB (KILD_INSTALL_MIN_CLI_DISK_MB)." \
				"Free some space, or download and install elsewhere:" "TMPDIR=/var/tmp sh install.sh --cli --install-dir /path/with/space"
		fi
	done
	OLD_VER=''
	[ -x "$CLI_BIN" ] && OLD_VER=$(version_of "$CLI_BIN")
	[ "$DRY" = 0 ] && $SUDO rm -f "$CLI_DIR/.kild.new" 2>/dev/null # left by an interrupted run
	if [ -n "$BINARY" ]; then
		use_local_binary
	else
		check_net
		resolve_version
		if [ "$FORCE" = 0 ] && [ -n "$OLD_VER" ] && [ "$VERSION" = "$OLD_VER" ]; then
			ok cli "kild $OLD_VER (newest $CHANNEL) is already in $CLI_DIR: nothing to download"
			cli_method
			cli_path_hint
			return 0
		fi
		fetch_release
	fi
	if [ "$DRY" = 1 ]; then
		info cli "would install kild $VERSION to $CLI_BIN"
		rail
		ok 'done' "Dry run complete: nothing was changed"
		return 0
	fi
	CUR=binary
	check_runs "$NEW_FILE"
	NEW_VER=$(version_of "$NEW_FILE")
	CUR=cli
	if ! { run mkdir -p "$CLI_DIR" && run cp "$NEW_FILE" "$CLI_DIR/.kild.new" && run chmod 0755 "$CLI_DIR/.kild.new" &&
		run mv -f "$CLI_DIR/.kild.new" "$CLI_BIN"; } 2>"$STAGE/cli.err"; then
		$SUDO rm -f "$CLI_DIR/.kild.new" 2>/dev/null
		fail cli write-failed "Could not put kild in $CLI_DIR" "$(head -n 1 "$STAGE/cli.err") The disk is full, or the directory is read-only." \
			"Free space or pick another directory, then rerun:" "sh install.sh --cli --install-dir /path/to/bin"
	fi
	cli_method
	if [ -n "$OLD_VER" ] && [ "$OLD_VER" != "$NEW_VER" ]; then
		ok cli "Updated kild $OLD_VER -> $NEW_VER in $CLI_DIR"
	else
		ok cli "Installed kild $NEW_VER to $CLI_BIN"
	fi
	cli_path_hint
	rail
	{
		printf '%-14s%s\n' 'Link one' "$KILD_CMD link"
		printf '%-14s%s\n' 'Check setup' "$KILD_CMD doctor"
		printf '%-14s%s\n' 'Update later' "$KILD_CMD update"
		printf '%-14s%s\n' 'Uninstall' "curl -fsSL $SCRIPT_URL | sh -s -- --cli --uninstall$(cli_flags)"
	} | panel "kild $NEW_VER CLI is ready"
	printf '\n'
}

# cli_flags: the location flags to repeat in printed commands.
cli_flags() {
	[ "$SYSTEM" = 1 ] && printf ' --system'
	[ -n "$INSTALL_DIR" ] && printf ' --install-dir %s' "$INSTALL_DIR"
	return 0
}

cli_uninstall() {
	CUR=remove
	if [ ! -e "$CLI_BIN" ] && [ ! -e "$CLI_METHOD" ]; then
		info remove "Nothing to remove: no kild in $CLI_DIR$([ -n "$(cli_flags)" ] || printf ' (installed with --system or --install-dir? pass the same flag)')"
		return 0
	fi
	if cli_is_instance_bin; then
		fail remove instance-binary "$CLI_BIN belongs to this machine's Kild instance" \
			"--cli --uninstall only removes a CLI-only install." \
			"Remove the instance instead (its data stays):" "sh install.sh --uninstall"
	fi
	cli_root
	if [ "$YES" = 0 ] && [ "$DRY" = 0 ] && can_prompt; then
		confirm remove "Remove $CLI_BIN?" y || {
			info remove "Cancelled; nothing was changed"
			exit 0
		}
	fi
	run rm -f "$CLI_BIN" "$CLI_DIR/kild.previous" "$CLI_DIR/.kild.new" "$CLI_METHOD"
	ok remove "Removed $CLI_BIN"
	if [ "$SYSTEM" = 0 ] && [ -n "${HOME:-}" ]; then
		_cu_cfg=${XDG_CONFIG_HOME:-$HOME/.config}/kild _cu_cache=${XDG_CACHE_HOME:-$HOME/.cache}/kild
		[ "$GOOS" = darwin ] && _cu_cfg="$HOME/Library/Application Support/kild" _cu_cache=$HOME/Library/Caches/kild
		[ -d "$_cu_cache" ] && run rm -rf "$_cu_cache" && ok remove "Removed downloads cached in $_cu_cache"
		[ -d "$_cu_cfg" ] && info remove "Kept your linked instances and settings in $_cu_cfg (delete it to forget them)"
	fi
	rail
	ok 'done' "The kild CLI is uninstalled$([ "$DRY" = 1 ] && printf ' (dry run: nothing was changed)')"
}

# ------------------------------------------------------------------- demo ----
demo() {
	banner "installer $DOT demo"
	ok host "Linux amd64 $DOT Ubuntu 24.04 LTS $DOT systemd 255 $DOT cgroup v2"
	warn ports "Port 80 is used by nginx (pid 812): Kild's router cannot serve HTTPS until it is free"
	detail "Kild works without it (dashboard on :7680). To let Kild route your apps, stop the other web server:"
	cmdl "sudo systemctl disable --now nginx"
	answered ports "Run it now?" yes
	ok ports "Done (exit 0)"
	ok ports "Port 80 is free now"
	rail
	print_error fetch network-unreachable "Cannot reach the release server" \
		"The connection to github.com timed out after 5s: no internet route, or a firewall drops the traffic." \
		"Behind a proxy, export it and rerun:" "export HTTPS_PROXY=http://proxy.example:3128"
	rail
	panel "kild 0.1.0 is running" <<EOF
Open this link to create the owner account (works once):
>http://localhost:7680/setup?token=demo-token

Check host  kild doctor
Logs        journalctl -u kild -f
EOF
}

# ------------------------------------------------------------------- main ----
cleanup() {
	_rc=$?
	stop_spinner
	[ -n "$STAGE" ] && [ -d "$STAGE" ] && rm -rf "$STAGE"
	if [ "$_rc" = 130 ] && [ -z "${KILD_INSTALL_FAIL_AT:-}" ]; then
		printf '\n'
		warn stop "Interrupted. Rerun the same command: it picks up where this run stopped."
	fi
}

main() {
	parse_args "$@"
	ui_init
	if [ "$HELP" = 1 ]; then
		print_help
		exit 0
	fi
	if truthy "${KILD_INSTALL_DEMO:-}"; then
		demo
		exit 0
	fi
	if [ -n "$PRINT_UNIT" ]; then
		case $INIT in auto | none) INIT=systemd ;; esac
		case $PRINT_UNIT in
		docker-forward) render_fwd_unit ;;
		update-path) render_update_path_unit ;;
		*-run) render_launcher "${PRINT_UNIT%-run}" ;;
		*-log) render_runit "${PRINT_UNIT%-log}" log ;;
		*) render_service "$PRINT_UNIT" ;;
		esac
		exit 0
	fi
	trap cleanup EXIT
	trap 'exit 130' INT TERM HUP
	STAGE=$(mktemp -d "${TMPDIR:-/tmp}/kild-install.XXXXXX") || {
		ui_init
		fail host no-temp "Cannot create a temporary directory in ${TMPDIR:-/tmp}" "It is full, read-only or missing." "Point TMPDIR at a writable directory:" "TMPDIR=/var/tmp sh install.sh$(again_flags)"
	}

	_mode=install
	[ "$UNINSTALL" = 1 ] && _mode=uninstall
	[ "$UNINSTALL" = 1 ] && [ "$PURGE" = 1 ] && _mode="uninstall + purge"
	[ "$CLI_MODE" = 1 ] && _mode="CLI $_mode"
	[ "$NODE" = 1 ] && _mode="node $_mode"
	[ "$DRY" = 1 ] && _mode="$_mode $DOT dry run"
	banner "installer $DOT $_mode"

	detect_os_arch
	if [ "$CLI_MODE" = 1 ]; then
		cli_flow
		exit 0
	fi
	remember
	if [ "$UNINSTALL" = 1 ]; then
		need_root
		uninstall_flow
		exit 0
	fi
	check_host
	need_root
	check_role
	remember_rest
	check_deps
	check_resources
	if [ "$NODE" = 1 ]; then
		node_flow
		exit 0
	fi
	if [ "$NO_SYSTEMD" = 0 ]; then check_ports; fi
	install_flow
}

main "$@"
