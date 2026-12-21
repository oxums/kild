// Mock kild connect (?mock=1, D211): production has four devices (your laptop
// in tunnel mode and live now, your desktop in ports mode gone quiet, Grace's
// laptop in tunnel mode never seen yet, Grace's http-mode laptop live with
// traffic, D312), so the live dot, "47m ago", "Not yet", addresses, keys and Revoke
// all show; staging has a gateway that cannot listen (the ports warning); the
// side-quest environment has no devices (the empty state). The switch, the
// modes and the gateway settings come from the settings store; devices live in
// memory, so Revoke removes the row. Mirrors core/api/ops_connect.go.
import { ApiError } from "@/api/api";
import { HEARTBEAT_DEFAULT_MS, SETTING_ENABLED, SETTING_HEARTBEAT, SETTING_MODES } from "@/connect/logic";
import type { ConnectInfo, ConnectModes, ConnectPeerView } from "@/connect/types";
import { getSetting, resolvedSetting, settingDef } from "@/settings/store";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function lag() {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  await sleep(lo + Math.random() * Math.max(0, hi - lo));
}

/** A server setting as the store has it; the demo's settings carry no connect.* or sshgw.* defs, so fallback stands in for the server default. */
function setting<T>(key: string, fallback: T): T {
  const v = resolvedSetting(key)?.value ?? settingDef(key)?.default;
  return v === undefined || v === null ? fallback : (v as T);
}

const HOST = "kild.example.com";
const ME = { id: "usr_ada", name: "Ada Lovelace" };
const GRACE = { id: "usr_grace", name: "Grace Hopper" };
const MIN = 60_000;
const HOUR = 60 * MIN;

/** The seeded environments (mock/data.ts): names for the command, and what each shows. */
const ENVS: Record<string, { project: string; name: string; index: number; gateway?: string; empty?: boolean }> = {
  env_prod: { project: "example-project", name: "production", index: 3 },
  env_staging: {
    project: "example-project",
    name: "staging",
    index: 4,
    gateway:
      "cannot listen on :2222 (listen tcp :2222: bind: address already in use). Another program uses the port (check: ss -ltnp 'sport = 2222'), or ports under 1024 need root. Set sshgw.listen to a free address, e.g. :2223, and restart kild",
  },
  env_sq: { project: "side-quest", name: "production", index: 5, empty: true },
};

/** A device; live ones are re-stamped on every read, as if their CLI kept beating. */
interface MockPeer {
  peer: Omit<ConnectPeerView, "mine">;
  live: boolean;
  /** Bytes per second each way while live. */
  rate?: [number, number];
}

