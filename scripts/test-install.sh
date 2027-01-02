#!/bin/sh
# shellcheck shell=sh
#
# End-to-end tests for scripts/install.sh on a real Linux host with systemd
# (the owner's WSL distro, docs/21-p1-build.md). Run as root:
#
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/.../kild/scripts/test-install.sh [case...] </dev/null
#   … test-install.sh cleanup         remove everything named kild-install-*
#   UPDATE_GOLDEN=1 … test-install.sh golden    rewrite scripts/testdata/install/golden.txt
#   KILD_TEST_LOGS=/tmp/logs sh scripts/test-install.sh node    install.sh --node against
#                                     stand-ins: needs no root and no Linux (Git Bash works);
#                                     or tailnet_ask, tailnet_key, tailnet_tty: how it gets
#                                     onto the tailnet; or rerun_keeps, rerun_others: a server
#                                     installed again, or removed.
#                                     They can run side by side
#
# Needs two Linux builds made on Windows first (WSL has no Go):
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-X main.version=0.0.1-t" -o bin/linux/kild-install-v1 ./cmd/kild
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-X main.version=0.0.2-t" -o bin/linux/kild-install-v2 ./cmd/kild
# (GOARCH: the machine's own. scripts/test-riscv64.sh runs the cases that need no systemd for riscv64.)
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
case ${KILD_INSTALL_UNAME_M:-$(uname -m)} in aarch64 | arm64) A=arm64 ;; riscv64) A=riscv64 ;; *) A=amd64 ;; esac # what the builds are for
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
		tar -czf "$REL/v$v/kild_${v}_linux_$A.tar.gz" -C "$t" kild
		(cd "$REL/v$v" && sha256sum kild_*.tar.gz >SHA256SUMS)
		rm -rf "$t"
	done
	# v3: a "release" whose binary reports a version but crashes on start.
	mkdir -p "$t" "$REL/v$V3"
	# shellcheck disable=SC2016 # $1 belongs to the generated script, not to us
	printf '#!/bin/sh\ncase "$1" in version) echo "kild %s";; *) echo "simulated crash: kild %s cannot start" >&2; exit 1;; esac\n' "$V3" "$V3" >"$t/kild"
	chmod 755 "$t/kild"
	tar -czf "$REL/v$V3/kild_${V3}_linux_$A.tar.gz" -C "$t" kild
	(cd "$REL/v$V3" && sha256sum kild_*.tar.gz >SHA256SUMS)
	rm -rf "$t"
	# VBAD: the tarball changed after SHA256SUMS was written (corruption/tampering).
	mkdir -p "$REL/v$VBAD"
	cp "$REL/v$V1/kild_${V1}_linux_$A.tar.gz" "$REL/v$VBAD/kild_${VBAD}_linux_$A.tar.gz"
	(cd "$REL/v$VBAD" && sha256sum kild_*.tar.gz >SHA256SUMS)
	printf 'garbage' >>"$REL/v$VBAD/kild_${VBAD}_linux_$A.tar.gz"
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
	has 'Add three rules to DOCKER-USER'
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
	[ "$(fw_rules)" = 3 ] || bad "rules after install: $(fw_rules), want 3"
	grep -qxF -- 'DOCKER-USER -i kild-b+ -j ACCEPT' "$FW/rules" || bad "missing the -i rule"
	grep -qxF -- 'DOCKER-USER -o kild-b+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT' "$FW/rules" || bad "missing the conntrack rule"
	grep -qxF -- 'DOCKER-USER -i kild-m+ -j ACCEPT' "$FW/rules" || bad "missing the rule for other nodes"
	# Re-applying (what a Docker restart does) adds nothing: -C before -I.
	eval "$(sed -n 's/^ExecStart=//p' "$FWU")"
	[ "$(fw_rules)" = 3 ] || bad "rules after a second apply: $(fw_rules), want 3"
	systemctl restart kild-install-fw-docker-forward
	[ "$(fw_rules)" = 3 ] || bad "rules after unit restart: $(fw_rules), want 3"
	systemctl stop kild-install-fw-docker-forward
	[ "$(fw_rules)" = 0 ] || bad "rules after unit stop: $(fw_rules), want 0"
	systemctl start kild-install-fw-docker-forward
	# Rerun without the env twin: the existing unit is kept, not asked again.
	LOG=$LOGS/fwd-install-rerun.log
	# shellcheck disable=SC2046
	PATH=$FWP KILD_IPTABLES=$FW/bin/iptables KILD_DOCKER_FORWARD='' inst $(common fw 18709) --version "$V1"
	rc_is 0
	[ "$(fw_rules)" = 3 ] || bad "rules after rerun: $(fw_rules), want 3"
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
	[ "$(fw_rules)" = 3 ] || bad "rules after --docker-forward: $(fw_rules), want 3"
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
	inst --prefix /var/lib/kild-install-lb3 --name kild-install-lb3 --yes --no-systemd --binary "$REL/v$V2/kild_${V2}_linux_$A.tar.gz"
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

