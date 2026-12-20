#!/bin/sh
# shellcheck shell=sh
#
# End-to-end tests for scripts/install.sh on a real Linux host with systemd
# (the owner's WSL distro, docs/21-p1-build.md). Run as root:
#
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/.../kild/scripts/test-install.sh [case...] </dev/null
#   … test-install.sh cleanup         remove everything named kild-install-*
#   UPDATE_GOLDEN=1 … test-install.sh golden    rewrite scripts/testdata/install/golden.txt
#
# Needs two Linux builds made on Windows first (WSL has no Go):
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-X main.version=0.0.1-t" -o bin/linux/kild-install-v1 ./cmd/kild
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-X main.version=0.0.2-t" -o bin/linux/kild-install-v2 ./cmd/kild
#
# Shared-host rules: every unit, user and directory is named kild-install-*,
# directories live under /var/lib/kild-install-* (not /tmp: PrivateTmp hides
# it from the units), ports are 18700-18749, and processes we start are stopped
# by PID. A trap runs the cleanup on every exit.
#
# Logs: one file per case in $KILD_TEST_LOGS (default /var/tmp/kild-install-logs).

set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
INST=$ROOT/scripts/install.sh
GOLDEN=$ROOT/scripts/testdata/install/golden.txt
LOGS=${KILD_TEST_LOGS:-/var/tmp/kild-install-logs}
REL=/var/lib/kild-install-release
PIDS=/var/lib/kild-install-release.pids
SVC=kild-install-svc
V1=0.0.1-t V2=0.0.2-t V3=0.0.3-t VBAD=0.0.9-t
PASS=0 FAILN=0 FAILED=''
# Suggested fixes install packages and change sysctls: never on this shared
# host, except in fix-missing-deps, which overrides it with a fake apt-get.
export KILD_NO_RUN_FIXES=1

# ------------------------------------------------------------------ helpers --
# Exactly what this harness creates, nothing else with the prefix: another
# session's kild-install-e2e (or anything not listed) is never touched.
NAMES="main resume askip fw nosd lb lb2 lb3 lb4 h f p t dry sub"
TUSERS="$SVC kild-install-sub"
cleanup() {
	for n in $NAMES; do
		for u in "kild-install-$n" "kild-install-$n-agent" "kild-install-$n-docker-forward"; do
			if [ -f "/etc/systemd/system/$u.service" ]; then
				systemctl disable --now "$u" >/dev/null 2>&1
				rm -f "/etc/systemd/system/$u.service"
			fi
			rm -f /etc/systemd/system/*.wants/"$u.service"
			systemctl reset-failed "$u" >/dev/null 2>&1
		done
		rm -rf "/var/lib/kild-install-$n"
	done
	rmdir /etc/systemd/system/docker.service.wants 2>/dev/null
	systemctl daemon-reload
	if [ -f "$PIDS" ]; then
		while read -r p; do kill "$p" 2>/dev/null; done <"$PIDS"
	fi
	rm -rf "$REL" "$PIDS" /var/lib/kild-install-key /var/lib/kild-install-osr /var/lib/kild-install-path-*
	for u in $TUSERS; do
		# Subordinate ranges of our own test users only (the installer normally removes them).
		for f in /etc/subuid /etc/subgid; do
			grep -q "^$u:" "$f" 2>/dev/null && sed -i "/^$u:/d" "$f"
		done
		id "$u" >/dev/null 2>&1 && userdel "$u" 2>/dev/null
		getent group "$u" >/dev/null && groupdel "$u" 2>/dev/null
	done
	return 0
}

bad() {
	FAILN=$((FAILN + 1))
	FAILED="$FAILED $CASE"
	printf '  FAIL %s: %s\n' "$CASE" "$1"
	printf '       log: %s\n' "$LOG"
	sed 's/^/       | /' "$LOG" | tail -n 25
}
good() { PASS=$((PASS + 1)); printf '  ok   %s\n' "$CASE"; }

# begin NAME: start a case; its checks call bad; finish with end.
begin() {
	CASE=$1
	LOG=$LOGS/$1.log
	CASE_FAILS=$FAILN
}
end() { [ "$FAILN" = "$CASE_FAILS" ] && good; }

# inst ARGS…: run the installer (dash), output to $LOG, status in $RC.
# No real agent by default: it would create containerd namespaces and host
# components that do not carry our kild-install- prefix on the shared host.
# No Docker FORWARD fix by default either (KILD_DOCKER_FORWARD=0): the owner's
# Docker Desktop chain must never be touched; c_dockerfwd uses a fake iptables.
inst() {
	env KILD_NO_AGENT="${KILD_NO_AGENT:-1}" KILD_DOCKER_FORWARD="${KILD_DOCKER_FORWARD-0}" NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 KILD_INSTALL_NO_TTY=1 KILD_HEALTH_TIMEOUT=40 KILD_NET_TIMEOUT=2 \
		sh "$INST" "$@" >"$LOG" 2>&1 </dev/null
	RC=$?
}
# common NAME PORT: flags for an isolated install named kild-install-NAME.
common() { printf '%s\n' --prefix "/var/lib/kild-install-$1" --name "kild-install-$1" --user "$SVC" --port "$2" --base-url "file://$REL" --yes; }

rc_is() { [ "$RC" = "$1" ] || bad "exit status $RC, want $1"; }
has() { grep -q -- "$1" "$LOG" || bad "output lacks: $1"; }
hasnt() { if grep -q -- "$1" "$LOG"; then bad "output should not contain: $1"; fi; }
true_() { "$@" || bad "check failed: $*"; }
subids() { cat /etc/subuid /etc/subgid | md5sum; }
subids_except() { grep -hv "^$1:" /etc/subuid /etc/subgid | md5sum; }
# no_overlap USER: USER's ranges overlap no other user's range in either file.
no_overlap() {
	cat /etc/subuid /etc/subgid | awk -F: -v u="$1" '{ n++; U[n] = $1; S[n] = $2; C[n] = $3 }
		END { for (i = 1; i <= n; i++) if (U[i] == u) for (j = 1; j <= n; j++)
			if (U[j] != u && S[i] < S[j] + C[j] && S[j] < S[i] + C[i]) bad = 1
			exit bad }'
}
state_of() { sed -n "s/^$2=//p" "/var/lib/kild-install-$1/var/lib/kild-install-$1/.install-state" 2>/dev/null; }
pid_of() { systemctl show -p MainPID --value "kild-install-$1"; }
ver_of() { "/var/lib/kild-install-$1/usr/local/bin/kild" version 2>/dev/null | awk '{print $2}' | sed 's/+.*//'; }
listing() { { find /var/lib/kild-install-* /etc/systemd/system -maxdepth 6 -name 'kild-install-*' -o -path '/var/lib/kild-install-*' 2>/dev/null; grep '^kild-install' /etc/passwd; } | grep -v -e kild-install-release -e "$LOGS" | sort; }

serve() { # PORT DIR: background http server, PID recorded
	(cd "$2" && exec python3 -m http.server "$1" --bind 127.0.0.1 >/dev/null 2>&1) &
	echo $! >>"$PIDS"
	i=0
	while [ $i -lt 50 ] && ! ss -ltnH "( sport = :$1 )" | grep -q .; do sleep 0.1; i=$((i + 1)); done
}
unserve() { kill "$1" 2>/dev/null; wait "$1" 2>/dev/null; }

# A PATH dir with symlinks to everything on PATH except the named commands.
path_without() {
	d=/var/lib/kild-install-path-$(printf '%s' "$*" | tr ' ' '-')
	rm -rf "$d"
	mkdir -p "$d"
	for dir in /usr/local/sbin /usr/local/bin /usr/sbin /usr/bin /sbin /bin; do
		[ -d "$dir" ] || continue
		for f in "$dir"/*; do
			n=${f##*/}
			{ [ -e "$d/$n" ] || [ -L "$d/$n" ]; } && continue
			skip=0
			for x in "$@"; do [ "$n" = "$x" ] && skip=1; done
			[ $skip = 0 ] && ln -s "$f" "$d/$n"
		done
	done
	chmod 755 "$d"
	printf '%s' "$d"
}