export function mockConnect(now: () => number = Date.now) {
  const t0 = now();
  const at = (ago: number) => new Date(t0 - ago).toISOString();
  const ttl = () => setting("connect.peer.ttl", 12 * HOUR);
  const devices = new Map<string, MockPeer[]>();
  const tunnels = new Set<string>();

  const seed = (envId: string): MockPeer[] => {
    const env = ENVS[envId];
    if (env?.empty) return [];
    const block = `10.249.${env?.index ?? 3}`;
    const base = { projectId: envId === "env_sq" ? "prj_sidequest" : "prj_example", environmentId: envId };
    const list: MockPeer[] = [
      {
        live: true,
        rate: [2_400, 58_000],
        peer: { ...base, id: `cpr_${envId}_1`, userId: ME.id, userName: ME.name, device: "ada-mbp", system: "darwin/arm64", mode: "tunnel", address: `${block}.7`, publicKey: "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg=", createdAt: at(42 * MIN), expiresAt: at(42 * MIN - ttl()), rxBytes: 18_400_000, txBytes: 412_000_000 },
      },
      {
        live: false,
        peer: { ...base, id: `cpr_${envId}_2`, userId: GRACE.id, userName: GRACE.name, device: "grace-thinkpad", system: "linux/amd64", mode: "tunnel", address: `${block}.9`, publicKey: "HIgo9xNzJMWLKASShiTqIybxZ0U3wGLiUeJ1PKf8ykw=", createdAt: at(20_000), expiresAt: at(20_000 - ttl()), rxBytes: 0, txBytes: 0 },
      },
      {
        live: false,
        peer: { ...base, id: `cpr_${envId}_3`, userId: ME.id, userName: ME.name, device: "ada-desktop", system: "windows/amd64", mode: "ports", createdAt: at(3 * HOUR), expiresAt: at(3 * HOUR - ttl()), lastSeenAt: at(47 * MIN), rxBytes: 3_100_000, txBytes: 96_500_000 },
      },
      {
        live: true,
        rate: [900, 12_000],
        peer: { ...base, id: `cpr_${envId}_4`, userId: GRACE.id, userName: GRACE.name, device: "grace-air", system: "darwin/arm64", mode: "http", createdAt: at(5 * HOUR), expiresAt: at(5 * HOUR - ttl()), rxBytes: 1_250_000, txBytes: 27_800_000 },
      },
    ];
    if (list.some((d) => d.peer.mode === "tunnel")) tunnels.add(envId);
    return list;
  };
  const of = (envId: string) => {
    if (!devices.has(envId)) devices.set(envId, seed(envId));
    return devices.get(envId)!;
  };

  const view = (d: MockPeer): ConnectPeerView => {
    const mine = d.peer.userId === ME.id;
    if (!d.live) return { ...d.peer, mine };
    // Half a heartbeat ago, so it reads Live whatever connect.heartbeat.interval is.
    const t = now();
    const secs = (t - Date.parse(d.peer.createdAt)) / 1000;
    const [rx, tx] = d.rate ?? [0, 0];
    return {
      ...d.peer,
      mine,
      lastSeenAt: new Date(t - setting(SETTING_HEARTBEAT, HEARTBEAT_DEFAULT_MS) / 2).toISOString(),
      expiresAt: new Date(t + ttl()).toISOString(), // the CLI renews it while it runs
      rxBytes: Math.round(d.peer.rxBytes + rx * secs),
      txBytes: Math.round(d.peer.txBytes + tx * secs),
    };
  };

  const gateway = (envId: string): string | undefined => {
    if (!setting("sshgw.enabled", true)) return "Ports mode runs through it. An admin turns it on with kild config set sshgw.enabled true (then restart Kild), or use --mode http (the dashboard's own address) or --mode tunnel.";
    const fixed = ENVS[envId]?.gateway;
    if (fixed) return fixed;
    if (!setting("sshgw.forward.enabled", true))
      return "Ports mode forwards through the SSH gateway, and sshgw.forward.enabled is off for this environment. Turn it on: kild config set sshgw.forward.enabled true.";
    return undefined;
  };

  return {
    async info(envId: string): Promise<ConnectInfo> {
      await lag();
      const env = ENVS[envId];
      const list = of(envId); // seeds first, which also marks the tunnel
      const host = setting("connect.wireguard.host", "") || HOST;
      return {
        available: true,
        // The server's default is off; the demo starts on so every part of the card shows. A value set in the store wins.
        enabled: setting(SETTING_ENABLED, true),
        modes: setting<ConnectModes>(SETTING_MODES, "all"),
        gateway: gateway(envId),
        tunnel: tunnels.has(envId) ? `${host}:${setting("connect.wireguard.port", 51820) + (env?.index ?? 0)}` : undefined,
        command: `kild connect ${env?.name ?? envId} --project ${env?.project ?? "example-project"}`,
        canManage: true,
        devices: list
          .map(view)
          .sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt)),
      };
    },
    async revoke(peerId: string): Promise<void> {
      await lag();
      for (const [envId, list] of devices) {
        if (!list.some((d) => d.peer.id === peerId)) continue;
        devices.set(envId, list.filter((d) => d.peer.id !== peerId));
        return;
      }
      throw new ApiError(404, "No such device", "It was revoked or expired already, so it has no access left. Refresh the list to see the devices connected now.", "not_found");
    },
  };
}
