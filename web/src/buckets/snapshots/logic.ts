const COMMAND = /(?:sudo )?(?:apt-get|apt|dnf|yum|pacman|zypper|modprobe)\s[^);\n]*/;

/** The first shell command in a fix, ending at ")", ";" or the end of the text. */
export const commandIn = (fix: string | undefined) => COMMAND.exec(fix ?? "")?.[0]?.trim() || undefined;

/** The fix without its command (shown in its own copy box): drops "x needs: cmd" and "(cmd)". */
export function proseOf(fix: string, cmd: string | undefined): string {
  if (!cmd) return fix;
  return fix.replace(new RegExp(`\\s*(?:\\S+ needs:\\s*)?\\(?${cmd.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}\\)?`), "").trim();
}