# A 32-bit system on a 64-bit kernel is told before anything is downloaded, a 64-bit one is not. It
# needs no systemd, so it runs in a container too (scripts/test-riscv64.sh).
c_userland() {
	D="--prefix /var/lib/kild-install-f --name kild-install-f --port 18706 --base-url file://$REL --version $V1 --yes --no-systemd"
	# shellcheck disable=SC2086 # $D is a flag list
	{
		KILD_INSTALL_UNAME_M=aarch64 KILD_INSTALL_ELF_CLASS=01 fails userland-32bit userland-32bit 1 $D
		has '64-bit image'
		has 'getconf LONG_BIT'
		begin userland-64bit
		KILD_INSTALL_UNAME_M=aarch64 KILD_INSTALL_ELF_CLASS=02 inst $D --dry-run
		rc_is 0
		hasnt 'This system is 32-bit'
		end
	}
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
		KILD_INSTALL_UNAME_S=Darwin KILD_INSTALL_UNAME_M=x86_64 fails arch-intel-mac arch-unsupported 1 --cli
		has 'Intel Macs'

		begin warn-riscv64
		KILD_INSTALL_UNAME_M=riscv64 inst $D --dry-run
		rc_is 0
		has 'riscv64 is experimental'
		has 'kild doctor --group host'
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
		has "kild_${V1}_linux_$A.tar.gz"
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

# ------------------------------------------------------------------- nodes ---
# install.sh --node, against stand-ins for kild, systemctl, sudo and friends in a
# directory of its own. It needs no root, no systemd, no build and no server, so
# it runs in Git Bash too:
#   KILD_TEST_LOGS=/tmp/kild-node-logs sh scripts/test-install.sh node
# The real agent and a real join are scripts/two-nodes.sh's part.
node_token() { printf 'kjn1_%064d_%026d_%s%032d' "$1" "$1" "$NSECRET" "$1"; }
nd_setup() {
	NT=$(mktemp -d "${TMPDIR:-/tmp}/kild-node-test.XXXXXX") || exit 1
	NSECRET=5ec4e75ec4e75ec4e75ec4e75ec4e75e # in every token below, so one grep finds a leak
	# Never the Tailscale of the machine this runs on.
	NPATH=$(printf '%s\n' "$PATH" | tr ':' '\n' | while IFS= read -r d; do { [ ! -e "$d/tailscale" ] && [ ! -e "$d/tailscale.exe" ]; } || [ -e "$d/sh" ] && printf '%s:' "$d"; done)
	mkdir -p "$NT/bin" "$NT/units"
	: >"$NT/joins"
	printf 'ID=debian\nPRETTY_NAME="Debian 13"\n' >"$NT/os-release"
	# A stand-in kild: `agent join` takes each token once, `agent status` answers
	# unless $NT/down exists, and says what is in $NT/link about the server.
	for v in 1 2 3; do
		cat >"$NT/kild-$v" <<EOF
#!/bin/sh
echo "kild \$*" >>"$NT/calls"
id=\${KILD_AGENT_STATE_DIR:-none}/node/identity.json
case "\$1 \${2:-}" in
version*) echo "kild 0.0.$v-t" ;;
"agent --help") echo "kild agent" ;;
"agent join")
	[ $v = 3 ] && { echo "unknown command" >&2; exit 1; }
	case " \$* " in *" --help "*) echo "  --server strings"; [ $v = 1 ] && echo "  --check"; exit 0 ;; esac
	t=\${KILD_JOIN_TOKEN:-none}
	echo "\${HTTPS_PROXY:-none} \${NO_PROXY:-none}" >"$NT/proxy"
	case " \$* " in *" --check "*)
		[ \${#t} = 161 ] || { echo "the check got no token" >&2; exit 1; }
		[ -e "$NT/way" ] && cat "$NT/way"
		[ -e "$NT/unreachable" ] || exit 0
		echo "Cloudflare Access asks for a sign-in" >&2
		exit 1
		;;
	esac
	if grep -qx "\$t" "$NT/joins" 2>/dev/null; then
		echo "this join token was already used" >&2
		exit 1
	fi
	echo "\$t" >>"$NT/joins"
	mkdir -p "\${id%/*}"
	printf '{\n  "nodeId": "nd_1",\n  "name": "edge-1",\n  "servers": []\n}\n' >"\$id"
	echo "joined as edge-1" >&2
	;;
"agent status")
	{ [ -e "$NT/down" ] || [ -e "$NT/down-$v" ]; } && exit 1
	echo "agent 0.0.$v-t on box (Debian, kernel 6, amd64)"
	[ -e "\$id" ] && printf '\nnode of another Kild:\n  * edge-1 (nd_1) %s to 10.0.0.1:7443\n    %s\n' "\$(cat "$NT/link" 2>/dev/null || echo connected)" "it was removed there"
	exit 0
	;;
esac
EOF
	done
	# systemctl and the tools a host has or lacks. Each notes how it was called.
	cat >"$NT/bin/systemctl" <<EOF
#!/bin/sh
echo "systemctl \$*" >>"$NT/calls"
[ -n "\${KILD_JOIN_TOKEN:-}\${JOIN_TOKEN:-}" ] && echo "systemctl got the token: $NSECRET" >>"$NT/calls"
case \$1 in --version) echo "systemd 257" ;; is-enabled | cat) exit 1 ;; is-active) echo active ;; show) echo 0 ;; esac
exit 0
EOF
	printf '#!/bin/sh\ncase $1 in -un) echo root ;; *) echo %s ;; esac\n' '${NT_UID:-0}' >"$NT/bin/id"
	# sudo as a distribution sets it up: it drops the caller's environment.
	printf '#!/bin/sh\necho "sudo $*" >>"%s/calls"\n[ "${NT_SUDO:-0}" = 1 ] || exit 1\n[ "$1" = -n ] && shift\nexec env -i PATH="$PATH" "$@"\n' "$NT" >"$NT/bin/sudo"
	for f in chown journalctl rc-service rc-update supervise-daemon crun runsc ip nft; do
		printf '#!/bin/sh\necho "%s $*" >>"%s/calls"\n' "$f" "$NT" >"$NT/bin/$f"
	done
	printf '[ "$1 $2" = "tailscale start" ] && echo NeedsLogin >"%s/ts"\nexit 0\n' "$NT" >>"$NT/bin/rc-service"
	# A stand-in tailscale: its state is in $NT/ts, and it takes the key $NT/tskey.
	cat >"$NT/bin/tailscale" <<EOF
#!/bin/sh
echo "tailscale \$*" >>"$NT/calls"
env | grep tskey- >>"$NT/calls"
case \$1 in
version) echo 1.90.0 ;;
status) [ -s "$NT/ts" ] && printf '{\n  "BackendState": "%s",\n  "Self": {\n    "DNSName": "edge-1.tail1.ts.net."\n  }\n}\n' "\$(cat "$NT/ts")" ;;
up)
	k=''
	case " \$* " in *" --auth-key=file:/dev/stdin "*) k=\$(cat /dev/stdin) ;; esac
	if [ -n "\$k" ]; then
		[ "\$k" = "\$(cat "$NT/tskey" 2>/dev/null)" ] || { echo "backend error: invalid key: \$k is not valid" >&2; exit 1; }
		rm "$NT/tskey" # it works once
	else
		echo "To authenticate, visit: https://login.tailscale.com/a/123"
		[ -e "$NT/ts-nobody" ] && exit 1
	fi
	echo Running >"$NT/ts"
	;;