# ---------------------------------------------------------------- fixtures --
make_release() {
	for b in v1 v2; do
		[ -f "$ROOT/bin/linux/kild-install-$b" ] || {
			echo "missing $ROOT/bin/linux/kild-install-$b: build it on Windows first (see the top of this file)"
			exit 1
		}
	done
	rm -rf "$REL"
	mkdir -p "$REL"
	chmod 755 "$REL"
	t=$REL/.tmp
	for pair in "$V1:v1" "$V2:v2"; do
		v=${pair%%:*}
		mkdir -p "$t" "$REL/v$v"
		cp "$ROOT/bin/linux/kild-install-${pair##*:}" "$t/kild"
		chmod 755 "$t/kild"
		tar -czf "$REL/v$v/kild_${v}_linux_amd64.tar.gz" -C "$t" kild
		(cd "$REL/v$v" && sha256sum kild_*.tar.gz >SHA256SUMS)
		rm -rf "$t"
	done
	# v3: a "release" whose binary reports a version but crashes on start.
	mkdir -p "$t" "$REL/v$V3"
	# shellcheck disable=SC2016 # $1 belongs to the generated script, not to us
	printf '#!/bin/sh\ncase "$1" in version) echo "kild %s";; *) echo "simulated crash: kild %s cannot start" >&2; exit 1;; esac\n' "$V3" "$V3" >"$t/kild"
	chmod 755 "$t/kild"
	tar -czf "$REL/v$V3/kild_${V3}_linux_amd64.tar.gz" -C "$t" kild
	(cd "$REL/v$V3" && sha256sum kild_*.tar.gz >SHA256SUMS)
	rm -rf "$t"
	# VBAD: the tarball changed after SHA256SUMS was written (corruption/tampering).
	mkdir -p "$REL/v$VBAD"
	cp "$REL/v$V1/kild_${V1}_linux_amd64.tar.gz" "$REL/v$VBAD/kild_${VBAD}_linux_amd64.tar.gz"
	(cd "$REL/v$VBAD" && sha256sum kild_*.tar.gz >SHA256SUMS)
	printf 'garbage' >>"$REL/v$VBAD/kild_${VBAD}_linux_amd64.tar.gz"
	# Local-binary fixtures.
	mkdir -p "$REL/local" "$REL/local-signed" "$REL/wrongarch"
	cp "$ROOT/bin/linux/kild-install-v1" "$REL/local/kild"
	cp "$ROOT/bin/linux/kild-install-v1" "$REL/local-signed/kild"
	(cd "$REL/local-signed" && sha256sum kild >SHA256SUMS && printf '{}' >SHA256SUMS.sigstore.json)
	printf '\177ELF\002\001\001\000\000\000\000\000\000\000\000\000\002\000\267\000garbage' >"$REL/wrongarch/kild"
	chmod 755 "$REL/local/kild" "$REL/local-signed/kild" "$REL/wrongarch/kild"
	printf '%s\n' "$V1" >"$REL/stable.txt"
	chmod -R a+rX "$REL"
}

# ------------------------------------------------------------------- cases ---
c_golden() {
	begin golden
	{
		env NO_COLOR=1 COLUMNS=72 LANG=C.UTF-8 KILD_INSTALL_DEMO=1 sh "$INST"
		env NO_COLOR=1 COLUMNS=72 LANG=C.UTF-8 KILD_ASCII=1 KILD_INSTALL_DEMO=1 sh "$INST"
	} >"$LOG" 2>&1
	if [ "${UPDATE_GOLDEN:-0}" = 1 ]; then
		mkdir -p "$(dirname "$GOLDEN")"
		cp "$LOG" "$GOLDEN"
		echo "  (golden updated: $GOLDEN)"
	fi
	diff -u "$GOLDEN" "$LOG" >"$LOG.diff" 2>&1 || bad "differs from $GOLDEN (diff in $LOG.diff; UPDATE_GOLDEN=1 to accept)"
	# Colour samples for the report.
	env CLICOLOR_FORCE=1 COLORTERM=truecolor COLUMNS=72 LANG=C.UTF-8 KILD_INSTALL_DEMO=1 sh "$INST" >"$LOGS/sample-colour.log" 2>&1
	grep -q "$(printf '\033')\[" "$LOGS/sample-colour.log" || bad "CLICOLOR_FORCE=1 produced no colour"
	env NO_COLOR=1 CLICOLOR_FORCE=1 KILD_INSTALL_DEMO=1 sh "$INST" >"$LOGS/sample-nocolour.log" 2>&1
	if grep -q "$(printf '\033')\[" "$LOGS/sample-nocolour.log"; then bad "NO_COLOR did not win over CLICOLOR_FORCE"; fi
	end
}

