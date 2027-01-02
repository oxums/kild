// Mock HTTP addresses of ports (?mock=1): production's Redis has two on its
// public TCP port, one in use and one switched off, and the Minecraft server one
// on its UDP port. They live in memory. Mirrors core/api/ops_tcphttp.go; a
// staged port is refused as there.
import { ApiError } from "@/api/api";
import type { PublicDomain } from "@/api/types";
import type { TcpAddressDetail } from "@/gen/api/types.gen";
import type { TcpHttpApi } from "@/tcphttp/api";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";

const lag = () => new Promise((r) => setTimeout(r, getSetting("ui.mock.latency_min")));
const VERSION = "0.4.0";
export const MOCK_TCP_PORT = 23817;

export function mockTcpHttp(now: () => number = Date.now): TcpHttpApi {
  const at = (ago: number) => new Date(now() - ago).toISOString();
  const make = (id: string, rest: Partial<TcpAddressDetail>): TcpAddressDetail => {
    const host = `${id}.apps.example.com`;
    return {
      id, projectId: "prj_example", environmentId: "env_prod", resourceId: "res_redis", service: "Redis", protocol: "tcp", publicPort: MOCK_TCP_PORT, port: 6379,
      form: "host", host, why: "a wildcard covers *.apps.example.com", url: `https://${host}`, command: `kild-tcp https://${host}`,
      disabled: false, serving: true, signIn: false, open: 0, clients: [], connections: 0, bytesIn: 0, bytesOut: 0, dropped: 0, createdBy: "usr_ada", createdAt: at(0),
      ...rest,
    };
  };
  let list = [
    make("redis-7k2xq9ab", {
      note: "Grace, for the migration", createdAt: at(3 * 86_400_000), lastUsedAt: at(40_000), lastUsedBy: "203.0.113.24", connections: 41, bytesIn: 3_400_000, bytesOut: 88_000_000, open: 2,
      clients: [
        { who: "203.0.113.24", ip: "203.0.113.24", since: at(42 * 60_000), bytesIn: 210_000, bytesOut: 9_800_000, dropped: 0 },
        { who: "203.0.113.24", ip: "203.0.113.24", since: at(40_000), bytesIn: 1_200, bytesOut: 5_400, dropped: 0 },
      ],
    }),
    make("redis-m4hw8tce", { note: "Contractor, first week of December", disabled: true, createdAt: at(18 * 86_400_000), lastUsedAt: at(11 * 86_400_000), lastUsedBy: "198.51.100.7", connections: 9, bytesIn: 61_000, bytesOut: 2_100_000 }),
    make("voice-t6nq3rdz", {
      environmentId: "env_sq", resourceId: "res_mc", service: "Minecraft", protocol: "udp", publicPort: 16872, port: 24454,
      note: "Voice chat from the office", createdAt: at(2 * 86_400_000), lastUsedAt: at(3_000), lastUsedBy: "203.0.113.24", connections: 12, bytesIn: 41_000_000, bytesOut: 126_000_000, dropped: 318, open: 1,
      clients: [{ who: "203.0.113.24", ip: "203.0.113.24", since: at(26 * 60_000), bytesIn: 6_200_000, bytesOut: 18_900_000, dropped: 41 }],
    }),
  ];
  const one = (id: string) => {
    const a = list.find((x) => x.id === id);
    if (!a) throw new ApiError(404, "No such address", "It was revoked, or the address has a typo. Ask whoever sent it for a new one, or make one in the service's Settings › Networking.", "not_found");
    return a;
  };
  return {
    list: async (envId) => (await lag(), list.filter((a) => a.environmentId === envId)),
    get: async (id) => (await lag(), one(id)),
    async create(resourceId, { publicPort, protocol = "tcp", note }) {
      await lag();
      const r = mockServer()?.headResource(resourceId);
      const d = ((r?.config?.domains ?? []) as PublicDomain[]).find((x) => x.kind === protocol && x.publicPort === publicPort);
      if (!r || !d) throw new ApiError(422, `No such ${protocol.toUpperCase()} port`, `${r?.name ?? "The service"} has no public ${protocol.toUpperCase()} port ${publicPort}. Add one in its Settings › Networking and apply the change, then make the address.`, "no_such_port");
      const a = make(`${protocol}-${Math.random().toString(36).slice(2, 10)}`, { environmentId: r.environmentId, resourceId, service: r.name, protocol, publicPort, port: d.port ?? 0, note });
      list = [a, ...list];
      return a;
    },
    async update(id, body) {
      await lag();
      const a = { ...one(id), ...body, ...(body.disabled ? { open: 0, clients: [] } : {}) };
      list = list.map((x) => (x.id === id ? a : x));
      return a;
    },
    async revoke(id) {
      await lag();
      one(id);
      list = list.filter((x) => x.id !== id);
    },
    client: async () => ({
      version: VERSION,
      page: "https://example.com/kild/releases",
      items: (["windows", "darwin", "linux"] as const).flatMap((os) =>
        (os === "darwin" ? (["arm64"] as const) : (["amd64", "arm64"] as const)).map((arch) => ({ os, arch, url: `https://example.com/kild/v${VERSION}/kild-tcp_${VERSION}_${os}_${arch}${os === "windows" ? ".zip" : ".tar.gz"}` })),
      ),
    }),
  };
}