esac
exit 0
EOF
	echo Running >"$NT/ts"
	chmod 755 "$NT"/bin/* "$NT"/kild-*
	T1=$(node_token 1) T2=$(node_token 2) T3=$(node_token 3)
}
nd_reset() { rm -rf "$NT/root" "$NT/units" "$NT"/down* "$NT/link" && mkdir -p "$NT/units" && : >"$NT/joins"; }
# nd_run ARGS...: sh ARGS with the stand-ins; NV picks the kild (1).
nd_run() {
	: >"$NT/calls"
	env PATH="$NT/bin:$NPATH" NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 KILD_INSTALL_NO_TTY=1 KILD_DOCKER_FORWARD=0 KILD_HEALTH_TIMEOUT="${NH:-5}" KILD_JOIN_WAIT=1 \
		KILD_INSTALL_UNAME_S="${NOS:-Linux}" KILD_INSTALL_UNAME_M="${NARCH:-x86_64}" KILD_INSTALL_OS_RELEASE="$NT/os-release" KILD_INSTALL_WSL=0 KILD_INSTALL_CONTAINER=0 \
		KILD_INSTALL_NO_SYSTEMD="${NNOSYSTEMD:-0}" KILD_INSTALL_INIT="${NINIT:-systemd}" KILD_UNIT_DIR="$NT/units" KILD_BINARY="$NT/kild-${NV:-1}" KILD_PREFIX="$NT/root" \
		"${KILD_TEST_SH:-sh}" "$@" >"$LOG" 2>&1
	RC=$?
	nd_secrets
}
nd_secrets() { if grep -rqs -e "$NSECRET" -e 'tskey-auth-[a-zA-Z0-9]' "$LOG" "$NT/calls" "$NT/root" "$NT/units"; then bad "a secret is in the output, a command line, the environment of a child or a file"; fi; }
nd() { nd_run "$INST" "$@" </dev/null; }
nj() { nd --node --server 10.0.0.1 --token "$@"; } # TOKEN [ARGS...]
nd_joins() { [ "$(grep -c . "$NT/joins")" = "$1" ] || bad "tokens handed to kild agent join: $(grep -c . "$NT/joins"), want $1"; }
nd_calls() { grep -q -- "$1" "$NT/calls" || bad "no call: $1"; }
nd_clean() { [ ! -e "$NT/root" ] && [ -z "$(ls "$NT/units")" ] || bad "it changed something: $(ls "$NT/root" "$NT/units")"; }
# nd_bad NAME TEXT ARGS...: exit 2 with TEXT, before anything changed.
nd_bad() {
	begin "node-usage-$1"
	_nb=$2
	shift 2
	nd "$@"
	rc_is 2
	has "$_nb"
	has ' fix '
	nd_clean
	end
}

c_node() {
	nd_setup
	NROOT=$NT/root
	NMARK=$NROOT/etc/kild/instances/kild.json
	NSTATE=$NROOT/var/lib/kild-agent

	# ---- what stops it before anything is installed ----
	for o in "port 8080" "user svc" "data-dir /x" "master-key-file /x" "with tailscale" "install-dir /x"; do
		# shellcheck disable=SC2086 # a flag and its value
		nd_bad "${o%% *}" "--node does not go with --${o%% *}" --node --server a --token "$T1" --$o
	done
	for o in no-agent cli system; do nd_bad "$o" "--node does not go with --$o" --node --server a --token "$T1" "--$o"; done
	KILD_PORT=8080 KILD_NO_AGENT=1 nd_bad env 'go with --port, --no-agent' --node --server a --token "$T1"
	nd_bad no-token 'The join token is missing' --node --server a
	has 'kild nodes add'
	nd_bad no-server "The server's address is missing" --node --token "$T1"
	nd_bad short 'was cut short' --node --server a --token "${T1%?}"
	has '160 characters instead of 161'
	nd_bad long 'has extra characters' --node --server a --token "${T1}0"
	nd_bad damaged 'is damaged' --node --server a --token "$(printf '%s' "$T1" | tr 5 X)"
	nd_bad not-a-token 'not a Kild join token' --node --server a --token hello
	nd_bad bare-token 'A join token without --token' --node --server a "$T1"
	nd_bad bad-server 'Bad --server' --node --server 'a;b' --token "$T1"
	has 'https://kild.example.com'
	nd_bad bad-via 'Bad --via: udp' --node --server a --token "$T1" --via udp
	nd_bad via-without-node '--server, --via, --login-server and --token only work with --node' --via http
	nd_bad both '--replace and --separate exclude each other' --node --server a --token "$T1" --replace --separate
	nd_bad replace-only 'need a join token' --node --replace
	nd_bad without-node '--server, --via, --login-server and --token only work with --node' --server a
	nd_bad unit 'A node has no server service' --node --print-unit server
	begin node-os
	NOS=Darwin nj "$T1"
	rc_is 1
	has 'A Kild node needs Linux'
	has 'sh -s -- --node --server 10.0.0.1 --token <token>'
	nd_clean
	end
	begin node-arch
	NARCH=armv7l nj "$T1"
	rc_is 1
	has 'arch-unsupported'
	nd_clean
	end
	begin node-no-root
	NT_UID=1000 nj "$T1"
	rc_is 1
	has 'sudo-needs-terminal'
	nd_clean
	end
	begin node-old-kild
	NV=3 nj "$T1"
	rc_is 1
	has "It has no 'kild agent join' command"
	nd_clean
	end
	begin node-dry-run
	nj "$T1" --dry-run
	rc_is 0
	has 'would write .*/units/kild-agent.service'
	has 'would run .* agent join .*--server 10.0.0.1'
	has 'Dry run complete'
	nd_joins 0
	nd_clean
	end

	# ---- a first join ----
	begin node-join
	nj "$T1" --server kild.example.com:7443
	rc_is 0
	has 'joined as edge-1'
	has 'node edge-1 is connected'
	has 'Its server is 10.0.0.1:7443'
	hasnt 'setup'
	nd_joins 1
	[ "$(cat "$NT/joins")" = "$T1" ] || bad "kild agent join got another token"
	nd_calls 'agent join .*--server 10.0.0.1,kild.example.com:7443 --wait 1s$'
	[ "$(ls "$NT/units")" = kild-agent.service ] || bad "service files: $(ls "$NT/units")"
	true_ grep -q '^Environment=KILD_UPDATE_BASE_URL=' "$NT/units/kild-agent.service" # the updater reads it there
	true_ grep -q '"dataDir":"[^"]*/var/lib/kild-agent".*"user":"root","agent":true,"node":true' "$NMARK"
	true_ grep -qx "joined_with=$(printf %026d 1)" "$NSTATE/.install-state"
	true_ grep -qx 'step=done' "$NSTATE/.install-state"
	_up=$(grep -n 'systemctl restart kild-agent' "$NT/calls" | head -n 1 | cut -d: -f1)
	_jo=$(grep -n 'kild agent join .*--wait' "$NT/calls" | head -n 1 | cut -d: -f1)
	[ "${_up:-0}" -gt 0 ] && [ "$_up" -lt "${_jo:-0}" ] || bad "the agent has to run before the join (start line ${_up:-none}, join line ${_jo:-none})"
	end
	begin node-server-unreachable # looked at before anything is installed, and the token is still good
	nd_reset
	: >"$NT/unreachable"
	nd --node --server https://kild.example.com --token "$T1"
	rc_is 1
	has 'Cloudflare Access asks for a sign-in'
	has 'server-unreachable'
	has 'nothing was installed'
	has 'sh install.sh --node --server https://kild.example.com --token <token>'
	hasnt 'containerd'
	nd_joins 0
	nd_clean
	rm -f "$NT/unreachable"
	nd --node --server https://kild.example.com --token "$T1"
	rc_is 0
	nd_calls 'agent join .*--server https://kild.example.com --check$'
	nd_calls 'agent join .*--server https://kild.example.com --wait 1s$'
	nd_joins 1
	end
	begin node-via # the way of the command, unless somebody picked the other one while TCP was blocked
	nd_reset
	nd --node --via tcp --server 192.168.1.5 --server https://kild.example.com --token "$T1"
	rc_is 0
	nd_calls 'agent join .*--via tcp --server 192.168.1.5,https://kild.example.com --check$'
	nd_calls 'agent join .*--via tcp --server 192.168.1.5,https://kild.example.com --wait 1s$'
	has 'Join the Kild at 192.168.1.5 over TCP'
	nd_reset
	echo http >"$NT/way"
	nd --node --via tcp --server 192.168.1.5 --server https://kild.example.com --token "$T1"
	rc_is 0
	nd_calls 'agent join .*--via http --server 192.168.1.5,https://kild.example.com --wait 1s$'
	has 'Join the Kild at https://kild.example.com over HTTP'
	rm -f "$NT/way"
	end
	begin node-via-tailscale # the same address over the tailnet: kild looks at this machine's Tailscale before anything is installed
	nd_reset
	nd --node --via tailscale --server 100.64.0.2 --server https://kild.example.com --token "$T1"
	rc_is 0
	nd_calls 'agent join .*--via tailscale --server 100.64.0.2,https://kild.example.com --check$'
	nd_calls 'agent join .*--via tailscale --server 100.64.0.2,https://kild.example.com --wait 1s$'
	has 'Join the Kild at 100.64.0.2 over Tailscale'
	nd_reset
	: >"$NT/unreachable"
	nd --node --via tailscale --server 100.64.0.2 --token "$T1"
	rc_is 1
	has 'nothing was installed'
	has 'sh install.sh --node --via tailscale --server 100.64.0.2 --token <token>'
	nd_joins 0
	nd_clean
	rm -f "$NT/unreachable"
	if grep -q 'tailscale up' "$NT/calls"; then bad "it touched a machine that is on the tailnet"; fi
	end
	begin node-proxy # sudo drops the environment, and nothing may show the password
	nd_reset
	NT_UID=1000 NT_SUDO=1 https_proxy="http://user:$NSECRET@proxy.example:3128" NO_PROXY=10.0.0.0/8 nj "$T1"
	rc_is 0
	[ "$(cat "$NT/proxy")" = "http://user:$NSECRET@proxy.example:3128 10.0.0.0/8" ] || bad "the join does not know the proxy"
	nd_reset
	nj "$T1"
	[ "$(cat "$NT/proxy")" = 'none none' ] || bad "a proxy from nowhere: $(cat "$NT/proxy")"
	end

	# ---- reruns ----
	begin node-rerun
	nj "$T1"
	rc_is 0
	has 'This machine is node edge-1 already'
	has 'node edge-1 is connected'
	hasnt 'was not needed'
	nd_joins 1
	hasnt 'Started kild-agent'
	end
	begin node-rerun-no-token
	NV=2 nd --node
	rc_is 0
	has 'Change kild 0.0.1-t to 0.0.2-t'
	has 'Started kild-agent'
	has 'This machine is node edge-1 already'
	nd_joins 1
	end
	begin node-other-token
	NV=2 nj "$T2"
	rc_is 0
	has 'so the join token was not needed'
	has '--token <token> --replace'
	nd_joins 1
	end
	begin node-replace
	NV=2 nj "$T2" --replace
	rc_is 0
	has 'in the place of node edge-1'
	nd_joins 2
	NV=2 nj "$T2" --replace # the same command once more: its token is spent
	rc_is 0
	has 'This machine is node edge-1 already'
	nd_joins 2
	end
	begin node-refused
	echo refused >"$NT/link"
	NV=2 nd --node
	rc_is 1
	has 'The server refuses node edge-1'
	has 'it was removed there'
	has 'sudo kild agent leave'
	echo connecting >"$NT/link"
	NV=2 nd --node
	rc_is 0
	has 'is not connected yet'
	rm -f "$NT/link"
	end
	begin node-rollback
	: >"$NT/down-1"
	NH=1 NV=1 nd --node
	rc_is 1
	has 'upgrade-rolled-back'
	[ "$("$NROOT/usr/local/bin/kild" version)" = 'kild 0.0.2-t' ] || bad "the previous kild is not back"
	rm -f "$NT/down-1"
	end
	begin node-server-refused
	KILD_NO_AGENT=1 nd --port 18749
	rc_is 1
	has 'This machine is a node of another Kild'
	has 'sh -s -- --node --prefix'
	end

	# ---- taking it off ----
	begin node-uninstall
	nd --uninstall --node
	rc_is 1
	has 'confirmation-needed'
	has 'kild nodes remove edge-1'
	has 'sudo kild agent leave'
	true_ test -f "$NT/units/kild-agent.service"
	nd --uninstall --yes # without --node: the marker says what it is
	rc_is 0
	has 'Kild is uninstalled'
	[ -z "$(ls "$NT/units")" ] || bad "left: $(ls "$NT/units")"
	[ ! -e "$NMARK" ] && [ ! -e "$NROOT/usr/local/bin/kild" ] || bad "the marker or the binary is still there"
	true_ test -f "$NSTATE/node/identity.json"
	nd --node # the kept certificate makes it the same node again
	rc_is 0
	has 'This machine is node edge-1 already'
	nd --uninstall --node --purge --yes
	rc_is 0
	[ ! -e "$NSTATE" ] || bad "--purge left $NSTATE"
	end
	begin node-uninstall-server
	mkdir -p "${NMARK%/*}"
	printf '{"name":"kild","port":7680}\n' >"$NMARK"
	nd --uninstall --node --yes
	rc_is 1
	has 'runs a Kild server, not a node'
	nj "$T1"
	rc_is 1
	has 'A Kild server is already installed on this machine'
	nd_joins 2
	true_ test -f "$NMARK"
	end

	# ---- runs that stop half-way ----
	begin node-resume
	for at in dirs binary units start health join; do
		nd_reset
		KILD_INSTALL_FAIL_AT=$at nj "$T1"
		rc_is 130
		nd_joins 0
		nj "$T1"
		rc_is 0
		# Stopped at the first step, there is no data directory yet to note it in.
		[ "$at" = dirs ] || has "A previous run stopped during '$at'"
		has 'node edge-1 is connected'
		nd_joins 1
	done
	end
	begin node-join-fails
	nd_reset
	echo "$T1" >"$NT/joins"
	nj "$T1"
	rc_is 1
	has 'already used'
	has 'join-failed'
	has 'kild nodes add'
	nj "$T3"
	rc_is 0
	has 'node edge-1 is connected'
	end
	begin node-unhealthy
	nd_reset
	: >"$NT/down"
	NH=1 nj "$T1"
	rc_is 1
	has 'health-failed'
	has 'The join token was not used'
	nd_joins 0
	end

	# ---- other ways to run it ----
	begin node-sudo
	nd_reset
	NT_UID=1000 NT_SUDO=1 nj "$T1"
	rc_is 0
	nd_joins 1
	[ "$(cat "$NT/joins")" = "$T1" ] || bad "sudo lost the token"
	end
	begin node-env
	nd_reset
	KILD_NODE=1 KILD_JOIN_SERVER='10.0.0.1, 10.0.0.2' KILD_JOIN_TOKEN=$T1 KILD_NAME=kild-x nd
	rc_is 0
	nd_joins 1
	nd_calls '--server 10.0.0.1,10.0.0.2 '
	true_ grep -qx 'Environment=KILD_NAME=kild-x' "$NT/units/kild-x-agent.service"
	end
	begin node-no-start
	nd_reset
	nj "$T1" --no-start
	rc_is 0
	has 'sudo systemctl start kild-agent'
	nd_calls 'agent join .*--wait 0'
	if grep -q 'systemctl restart' "$NT/calls"; then bad "--no-start started it"; fi
	end
	begin node-init-none
	nd_reset
	nj "$T1" --init none
	rc_is 0
	has 'agent --config'
	[ -z "$(ls "$NT/units")" ] || bad "it wrote $(ls "$NT/units")"
	end
	begin node-openrc
	nd_reset
	NINIT=openrc nj "$T1"
	rc_is 0
	has 'node edge-1 is connected'
	nd_calls 'rc-service kild-agent restart'
	[ "$(ls "$NT/units")" = kild-agent ] || bad "service files: $(ls "$NT/units")"
	true_ grep -q '"node":true,"svcDir":".*kild-agent.run","' "$NMARK" # what core/update reads
	end
	begin node-piped
	nd_reset
	nd_run -s -- --node --server 10.0.0.1 --token "$T1" <"$INST" # curl | sh
	rc_is 0
	has 'node edge-1 is connected'
	nd_joins 1
	end
	begin node-needs
	nd_reset
	if command -v containerd-shim-runc-v2 runsc crun runc >/dev/null; then
		echo '  (this machine has its own container runtime: what a bare one is told is not checked)'
		end
		rm -rf "$NT"
		return
	fi
	nj "$T1"
	rc_is 0
	has 'containerd is not installed: this machine joins'
	has 'sudo apt-get install -y containerd && sudo systemctl enable --now containerd'
	mv "$NT/bin/runsc" "$NT/bin/crun" "$NT"
	NARCH=aarch64 nj "$T1"
	mv "$NT/runsc" "$NT/crun" "$NT/bin"
	rc_is 0
	has 'gVisor (runsc) is not installed'
	has 'gvisor-archive-keyring.gpg'
	nd_reset
	nj "$T1" --only-builds
	rc_is 0
	has 'it builds images without containerd and gVisor'
	hasnt 'is not installed'
	end
	rm -rf "$NT"
}