c_units() {
	begin units
	sh "$ROOT/scripts/check-units.sh" >"$LOG" 2>&1
	RC=$?
	rc_is 0
	sh "$INST" --print-unit server --prefix /opt/x --name kx --port 9000 --user ku >>"$LOG" 2>&1
	has 'ExecStart=/opt/x/usr/local/bin/kild server --data /opt/x/var/lib/kx'
	has 'User=ku'
	has 'Environment=KILD_PORT=9000'
	has 'ReadWritePaths=/opt/x/var/lib/kx'
	hasnt 'LoadCredential='
	mkdir -p /var/lib/kild-install-key && printf k >/var/lib/kild-install-key/master.key
	sh "$INST" --print-unit server --master-key-file /var/lib/kild-install-key/master.key >>"$LOG" 2>&1
	has 'LoadCredential=kild-master-key:/var/lib/kild-install-key/master.key'
	sh "$INST" --print-unit agent >>"$LOG" 2>&1
	has 'KillMode=process'
	has 'Delegate=yes'
	if have_analyze; then systemd-analyze verify "$ROOT/deploy/systemd/kild.service" >>"$LOG" 2>&1 || true; fi
	end
}
have_analyze() { command -v systemd-analyze >/dev/null 2>&1; }

c_help() {
	begin help
	inst --help
	rc_is 0
	has '--uninstall'
	has 'KILD_VERSION'
	has '--with LIST'
	inst --port abc
	rc_is 2
	has 'Port must be a number'
	inst --purge
	rc_is 2
	has 'only works with --uninstall'
	inst --bogus
	rc_is 2
	has 'Unknown option: --bogus'
	inst --with tailscale,bogus
	rc_is 2
	has 'Unknown extra: bogus'
	end
}

c_dryrun() {
	begin dryrun
	before=$(listing)
	sub0=$(subids)
	# shellcheck disable=SC2046 # common prints one flag per line on purpose
	KILD_NO_AGENT=0 inst $(common dry 18704) --version "$V1" --dry-run
	rc_is 0
	has 'would run useradd'
	has 'would write /etc/systemd/system/kild-install-dry.service'
	has 'would write /etc/systemd/system/kild-install-dry-agent.service'
	has 'Dry run complete'
	has 'would run usermod --add-subuids'
	# Another init system (D194): the same dry run plans launchers and init
	# scripts instead of units. /tmp stands in for /etc/init.d, which not every
	# systemd host has; a dry run writes nothing there.
	# shellcheck disable=SC2046 # common prints one flag per line on purpose
	KILD_NO_AGENT=0 KILD_UNIT_DIR=/tmp inst $(common dry 18704) --version "$V1" --dry-run --init sysvinit
	rc_is 0
	has 'would write /tmp/kild-install-dry (mode 0755)'
	has 'would write /tmp/kild-install-dry-agent (mode 0755)'
	has 'usr/local/lib/kild/kild-install-dry.run (mode 0755)'
	hasnt 'would run systemctl'
	has 'Dry run complete'
	[ "$(subids)" = "$sub0" ] || bad "dry run changed /etc/subuid or /etc/subgid"
	after=$(listing)
	[ "$before" = "$after" ] || bad "dry run changed files: $(printf '%s\n%s' "$before" "$after" | sort | uniq -u | head -5 | tr '\n' ' ')"
	end
}

c_happy() {
	begin happy
	# shellcheck disable=SC2046
	inst $(common main 18701) --version "$V1"
	rc_is 0
	has 'Healthy'
	has 'setup?token='
	has "kild $V1 is running"
	true_ systemctl is-active --quiet kild-install-main
	[ "$(state_of main step)" = 'done' ] || bad "state step is '$(state_of main step)', want done"
	[ "$(ver_of main)" = "$V1" ] || bad "installed version $(ver_of main)"
	true_ test -f /var/lib/kild-install-main/var/lib/kild-install-main/setup-link
	true_ grep -q '"port":18701' /var/lib/kild-install-main/etc/kild/instances/kild-install-main.json # the install marker (instance mode)
	has "Gave $SVC subordinate IDs"
	grep -qE "^$SVC:[0-9]+:65536\$" /etc/subuid || bad "no 65536 range for $SVC in /etc/subuid"
	grep -qE "^$SVC:[0-9]+:65536\$" /etc/subgid || bad "no 65536 range for $SVC in /etc/subgid"
	no_overlap "$SVC" || bad "the new range overlaps an existing one"
	[ -n "$(state_of main subuid_range)" ] || bad "subuid_range not recorded in .install-state"
	[ "$(stat -c %U /var/lib/kild-install-main/var/lib/kild-install-main)" = "$SVC" ] || bad "data dir not owned by $SVC"
	# Colour sample of a real run (rerun = no-op, quick).
	# shellcheck disable=SC2046
	env KILD_DOCKER_FORWARD=0 CLICOLOR_FORCE=1 COLORTERM=truecolor COLUMNS=90 LANG=C.UTF-8 KILD_INSTALL_NO_TTY=1 sh "$INST" $(common main 18701) --version "$V1" >"$LOGS/sample-colour-rerun.log" 2>&1
	end
}

c_rerun() {
	begin rerun
	p1=$(pid_of main)
	sub0=$(subids)
	# shellcheck disable=SC2046
	inst $(common main 18701) --version "$V1"
	rc_is 0
	has 'has subordinate UID/GID ranges'
	[ "$(subids)" = "$sub0" ] || bad "rerun changed /etc/subuid or /etc/subgid"
	has 'no download'
	has 'unchanged'
	has 'Healthy'
	[ "$(pid_of main)" = "$p1" ] || bad "rerun restarted the service (pid $p1 -> $(pid_of main))"
	# latest via <base>/stable.txt resolves to the installed version: still a no-op.
	# shellcheck disable=SC2046
	inst $(common main 18701)
	rc_is 0
	has 'no download'
	end
}

c_force() {
	begin force
	p1=$(pid_of main)
	# shellcheck disable=SC2046
	inst $(common main 18701) --version "$V1" --force
	rc_is 0
	has 'Reinstall kild'
	has 'Healthy'
	[ "$(pid_of main)" != "$p1" ] || bad "--force did not restart the service"
	end
}

