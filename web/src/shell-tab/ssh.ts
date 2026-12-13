// The ssh command variants shown in SSH access, built from the gateway's
// answer (GET /v1/ssh?resourceId=): `ssh user@host [-p port]`.
import type { SshInfo } from "./api";

export interface SshVariants {
  ssh: string;
  forward: string;
  scp: string;
  sftp: string;
}

/** null when the server built no command (no resource, or the gateway is off). */
export function sshVariants(info: Pick<SshInfo, "command" | "user" | "host" | "port">): SshVariants | null {
  if (!info.command || !info.user) return null;
  const host = info.command.split("@")[1]?.split(" ")[0] ?? info.host ?? "";
  const target = `${info.user}@${host}`;
  const p = info.port && info.port !== 22 ? info.port : 0;
  return {
    ssh: info.command,
    forward: `ssh -N -L 8080:localhost:3000 ${target}${p ? ` -p ${p}` : ""}`,
    scp: `scp ${p ? `-P ${p} ` : ""}./file.txt ${target}:/app/`,
    sftp: `sftp ${p ? `-P ${p} ` : ""}${target}`,
  };
}