# install.sh --node --via tailscale on a machine that is on no tailnet (D464).
nt_setup() {
	nd_setup
	NKEY=tskey-auth-kABC123CNTRL-0123456789abcdef
	nt() { nd --node --via tailscale --server 100.64.0.2 --token "$T1" "$@"; }
	nt_reset() { # STATE
		nd_reset
		echo "$1" >"$NT/ts"
		[ -n "$1" ] || : >"$NT/ts"
		echo "$NKEY" >"$NT/tskey"
		rm -f "$NT/ts-nobody"
	}
	nt_untouched() { if grep -q 'tailscale up\|tailscale set' "$NT/calls"; then bad "it changed Tailscale"; fi; }
}

# What it refuses, where it does nothing, and where nobody can be asked.
c_tailnet_ask() {
	nt_setup
	nd_bad login-server 'Bad --login-server' --node --via tailscale --server a --token "$T1" --login-server 'https://h.example.com;reboot'
	nd_bad login-server-scheme 'Bad --login-server' --node --via tailscale --server a --token "$T1" --login-server h.example.com
	# shellcheck disable=SC2016 # it must not run
	KILD_TAILSCALE_KEY='tskey-auth-a$(reboot)' nd_bad ts-key 'KILD_TAILSCALE_KEY is no Tailscale key' --node --via tailscale --server a --token "$T1"
	KILD_TAILSCALE_KEY=hello nd_bad ts-key-other 'KILD_TAILSCALE_KEY is no Tailscale key' --node --via tailscale --server a --token "$T1"
	KILD_TAILSCALE_UP_TIMEOUT=1m nd_bad ts-timeout 'KILD_TAILSCALE_UP_TIMEOUT must be a number' --node --via tailscale --server a --token "$T1"

	begin tailnet-on # nothing to do: the key stays unused
	for st in Running Starting NeedsMachineAuth; do
		nt_reset "$st"
		KILD_TAILSCALE_KEY=$NKEY nt --yes
		rc_is 0
		nt_untouched
		nd_joins 1
	done
	end
	begin tailnet-other-way # a key does nothing for a node that joins another way
	nt_reset NeedsLogin
	KILD_TAILSCALE_KEY=$NKEY nd --node --via tcp --server 10.0.0.1 --token "$T1" --yes
	rc_is 0
	nt_untouched
	end

	begin tailnet-no-terminal
	nt_reset NeedsLogin
	nt
	rc_is 1
	has 'This machine is on no tailnet, so nothing was installed'
	has 'There is no terminal to ask in'
	has 'sudo tailscale up$'
	nt_untouched
	nd_clean
	nd_joins 0
	nt --login-server https://h.example.com:8080
	has 'sudo tailscale up --login-server=https://h.example.com:8080$'
	nt --yes
	rc_is 1
	has 'This command has no key that signs it in'
	KILD_TAILSCALE_KEY=$NKEY nt
	rc_is 1
	has 'with --yes at its end'
	nt_untouched
	nt_reset Stopped
	KILD_TAILSCALE_KEY=$NKEY nt --yes
	rc_is 1
	has 'Tailscale is switched off on this machine, so nothing was installed'
	has 'Somebody did that on purpose'
	nt_untouched
	nt_reset ''
	nt
	rc_is 1
	has 'Tailscale does not run on this machine'
	end
	begin tailnet-dry-run
	nt_reset NeedsLogin
	KILD_TAILSCALE_KEY=$NKEY nt --yes --dry-run
	rc_is 0
	has 'This machine is on no tailnet; would ask: Sign in to the tailnet of that Kild?'
	nt_untouched
	nd_clean
	end
	rm -rf "$NT"
}