c_upgrade() {
	begin upgrade
	# shellcheck disable=SC2046
	inst $(common main 18701) --version "$V2"
	rc_is 0
	has "Upgrade kild $V1 -> $V2"
	has 'Database snapshot'
	has "kild $V2 answers"
	[ "$(ver_of main)" = "$V2" ] || bad "installed version $(ver_of main), want $V2"
	true_ test -x /var/lib/kild-install-main/usr/local/bin/kild.previous
	ls /var/lib/kild-install-main/var/lib/kild-install-main/backups/kild-$V1-*.db >/dev/null 2>&1 || bad "no snapshot in backups/"
	end
}

c_rollback() {
	begin rollback
	# shellcheck disable=SC2046
	inst $(common main 18701) --version "$V3"
	rc_is 1
	has 'rolling back'
	has 'upgrade-rolled-back'
	has 'journalctl -u kild-install-main -n 50'
	has 'simulated crash'
	[ "$(ver_of main)" = "$V2" ] || bad "after rollback version is $(ver_of main), want $V2"
	true_ systemctl is-active --quiet kild-install-main
	curl -fsS http://127.0.0.1:18701/v1/health >/dev/null || bad "not healthy after rollback"
	end
}

c_resume() {
	begin resume
	LOG=$LOGS/resume-1.log
	# shellcheck disable=SC2046
	KILD_INSTALL_FAIL_AT=units inst $(common resume 18702) --version "$V1"
	rc_is 130
	has 'Simulated interruption'
	[ "$(state_of resume step)" = units ] || bad "state step '$(state_of resume step)', want units"
	true_ test ! -f /etc/systemd/system/kild-install-resume.service
	LOG=$LOGS/resume-2.log
	# shellcheck disable=SC2046
	inst $(common resume 18702) --version "$V1"
	rc_is 0
	has "A previous run stopped during 'units'"
	has 'Healthy'
	[ "$(state_of resume step)" = 'done' ] || bad "state step '$(state_of resume step)' after resume"
	end
}

c_uninstall() {
	begin uninstall
	# shellcheck disable=SC2046
	inst --uninstall $(common resume 18702)
	rc_is 0
	has 'Kept /var/lib/kild-install-resume/var/lib/kild-install-resume'
	true_ test ! -f /etc/systemd/system/kild-install-resume.service
	true_ test ! -e /var/lib/kild-install-resume/usr/local/bin/kild
	true_ test ! -e /var/lib/kild-install-resume/etc/kild/instances/kild-install-resume.json
	true_ test -f /var/lib/kild-install-resume/var/lib/kild-install-resume/kild.db
	grep -q "^$SVC:" /etc/subuid || bad "uninstalling resume removed main's subuid range (not added by resume)"
	[ "$(state_of resume step)" = uninstalled ] || bad "state '$(state_of resume step)', want uninstalled"
	# Nothing left to remove: says so.
	# shellcheck disable=SC2046
	inst --uninstall $(common resume 18702)
	rc_is 0
	has 'Nothing to remove'
	# Confirmation without a terminal and without --yes fails, explains --yes.
	LOG=$LOGS/uninstall-noconfirm.log
	inst --uninstall --name kild-install-main --prefix /var/lib/kild-install-main
	rc_is 1
	has 'confirmation-needed'
	has 'sh install.sh --uninstall --yes'
	# Reinstall over the kept data, then purge.
	LOG=$LOGS/uninstall-reinstall.log
	# shellcheck disable=SC2046
	inst $(common resume 18702) --version "$V1"
	rc_is 0
	has 'Reusing the data kept'
	end
}

c_purge() {
	begin purge
	LOG=$LOGS/purge-noconfirm.log
	inst --uninstall --purge --name kild-install-resume --prefix /var/lib/kild-install-resume
	rc_is 1
	has 'Purge needs a typed confirmation'
	LOG=$LOGS/purge.log
	# shellcheck disable=SC2046
	inst --uninstall --purge $(common resume 18702)
	rc_is 0
	true_ test ! -d /var/lib/kild-install-resume/var/lib/kild-install-resume
	inst --uninstall --purge --yes --data-dir /var/lib
	rc_is 1
	has 'Refusing to delete /var/lib'
	# shellcheck disable=SC2046
	inst --uninstall --purge $(common main 18701)
	rc_is 0
	has "Removed the service user $SVC"
	has "Removed the subuid range"
	if grep -q "^$SVC:" /etc/subuid /etc/subgid; then bad "$SVC still has subordinate ranges"; fi
	if id "$SVC" >/dev/null 2>&1; then bad "user $SVC still exists"; fi
	end
}

c_agentskip() {
	begin agent-skip
	# v3 has no `agent` command: the unit is skipped with a hint, not written.
	# shellcheck disable=SC2046
	KILD_NO_AGENT=0 inst $(common askip 18707) --version "$V3" --no-start
	rc_is 0
	has 'Agent unit skipped'
	has 'not started (--no-start)'
	true_ test -f /etc/systemd/system/kild-install-askip.service
	true_ test ! -f /etc/systemd/system/kild-install-askip-agent.service
	if systemctl is-active --quiet kild-install-askip; then bad "--no-start started the service"; fi
	end
}

c_piped() {
	begin piped
	# `curl … | sh -s -- flags`: the script arrives on stdin.
	env KILD_DOCKER_FORWARD=0 NO_COLOR=1 KILD_INSTALL_NO_TTY=1 sh -s -- --prefix /var/lib/kild-install-p --name kild-install-p --port 18708 \
		--base-url "file://$REL" --version "$V1" --yes --dry-run <"$INST" >"$LOG" 2>&1
	RC=$?
	rc_is 0
	has 'Dry run complete'
	# The same under bash in POSIX mode (Fedora's sh).
	KILD_DOCKER_FORWARD=0 bash --posix "$INST" --prefix /var/lib/kild-install-p --name kild-install-p --port 18708 --base-url "file://$REL" \
		--version "$V1" --yes --dry-run >>"$LOG" 2>&1 </dev/null
	RC=$?
	rc_is 0
	end
}

