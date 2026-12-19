// The ssh command variants shown in SSH access, built from the gateway's
// answer (GET /v1/ssh?resourceId=): `ssh user@host [-p port]`.
import type { SshInfo } from "./api";

/**
 * The CLI's terminal (`kild <instance> shell`): a WebSocket over the API's HTTPS, so no SSH port has to be
 * reachable. The instance is named by this page's address, so the one line works whatever ID the CLI linked
 * it under, and a CLI that hasn't linked it yet signs in through the browser first (D184).
 */
export const cliShell = (resourceId: string, origin = location.origin) => `kild ${origin} shell ${resourceId}`;
/** Links this instance to the CLI once; after it, `kild <id> <command>` works too. */
export const cliLink = (origin = location.origin) => `kild link ${origin}`;

export interface SshVariants {
  ssh: string;
  forward: string;
  scp: string;
  sftp: string;
  /** A ~/.ssh/config entry: `ssh <alias>` then works, and VS Code Remote-SSH lists the alias. */
  config: string;
  alias: string;
}

/**
 * null when the server built no command (no resource, or the gateway is off).
 * `dir` is where the scp example copies to ("" = the login user's home).
 */
export function sshVariants(info: Pick<SshInfo, "command" | "user" | "host" | "port">, dir = "/app/"): SshVariants | null {
  if (!info.command || !info.user) return null;
  const host = info.command.split("@")[1]?.split(" ")[0] ?? info.host ?? "";
  const target = `${info.user}@${host}`;
  const p = info.port && info.port !== 22 ? info.port : 0;
  const alias = `kild-${info.user.replace(/[^\w-]/g, "-")}`;
  return {
    ssh: info.command,
    forward: `ssh -N -L 8080:localhost:3000 ${target}${p ? ` -p ${p}` : ""}`,
    scp: `scp ${p ? `-P ${p} ` : ""}./file.txt ${target}:${dir}`,
    sftp: `sftp ${p ? `-P ${p} ` : ""}${target}`,
    config: [`Host ${alias}`, `  HostName ${host}`, ...(p ? [`  Port ${p}`] : []), `  User ${info.user}`].join("\n"),
    alias,
  };
}