c_tailnet_key() { # with the key of the command, and without a word
	nt_setup
	begin tailnet-key
	for uid in 0 1000; do
		nt_reset NeedsLogin
		NT_UID=$uid NT_SUDO=1 KILD_TAILSCALE_KEY=$NKEY KILD_LOGIN_SERVER=https://h.example.com nt --yes
		rc_is 0
		nd_calls 'tailscale up --auth-key=file:/dev/stdin --timeout=60s --login-server=https://h.example.com$'
		has 'On the tailnet as edge-1.tail1.ts.net'
		has 'node edge-1 is connected'
		nd_joins 1
		[ ! -e "$NT/tskey" ] || bad "the key was not used"
	done
	end
	begin tailnet-key-refused
	nt_reset NeedsLogin
	rm "$NT/tskey"
	KILD_TAILSCALE_KEY=$NKEY nt --yes
	rc_is 1
	has 'The key of this command did not sign this machine in'
	has 'tskey-\.\.\.'
	has 'This machine is still on no tailnet, so Kild was not installed'
	nd_joins 0
	nd_clean
	end
	begin tailnet-key-then-unreachable # it says what stays
	nt_reset NeedsLogin
	: >"$NT/unreachable"
	KILD_TAILSCALE_KEY=$NKEY nt --yes
	rc_is 1
	has 'cannot join yet, so Kild was not installed, but this machine is on the'
	nd_clean
	rm -f "$NT/unreachable"
	end

	begin tailnet-install
	mv "$NT/bin/tailscale" "$NT/tailscale"
	if PATH="$NT/bin:$NPATH" command -v tailscale >/dev/null || [ -e /sys/class/net/tailscale0 ]; then
		echo '  (this machine has its own Tailscale: installing it is not checked)'
	else
		cat >"$NT/get-tailscale.sh" <<EOF
echo tailscale-install >>"$NT/calls"
env | grep tskey- >>"$NT/calls"
[ ! -e "$NT/no-distro" ] || { echo "Could not detect the distribution"; exit 1; }
cp "$NT/tailscale" "$NT/bin/tailscale"
echo NeedsLogin >"$NT/ts"
EOF
		export KILD_TAILSCALE_SCRIPT_URL="file://$NT/get-tailscale.sh"
		nt_reset ''
		nt
		rc_is 1
		has 'get-tailscale.sh | sh && sudo tailscale up$'
		nd_clean
		[ ! -e "$NT/bin/tailscale" ] || bad "it installed Tailscale without asking"
		: >"$NT/no-distro"
		KILD_TAILSCALE_KEY=$NKEY nt --yes
		rc_is 1
		has "Tailscale's own installer failed, so Kild was not installed"
		has 'Could not detect the distribution'
		rm "$NT/no-distro"
		KILD_TAILSCALE_KEY=$NKEY KILD_TAILSCALE_SCRIPT_URL=file:///nowhere/x.sh nt --yes
		rc_is 1
		has "Could not download Tailscale's installer, so nothing was installed"
		nd_joins 0
		KILD_TAILSCALE_KEY=$NKEY nt --yes
		rc_is 0
		has 'Installed Tailscale 1.90.0'
		has 'On the tailnet as edge-1.tail1.ts.net'
		nd_joins 1
		unset KILD_TAILSCALE_SCRIPT_URL
	fi
	cp "$NT/tailscale" "$NT/bin/tailscale"
	end

	begin tailnet-uninstall # Kild goes, Tailscale stays and that is said
	nt_reset Running
	nt
	# As core/nodes/link writes it: the way is tcp there.
	printf '{"nodeId":"node_1","name":"edge-1","servers":["100.64.0.2:7443","kild.tail1.ts.net:7443","https://kild.example.com"],"via":"tcp"}\n' >"$NT/root/var/lib/kild-agent/node/identity.json"
	nd --node --uninstall --yes
	rc_is 0
	has 'Tailscale stays as it is, so this machine is still on the tailnet'
	has 'sudo tailscale logout$'
	nt_untouched
	nt_reset Running
	nd --node --server 10.0.0.1 --token "$T1"
	printf '{"nodeId":"node_1","name":"edge-1","servers":["10.0.0.1:7443","https://100.example.com"],"via":"tcp"}\n' >"$NT/root/var/lib/kild-agent/node/identity.json"
	nd --node --uninstall --yes
	hasnt 'Tailscale stays'
	end

	begin tailnet-openrc # no systemd: its service is started by what is there, and the key is not blamed
	nt_reset ''
	: >"$NT/units/tailscale"
	NNOSYSTEMD=1 NINIT=openrc KILD_TAILSCALE_KEY=$NKEY nt --yes
	rc_is 0
	nd_calls 'rc-update add tailscale default'
	nd_calls 'rc-service tailscale start'
	has 'On the tailnet as edge-1.tail1.ts.net'
	nd_joins 1
	nt_reset ''
	: >"$NT/units/tailscale"
	NNOSYSTEMD=1 NINIT=openrc nt
	rc_is 1
	has 'Tailscale does not run on this machine, so nothing was installed'
	has 'sudo rc-update add tailscale default && sudo rc-service tailscale start && sudo tailscale up'
	nt_reset ''
	: >"$NT/units/tailscaled"
	mkdir -p "$NT/active"
	for f in sv svlogd setsid; do # it asks for them, and this machine may have none
		printf '#!/bin/sh\nexit 0\n' >"$NT/bin/$f"
		chmod +x "$NT/bin/$f"
	done
	export KILD_RUNIT_SVDIR="$NT/active"
	NNOSYSTEMD=1 NINIT=runit nt # Void installs the service and links it nowhere
	rc_is 1
	has "sudo ln -s $NT/units/tailscaled $NT/active/ && sleep 6 && sudo tailscale up"
	: >"$NT/active/tailscaled"
	NNOSYSTEMD=1 NINIT=runit nt
	has "sudo sv up $NT/active/tailscaled && sudo tailscale up"
	unset KILD_RUNIT_SVDIR
	NNOSYSTEMD=1 NINIT=sysvinit nt
	rc_is 1
	has 'sudo service tailscaled start && sudo tailscale up'
	hasnt 'sudo rc-'
	rm "$NT/units/tailscaled" "$NT/bin/sv" "$NT/bin/svlogd" "$NT/bin/setsid"
	nt_reset ''
	NNOSYSTEMD=1 NINIT=openrc KILD_TAILSCALE_KEY=$NKEY nt --yes
	rc_is 1
	has 'tailscaled did not start, so Kild was not installed'
	has "sudo sh -c 'tailscaled >/var/log/tailscaled.log"
	hasnt 'The key of this command'
	nt_untouched
	nd_joins 0
	end
	rm -rf "$NT"
}