c_tty() {
	begin tty
	# A real pseudo-terminal (script(1)): colour, spinner frames, and the
	# Continue? prompt answered with "y" typed on the terminal.
	printf 'y\n' | script -qec "env COLORTERM=truecolor TERM=xterm-256color LANG=C.UTF-8 KILD_NO_AGENT=1 sh $INST --prefix /var/lib/kild-install-t --name kild-install-t --base-url file://$REL --version $V1 --no-systemd" "$LOG.raw" >/dev/null 2>&1
	RC=$?
	tr -d '\r' <"$LOG.raw" >"$LOG"
	rc_is 0
	has 'Continue?'
	has 'is installed'
	grep -q "$(printf '\033')\[38;2;77;148;245m" "$LOG.raw" || bad "no truecolor accent on a TTY"
	grep -q "$(printf '\033')\[?25l" "$LOG.raw" || bad "no spinner (cursor hide) on a TTY"
	true_ test -x /var/lib/kild-install-t/usr/local/bin/kild
	end
}

# Docker FORWARD DROP fix against a fake, stateful iptables (rules kept in a
# file), so the real DOCKER-USER chain of Docker Desktop is never touched.
FW=/var/lib/kild-install-fw
fw_rules() { awk 'END { print NR }' "$FW/rules" 2>/dev/null || echo 0; }
fw_setup() {
	mkdir -p "$FW/bin"
	: >"$FW/calls"
	: >"$FW/rules"
	cat >"$FW/bin/iptables" <<'EOS'
#!/bin/sh
d=/var/lib/kild-install-fw
echo "$*" >>"$d/calls"
op=$1
shift
case $op in
-S) [ "$1" = FORWARD ] && echo "-P FORWARD DROP" ;;
-C) grep -qxF -- "$*" "$d/rules" ;;
-I) echo "$*" >>"$d/rules" ;;
-D) grep -qxF -- "$*" "$d/rules" || exit 1
	grep -vxF -- "$*" "$d/rules" >"$d/rules.n"
	mv "$d/rules.n" "$d/rules" ;;
esac
EOS
	printf '#!/bin/sh\nexit 0\n' >"$FW/bin/docker"
	chmod 755 "$FW/bin/iptables" "$FW/bin/docker"
}

c_dockerfwd() {
	fw_setup
	FWP=$FW/bin:$PATH
	FWU=/etc/systemd/system/kild-install-fw-docker-forward.service
	NOYES="--prefix $FW --name kild-install-fw --user $SVC --port 18709 --base-url file://$REL --version $V1"

	begin fwd-dry
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables KILD_DOCKER_FORWARD='' inst $(common fw 18709) --version "$V1" --dry-run
	rc_is 0
	has "would write $FWU"
	has 'would run systemctl start kild-install-fw-docker-forward'
	if grep -q -- '^-I' "$FW/calls"; then bad "dry run called iptables -I"; fi
	end

	begin fwd-no-terminal
	# shellcheck disable=SC2086
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables KILD_DOCKER_FORWARD='' inst $NOYES --dry-run
	rc_is 0
	has "Docker's FORWARD policy is DROP"
	has 'sh install.sh --docker-forward'
	hasnt "would write $FWU"
	end

	begin fwd-skip
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables inst $(common fw 18709) --version "$V1" --dry-run --no-docker-forward
	rc_is 0
	has 'not adding the Kild rules'
	hasnt "would write $FWU"
	end

	begin fwd-prompt
	printf 'n\n' | script -qec "env PATH=$FW/bin:/usr/sbin:/usr/bin:/sbin:/bin KILD_IPTABLES=$FW/bin/iptables KILD_NO_AGENT=1 LANG=C.UTF-8 NO_COLOR=1 sh $INST $NOYES --dry-run" "$LOG.raw" >/dev/null 2>&1
	RC=$?
	tr -d '\r' <"$LOG.raw" >"$LOG"
	rc_is 0
	has 'Add two rules to DOCKER-USER'
	has 'get through? no'
	hasnt "would write $FWU"
	printf 'y\n' | script -qec "env PATH=$FW/bin:/usr/sbin:/usr/bin:/sbin:/bin KILD_IPTABLES=$FW/bin/iptables KILD_NO_AGENT=1 LANG=C.UTF-8 NO_COLOR=1 sh $INST $NOYES --dry-run" "$LOG.raw" >/dev/null 2>&1
	tr -d '\r' <"$LOG.raw" >"$LOG"
	has 'get through? yes'
	has "would write $FWU"
	end

	begin fwd-install
	# --yes adds it; the real unit runs, against the fake iptables.
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables KILD_DOCKER_FORWARD='' inst $(common fw 18709) --version "$V1"
	rc_is 0
	has 'pass Docker'
	true_ systemctl is-active --quiet kild-install-fw-docker-forward
	true_ systemctl is-enabled --quiet kild-install-fw-docker-forward
	[ "$(fw_rules)" = 2 ] || bad "rules after install: $(fw_rules), want 2"
	grep -qxF -- 'DOCKER-USER -i kild-b+ -j ACCEPT' "$FW/rules" || bad "missing the -i rule"
	grep -qxF -- 'DOCKER-USER -o kild-b+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT' "$FW/rules" || bad "missing the conntrack rule"
	# Re-applying (what a Docker restart does) adds nothing: -C before -I.
	eval "$(sed -n 's/^ExecStart=//p' "$FWU")"
	[ "$(fw_rules)" = 2 ] || bad "rules after a second apply: $(fw_rules), want 2"
	systemctl restart kild-install-fw-docker-forward
	[ "$(fw_rules)" = 2 ] || bad "rules after unit restart: $(fw_rules), want 2"
	systemctl stop kild-install-fw-docker-forward
	[ "$(fw_rules)" = 0 ] || bad "rules after unit stop: $(fw_rules), want 0"
	systemctl start kild-install-fw-docker-forward
	# Rerun without the env twin: the existing unit is kept, not asked again.
	LOG=$LOGS/fwd-install-rerun.log
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables KILD_DOCKER_FORWARD='' inst $(common fw 18709) --version "$V1"
	rc_is 0
	[ "$(fw_rules)" = 2 ] || bad "rules after rerun: $(fw_rules), want 2"
	# --no-docker-forward removes unit and rules.
	LOG=$LOGS/fwd-install-remove.log
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables inst $(common fw 18709) --version "$V1" --no-docker-forward
	rc_is 0
	has 'Removed kild-install-fw-docker-forward.service'
	true_ test ! -f "$FWU"
	[ "$(fw_rules)" = 0 ] || bad "rules after --no-docker-forward: $(fw_rules), want 0"
	# Back on, then uninstall removes unit and rules.
	LOG=$LOGS/fwd-install-again.log
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables inst $(common fw 18709) --version "$V1" --docker-forward
	[ "$(fw_rules)" = 2 ] || bad "rules after --docker-forward: $(fw_rules), want 2"
	LOG=$LOGS/fwd-uninstall.log
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables inst --uninstall $(common fw 18709)
	rc_is 0
	has 'Stopped and removed kild-install-fw-docker-forward.service'
	true_ test ! -f "$FWU"
	true_ test ! -e /etc/systemd/system/docker.service.wants/kild-install-fw-docker-forward.service
	[ "$(fw_rules)" = 0 ] || bad "rules after uninstall: $(fw_rules), want 0"
	end

	begin net-deps
	p=$(path_without ip nft)
	# shellcheck disable=SC2046
	PATH=$p inst $(common fw 18709) --version "$V1" --dry-run
	rc_is 0
	has 'Missing ip nft: Kild installs, but the network bridge component'
	has 'sudo apt-get update && sudo apt-get install -y iproute2 nftables'
	end

	begin build-deps
	p=$(path_without newuidmap newgidmap)
	# shellcheck disable=SC2046
	PATH=$p KILD_INSTALL_USERNS_RESTRICT=1 inst $(common fw 18709) --version "$V1" --dry-run
	rc_is 0
	has 'Missing newuidmap newgidmap: Kild installs, but builds'
	has 'sudo apt-get install -y uidmap'
	has 'AppArmor blocks unprivileged user namespaces'
	has 'kernel.apparmor_restrict_unprivileged_userns=0'
	end
}