c_tailnet_tty() {
	nt_setup
	begin tailnet-terminal
	if ! command -v script >/dev/null; then
		echo '  (no script(1) here: what it asks on a terminal is not checked)'
	else
		nt_tty() { # ANSWER [KEY]
			: >"$NT/calls"
			printf '%s\n%s\n' "$1" "$1" | KILD_TAILSCALE_KEY=${2:-} script -qec "env 'PATH=$NT/bin:$NPATH' NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 KILD_DOCKER_FORWARD=0 KILD_JOIN_WAIT=1 KILD_INSTALL_UNAME_S=Linux \
				KILD_INSTALL_UNAME_M=x86_64 KILD_INSTALL_OS_RELEASE=$NT/os-release KILD_INSTALL_WSL=0 KILD_INSTALL_CONTAINER=0 KILD_INSTALL_NO_SYSTEMD=0 KILD_INSTALL_INIT=systemd \
				KILD_UNIT_DIR=$NT/units KILD_BINARY=$NT/kild-1 KILD_PREFIX=$NT/root sh $INST --node --via tailscale --server 100.64.0.2 --token \$(cat $NT/t1)" "$LOG.raw" >/dev/null 2>&1
			RC=$?
			tr -d '\r' <"$LOG.raw" | sed '/^Script started/d' >"$LOG"
			rm -f "$LOG.raw" # util-linux writes the command, and with it the token's file name, on its first line
			nd_secrets
		}
		echo "$T1" >"$NT/t1"
		nt_reset NeedsLogin
		nt_tty y
		rc_is 0
		has 'This machine is on no tailnet. Sign in to the tailnet of that Kild? yes'
		has 'visit: https://login.tailscale.com/a/123'
		nd_calls '^tailscale up$'
		nd_joins 1
		nt_reset NeedsLogin
		nt_tty y "$NKEY"
		rc_is 0
		hasnt 'visit: https'
		nt_reset NeedsLogin
		rm "$NT/tskey" # refused: the link is there still
		nt_tty y "$NKEY"
		rc_is 0
		has 'did not sign this machine in'
		has 'visit: https'
		nt_reset Stopped
		nt_tty y "$NKEY"
		rc_is 0
		has 'Tailscale is switched off on this machine. Switch it on? yes'
		nd_calls '^tailscale up$'
		nt_reset NeedsLogin
		nt_tty n "$NKEY"
		nt_untouched
		nd_joins 0
		nt_reset NeedsLogin
		: >"$NT/ts-nobody"
		nt_tty y
		rc_is 1
		has 'Signing in did not finish'
	fi
	end
	rm -rf "$NT"
}