# Subordinate IDs when usermod fails, and with a usermod that has no
# --add-subuids (old shadow-utils, busybox): the installer edits the files.
c_subid() {
	SB=/var/lib/kild-install-sub/fake
	mkdir -p "$SB/fail" "$SB/old"
	# shellcheck disable=SC2016 # $1 belongs to the generated fake usermod
	printf '#!/bin/sh\n[ "$1" = --help ] && { echo "  -v, --add-subuids FIRST-LAST"; exit 0; }\necho "usermod: simulated failure: cannot lock /etc/subuid" >&2\nexit 1\n' >"$SB/fail/usermod"
	# shellcheck disable=SC2016 # $1 belongs to the generated fake usermod
	printf '#!/bin/sh\n[ "$1" = --help ] && { echo "Usage: usermod [options] LOGIN"; exit 0; }\nexit 2\n' >"$SB/old/usermod"
	chmod 755 "$SB/fail/usermod" "$SB/old/usermod"
	S="--prefix /var/lib/kild-install-sub --name kild-install-sub --user kild-install-sub --port 18710 --base-url file://$REL --version $V1 --yes --no-start"

	begin subid-fail
	# shellcheck disable=SC2086
	PATH=$SB/fail:$PATH inst $S
	rc_is 0
	has '(subid-failed)'
	has 'simulated failure'
	has 'sudo usermod --add-subuids'
	if grep -q '^kild-install-sub:' /etc/subuid; then bad "a range was added although usermod failed"; fi
	end

	begin subid-fallback
	others=$(subids_except kild-install-sub)
	mode=$(stat -c %a:%U /etc/subuid)
	# shellcheck disable=SC2086
	PATH=$SB/old:$PATH KILD_SUBID_COUNT=70000 inst $S
	rc_is 0
	has 'Gave kild-install-sub subordinate IDs'
	grep -qE '^kild-install-sub:[0-9]+:70000$' /etc/subuid || bad "no 70000 range in /etc/subuid"
	grep -qE '^kild-install-sub:[0-9]+:70000$' /etc/subgid || bad "no 70000 range in /etc/subgid"
	no_overlap kild-install-sub || bad "fallback range overlaps"
	[ "$(subids_except kild-install-sub)" = "$others" ] || bad "other users' lines changed"
	[ "$(stat -c %a:%U /etc/subuid)" = "$mode" ] || bad "/etc/subuid mode/owner changed"
	LOG=$LOGS/subid-fallback-rerun.log
	s0=$(subids)
	# shellcheck disable=SC2086
	PATH=$SB/old:$PATH KILD_SUBID_COUNT=70000 inst $S
	rc_is 0
	[ "$(subids)" = "$s0" ] || bad "rerun changed the subid files"
	LOG=$LOGS/subid-fallback-uninstall.log
	# shellcheck disable=SC2086
	PATH=$SB/old:$PATH inst --uninstall $S
	rc_is 0
	has 'Removed the subuid range'
	has 'Removed the subgid range'
	if grep -q '^kild-install-sub:' /etc/subuid /etc/subgid; then bad "fallback uninstall left the range"; fi
	[ "$(subids_except kild-install-sub)" = "$others" ] || bad "uninstall changed other users' lines"
	LOG=$LOGS/subid-fallback-purge.log
	# shellcheck disable=SC2086
	PATH=$SB/old:$PATH inst --uninstall --purge $S
	rc_is 0
	if id kild-install-sub >/dev/null 2>&1; then bad "kild-install-sub not removed by purge"; fi
	end
}

# The server unit's hardening must leave rootless BuildKit what it needs:
# a transient unit with exactly those settings, as the service user, maps the
# subuid range through newuidmap (unshare --map-auto), mounts a fresh /proc
# in a user namespace, sets a setuid bit and maps W+X memory. Each control
# re-adds one dropped option and must break it, proving the probe is real.
probe() { # NAME EXTRA-PROPERTY…
	_pn=$1
	shift
	_props=$(sed -n '/^\[Service\]/,/^\[Install\]/p' /etc/systemd/system/kild-install-main.service |
		grep -E '^[A-Za-z]+=' | grep -vE '^(Type|ExecStart|Restart|RestartSec|TimeoutStopSec|Environment|LoadCredential)=')
	_extra="$*"
	set --
	while IFS= read -r _l; do set -- "$@" -p "$_l"; done <<EOF
$_props
EOF
	for _x in $_extra; do set -- "$@" -p "$_x"; done
	systemd-run --quiet --wait --pipe --collect --unit="kild-install-probe-$$-$_pn" "$@" -- /bin/sh -c \
		'unshare --user --map-auto --map-root-user --mount --pid --fork --mount-proc sh -c "touch /tmp/kp && chmod u+s /tmp/kp && test -u /tmp/kp && cat /proc/self/uid_map" && python3 -c "import mmap; mmap.mmap(-1, 4096, prot=mmap.PROT_READ | mmap.PROT_WRITE | mmap.PROT_EXEC)" && echo ROOTLESS-OK' \
		>"$LOGS/rootless-$_pn.log" 2>&1 </dev/null
}
c_rootless() {
	begin rootless-unit
	LOG=$LOGS/rootless-unit.log
	if ! command -v newuidmap >/dev/null || ! unshare --help | grep -q map-auto; then
		echo "skipped: needs newuidmap and unshare --map-auto" >"$LOG"
		bad "cannot probe: newuidmap or unshare --map-auto missing"
		return
	fi
	probe ok
	cp "$LOGS/rootless-ok.log" "$LOG"
	has 'ROOTLESS-OK'
	start=$(sed -n "s/^$SVC:\([0-9]*\):.*/\1/p" /etc/subuid)
	grep -qE "^ *1 +$start +" "$LOG" || bad "uid_map does not use $SVC's subuid range ($start)"
	for c in NoNewPrivileges=yes RestrictSUIDSGID=yes MemoryDenyWriteExecute=yes RestrictNamespaces=yes CapabilityBoundingSet=CAP_NET_BIND_SERVICE; do
		probe "${c%%=*}" "$c"
		if grep -q ROOTLESS-OK "$LOGS/rootless-${c%%=*}.log"; then bad "control $c did not break the probe"; fi
		printf '%s -> %s\n' "$c" "$(grep -v ROOTLESS-OK "$LOGS/rootless-${c%%=*}.log" | tail -n 1)" >>"$LOG"
	done
	end
}

c_nosystemd() {
	begin nosystemd
	inst --prefix /var/lib/kild-install-nosd --name kild-install-nosd --port 18703 --version "$V1" --base-url "file://$REL" --yes --no-systemd
	rc_is 0
	has 'No services were written'
	has 'server --data /var/lib/kild-install-nosd/var/lib/kild-install-nosd --listen :18703'
	true_ test -x /var/lib/kild-install-nosd/usr/local/bin/kild
	true_ test ! -f /etc/systemd/system/kild-install-nosd.service
	end
}

c_local_binary() {
	begin local-binary
	inst --prefix /var/lib/kild-install-lb --name kild-install-lb --port 18705 --yes --no-systemd --binary "$REL/local/kild"
	rc_is 0
	has 'Not verified'
	inst --prefix /var/lib/kild-install-lb2 --name kild-install-lb2 --port 18705 --yes --no-systemd --binary "$REL/local-signed/kild"
	rc_is 0
	has 'matches SHA256SUMS next to it'
	has 'cosign is not installed'
	inst --prefix /var/lib/kild-install-lb3 --name kild-install-lb3 --yes --no-systemd --binary "$REL/local-signed/kild" --require-signature
	rc_is 1
	has 'cosign-missing'
	inst --prefix /var/lib/kild-install-lb3 --name kild-install-lb3 --yes --no-systemd --binary "$REL/local/kild" --sha256 0000000000000000000000000000000000000000000000000000000000000000
	rc_is 1
	has 'checksum-mismatch'
	inst --prefix /var/lib/kild-install-lb3 --name kild-install-lb3 --yes --no-systemd --binary "$REL/v$V2/kild_${V2}_linux_amd64.tar.gz"
	rc_is 0
	has 'matches SHA256SUMS next to it'
	inst --prefix /var/lib/kild-install-lb4 --name kild-install-lb4 --yes --no-systemd --binary "$REL/wrongarch/kild"
	rc_is 1
	has 'binary-broken'
	inst --yes --no-systemd --binary /nonexistent/kild
	rc_is 1
	has 'binary-missing'
	end
}

# Failure cases: each must print its what / why / fix.
fails() { # NAME ID EXIT ARGS… (with env already set by the caller)
	begin "fail-$1"
	_id=$2 _want=$3
	shift 3
	inst "$@"
	rc_is "$_want"
	has "($_id)"
	has '  why  '
	has '  fix  '
	end
}