# sv ARGS...: install.sh for a server with the stand-ins. Only what ARGS say is given.
sv() {
	: >"$NT/calls"
	env PATH="$NT/bin:$NPATH" NO_COLOR=1 COLUMNS=100 LANG=C.UTF-8 KILD_INSTALL_NO_TTY=1 KILD_HEALTH_TIMEOUT=5 \
		KILD_INSTALL_UNAME_S=Linux KILD_INSTALL_UNAME_M=x86_64 KILD_INSTALL_OS_RELEASE="$NT/os-release" KILD_INSTALL_WSL=0 KILD_INSTALL_CONTAINER=0 \
		KILD_INSTALL_NO_SYSTEMD=0 KILD_INSTALL_INIT=systemd KILD_UNIT_DIR="$NT/units" KILD_BINARY="$NT/kild-${NV:-1}" \
		"${KILD_TEST_SH:-sh}" "$INST" --yes "$@" >"$LOG" 2>&1 </dev/null
	RC=$?
}
# sv_port PORT: what the unit and the marker say.
sv_port() {
	grep -qx "Environment=KILD_PORT=$1" "$NT/units/kild.service" || bad "the service is not on port $1: $(grep PORT "$NT/units/kild.service")"
	grep -q "\"port\":$1," "$SR/etc/kild/instances/kild.json" || bad "the marker is not on port $1"
}