c_failures() {
	D="--prefix /var/lib/kild-install-f --name kild-install-f --port 18706 --base-url file://$REL --version $V1 --yes"
	# shellcheck disable=SC2086 # $D is a flag list
	{
		KILD_INSTALL_UNAME_S=Darwin fails os-macos os-unsupported 1 $D
		KILD_INSTALL_UNAME_S=MINGW64_NT-10.0 fails os-windows os-unsupported 1 $D
		has 'wsl --install -d Ubuntu'
		KILD_INSTALL_UNAME_S=FreeBSD fails os-freebsd os-unsupported 1 $D
		KILD_INSTALL_UNAME_M=i686 fails arch-32bit arch-unsupported 1 $D
		KILD_INSTALL_UNAME_M=mips64 fails arch-other arch-unsupported 1 $D

		begin warn-riscv64
		KILD_INSTALL_UNAME_M=riscv64 inst $D --dry-run
		rc_is 0
		has 'riscv64 is experimental'
		end

		begin warn-unknown-distro
		printf 'ID=kildtestos\nPRETTY_NAME="Kild Test OS 1"\n' >/var/lib/kild-install-osr
		KILD_INSTALL_OS_RELEASE=/var/lib/kild-install-osr inst $D --dry-run
		rc_is 0
		has 'Kild Test OS 1'
		has 'Unknown distribution'
		end

		KILD_INSTALL_NO_SYSTEMD=1 KILD_INSTALL_WSL=0 KILD_INSTALL_CONTAINER=0 fails systemd-missing systemd-missing 1 $D
		has 'sh install.sh --init none'
		KILD_INSTALL_NO_SYSTEMD=1 KILD_INSTALL_WSL=1 fails systemd-wsl systemd-missing 1 $D
		has 'wsl --shutdown'
		has 'systemd=true'
		KILD_INSTALL_NO_SYSTEMD=1 KILD_INSTALL_WSL=0 KILD_INSTALL_CONTAINER=1 fails systemd-container systemd-missing 1 $D
		has 'looks like a container'

		begin warn-cgroup-v1
		KILD_INSTALL_CGROUP=v1 KILD_INSTALL_CONTAINER=0 inst $D --dry-run
		rc_is 0
		has 'cgroup v2 is not mounted'
		has 'systemd.unified_cgroup_hierarchy=1'
		end

		p=$(path_without tar gzip)
		PATH=$p fails missing-deps missing-deps 1 $D
		has 'Missing commands: tar gzip'
		has 'sudo apt-get update && sudo apt-get install -y tar gzip'
		hasnt 'Running the fix'
		# --yes runs a safe fix and the install goes on: a fake apt-get (no
		# real one on this PATH) links tar and gzip back in.
		begin fix-missing-deps
		p=$(path_without tar gzip apt-get)
		cat >"$p/apt-get" <<EOS
#!/bin/sh
[ "\$1" = install ] || exit 0
ln -sf $(command -v tar) $p/tar && ln -sf $(command -v gzip) $p/gzip
EOS
		chmod 755 "$p/apt-get"
		PATH=$p KILD_NO_RUN_FIXES=0 KILD_INSTALL_FAIL_AT=user inst $D
		rc_is 130
		has '(missing-deps)'
		has 'Running the fix (--yes'
		has 'Installed: tar gzip'
		has "Simulated interruption at step 'user'"
		end
		p=$(path_without curl wget)
		PATH=$p fails missing-downloader missing-deps 1 $D
		has 'Missing commands: curl'

		# Non-root: no sudo at all, then sudo that needs a password with no terminal.
		p=$(path_without sudo doas)
		begin fail-not-root
		LOG=$LOGS/fail-not-root.log
		runuser -u nobody -- env PATH="$p" NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 sh "$INST" $D >"$LOG" 2>&1 </dev/null
		RC=$?
		rc_is 1
		has '(not-root)'
		has "su -c"
		end
		# wsl.exe gives runuser a terminal, so sudo asks and refuses nobody.
		begin fail-sudo-denied
		runuser -u nobody -- env NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 sh "$INST" $D >"$LOG" 2>&1 </dev/null
		RC=$?
		rc_is 1
		has '(sudo-denied)'
		end
		begin fail-sudo-no-tty
		runuser -u nobody -- env KILD_INSTALL_NO_TTY=1 NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 sh "$INST" $D >"$LOG" 2>&1 </dev/null
		RC=$?
		rc_is 1
		has '(sudo-needs-terminal)'
		has 'sudo sh -s --'
		end

		KILD_INSTALL_MIN_DISK_MB=999999999 fails low-disk low-disk 1 $D
		has 'KILD_INSTALL_MIN_DISK_MB='
		begin warn-low-disk
		KILD_INSTALL_REC_DISK_MB=999999999 inst $D --dry-run
		rc_is 0
		has 'is recommended for builds'
		end
		KILD_INSTALL_MIN_MEM_MB=99999999 fails low-memory low-memory 1 $D
		has 'mkswap'
		begin warn-low-memory
		KILD_INSTALL_REC_MEM_MB=99999999 inst $D --dry-run
		rc_is 0
		has 'is recommended'
		end
	}

	# Busy port: our own python listener, stopped by PID.
	serve 18730 /var/lib/kild-install-release
	_busy=$!
	# shellcheck disable=SC2086
	fails port-in-use port-in-use 1 --prefix /var/lib/kild-install-f --name kild-install-f --port 18730 --base-url "file://$REL" --version "$V1" --yes
	has 'python3'
	has '--port 18731'
	begin warn-port-80
	# shellcheck disable=SC2086
	KILD_INSTALL_WARN_PORTS=18730 inst $D --dry-run
	rc_is 0
	has 'Port 18730 is used by python3'
	has 'sudo systemctl disable --now'
	end
	unserve "$_busy"

	# Network: unroutable address (timeout), unresolvable name, HTTP 404, latest over HTTP.
	F="--prefix /var/lib/kild-install-f --name kild-install-f --port 18706 --yes"
	# shellcheck disable=SC2086
	{
		fails no-internet network-unreachable 1 $F --version "$V1" --base-url http://192.0.2.1
		has 'timed out'
		has 'HTTPS_PROXY'
		has '--binary'
		fails dns network-unreachable 1 $F --version "$V1" --base-url http://kild-install.invalid
		has 'could not be resolved'
		HTTPS_PROXY=http://192.0.2.1:3128 fails proxy-note network-unreachable 1 $F --version "$V1" --base-url http://192.0.2.1
		has 'through the proxy'
	}
	serve 18732 "$REL"
	_http=$!
	# shellcheck disable=SC2086
	{
		fails http-404 release-not-found 1 $F --version 9.9.9 --base-url http://127.0.0.1:18732
		fails file-missing release-file-missing 1 $F --version 9.9.9 --base-url "file://$REL"
		begin http-latest
		inst $F --base-url http://127.0.0.1:18732 --dry-run
		rc_is 0
		has '127.0.0.1:18732 reachable'
		has "kild_${V1}_linux_amd64.tar.gz"
		end
		begin http-install
		inst --prefix /var/lib/kild-install-h --name kild-install-h --yes --no-systemd --base-url http://127.0.0.1:18732 --version "$V2"
		rc_is 0
		has "matches SHA256SUMS"
		end
	}
	unserve "$_http"

	# shellcheck disable=SC2086
	{
		fails checksum checksum-mismatch 1 $F --version "$VBAD" --base-url "file://$REL"
		has 'sha256sum --ignore-missing -c SHA256SUMS'
		has 'The download was deleted'
		fails require-signature signature-missing 1 $F --version "$V1" --base-url "file://$REL" --require-signature
	}
}

# ------------------------------------------------------------------- main ----
[ "$(id -u)" = 0 ] || { echo "run as root (wsl -d Ubuntu -u root -- sh $0)"; exit 1; }
if [ "${1:-}" = cleanup ]; then
	cleanup
	echo "cleaned up kild-install-*"
	exit 0
fi
mkdir -p "$LOGS"
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
cleanup
mkdir -p /var/lib/kild-install-release
make_release
: >"$PIDS"

all="golden units help dryrun happy rerun rootless force upgrade rollback resume uninstall purge agentskip dockerfwd subid piped tty nosystemd local_binary failures"
# shellcheck disable=SC2086 # the case list is space-separated words
[ $# = 0 ] && set -- $all
for c in "$@"; do
	echo "== $c"
	"c_$c"
done
echo
echo "passed: $PASS  failed: $FAILN${FAILED:+ ($FAILED )}"
echo "logs:   $LOGS"
[ "$FAILN" = 0 ]