# sv_setup: a server that was installed with flags of its own.
sv_setup() {
	nd_setup
	SR=$NT/root SD=$NT/srv/data
	printf '#!/bin/sh\ncase " $* " in *" -o "*) while [ "$1" != -o ]; do shift; done; echo "{\\"status\\":\\"ok\\"}" >"$2" ;; *) echo "{\\"status\\":\\"ok\\"}" ;; esac\n' >"$NT/bin/curl"
	for f in usermod useradd userdel ss; do printf '#!/bin/sh\n[ "$1" = --help ] && echo " --add-subuids"\necho "%s $*" >>"%s/calls"\n' "$f" "$NT" >"$NT/bin/$f"; done
	chmod 755 "$NT"/bin/*
	mkdir -p "$SR" "$NT/keys"
	echo key >"$NT/keys/master.key"

	sv --prefix "$SR" --data-dir "$SD" --port 18080 --user svc-a --master-key-file "$NT/keys/master.key" --no-agent --no-docker-forward
	rc_is 0
	sv_port 18080
	cp "$NT/units/kild.service" "$NT/was"
}

# A rerun changes only what it is told to.
c_rerun_keeps() {
	begin rerun-keeps-all
	sv_setup
	NV=2 sv # an upgrade
	rc_is 0
	true_ cmp "$NT/was" "$NT/units/kild.service"
	true_ cmp "$NT/kild-2" "$SR/usr/local/bin/kild"
	sv_port 18080
	[ "$(ls "$NT/units")" = kild.service ] || bad "service files: $(ls "$NT/units")"
	[ "$(ls "$NT/srv")" = data ] && [ ! -e "$SR/var/lib/kild" ] || bad "it made another data folder"
	end

	begin rerun-an-option-wins
	NV=2 sv --port 18081
	rc_is 0
	sv_port 18081
	[ "$(sed 's/18081/18080/g' "$NT/units/kild.service")" = "$(cat "$NT/was")" ] || bad "more than the port changed"
	NV=2 sv --agent
	rc_is 0
	NV=2 sv
	rc_is 0
	sv_port 18081
	true_ test -f "$NT/units/kild-agent.service"
	end

	begin rerun-key-gone # without it the line would go from the service, and the secrets with it
	mv "$NT/keys/master.key" "$NT/keys/away"
	cp "$NT/units/kild.service" "$NT/was"
	NV=2 sv
	rc_is 1
	has master-key-missing
	true_ cmp "$NT/was" "$NT/units/kild.service"
	mv "$NT/keys/away" "$NT/keys/master.key"
	end

	begin rerun-after-half-a-run
	KILD_INSTALL_FAIL_AT=units NV=2 sv --port 18082
	rc_is 130
	NV=2 sv
	rc_is 0
	sv_port 18082
	end
	rm -rf "$NT"
}

# What is not this install's stays, and root believes nothing that the service user can write.
c_rerun_others() {
	begin rerun-not-another-folder # a Kild without services beside one with them
	sv_setup
	sv --prefix "$NT/other" --init none
	rc_is 0
	if grep "^chown.*$SD" "$NT/calls"; then bad "it took the data of the other Kild"; fi
	sv --uninstall --purge --prefix "$NT/other"
	rc_is 0
	true_ test ! -e "$NT/other/var/lib/kild"
	true_ test -f "$SD/.install-state"
	true_ cmp "$NT/was" "$NT/units/kild.service"
	end

	begin purge-hostile-state # the service user names another user, and a range that is a command
	for sh in "${KILD_TEST_SH:-sh}" bash; do
		command -v "$sh" >/dev/null 2>&1 || continue
		printf 'step=done\nuser=victim\nuser_created=1\nsubuid_range=PATH[$(touch %s/pwned)]-7\nsubgid_range=1-PATH[$(touch %s/pwned)]\n' "$NT" "$NT" >"$SD/.install-state"
		cp -R "$NT/srv" "$NT/srv-copy" && cp -R "$NT/units" "$NT/units-copy" && cp -R "$SR" "$NT/root-copy"
		KILD_TEST_SH=$sh sv --uninstall --purge
		rc_is 0
		true_ test ! -e "$NT/pwned"
		if grep -e victim -e '^userdel' "$NT/calls"; then bad "it touched a user that the state file named"; fi
		true_ test ! -e "$SD"
		[ -z "$(ls "$NT/units")" ] || bad "left: $(ls "$NT/units")"
		rm -rf "$NT/srv" "$NT/units" "$SR" && mv "$NT/srv-copy" "$NT/srv" && mv "$NT/units-copy" "$NT/units" && mv "$NT/root-copy" "$SR"
	done
	end

	begin rerun-two-installs # one binary, and a name that is not the default one
	sv --name blue --prefix "$SR" --port 18090
	rc_is 0
	sv --uninstall --purge
	rc_is 0
	true_ test -x "$SR/usr/local/bin/kild"
	sv --prefix "$SR"
	rc_is 0
	[ "$(ls "$NT/units" | tr '\n' ' ')" = "blue-agent.service blue.service " ] || bad "service files: $(ls "$NT/units")"
	true_ grep -qx 'Environment=KILD_PORT=18090' "$NT/units/blue.service"
	end
	rm -rf "$NT"
}

# ------------------------------------------------------------------- main ----
if case "$*" in node | rerun_keeps | rerun_others | tailnet_ask | tailnet_key | tailnet_tty) true ;; *) false ;; esac then # stand-ins only: no root, no builds, nothing to clean up
	mkdir -p "$LOGS"
	"c_$1"
	echo "passed: $PASS  failed: $FAILN${FAILED:+ ($FAILED )}"
	[ "$FAILN" = 0 ]
	exit
fi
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

all="golden units help dryrun happy rerun rootless force upgrade rollback resume uninstall purge agentskip dockerfwd subid piped tty nosystemd local_binary userland rerun_keeps rerun_others node tailnet_ask tailnet_key tailnet_tty failures"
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
