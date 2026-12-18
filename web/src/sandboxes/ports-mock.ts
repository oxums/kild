// The in-browser exposed ports (?mock=1), faithful to core/sandbox ports.go:
// the generated host, private by default with one access token per sandbox,
// the limits and errors (what/why/fix), the state following the sandbox's,
// a few pretend listeners so the "listening → Expose" hints show, and the
// publisher (D126): via picks the base (default net.publish.sandbox_ports),
// and exposing again with another via moves the port.
import { ApiError } from "@/api/api";
import { mockBaseOf } from "@/publishing/mock";
import type { ListeningPort, PortExpose, Sandbox, SandboxesApi, SandboxPort, SandboxPortExposed } from "./api";
import { openUrl, portState } from "./ports-logic";

const MAX = 10; // sandbox.ports.max_per_sandbox

type Ctx = {
  find(id: string): Sandbox;
  save(s: Sandbox): Sandbox;
  wait(): Promise<unknown>;
};

/** Sets every port's state from its sandbox's (call before each save). */
export function refreshPorts(s: Sandbox & { portErrors?: Record<number, string> }) {
  for (const p of s.ports ?? []) Object.assign(p, portState(s.state, s.portErrors?.[p.port]));
}

export function mockPorts({ find, save, wait }: Ctx): Pick<SandboxesApi, "ports" | "expose" | "unexpose" | "listening"> {
  const tokens = new Map<string, string>();
  const token = (id: string) => {
    let t = tokens.get(id);
    if (!t) tokens.set(id, (t = Array.from(crypto.getRandomValues(new Uint8Array(24)), (b) => "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"[b % 64]).join("")));
    return t;
  };
  const list = (s: Sandbox) => ({ items: structuredClone(s.ports ?? []), accessToken: tokens.get(s.id), max: MAX, defaultPublic: false });
  return {
    async ports(id) {
      await wait();
      return list(find(id));
    },
    async expose(id, body: PortExpose): Promise<SandboxPortExposed> {
      await wait();
      const s = find(id);
      const ports = (s.ports ??= []);
      if (!(body.port >= 1 && body.port <= 65535)) throw new ApiError(422, "Port not valid", "A port is 1-65535: the one the app listens on inside the sandbox.", "invalid");
      if (s.network === "none")
        throw new ApiError(409, "This sandbox has no network", "It was created with network none (loopback only), so nothing outside can reach its ports. Create a sandbox with network isolated or private.", "no_network");
      const at = ports.findIndex((p) => p.port === body.port);
      if (at < 0 && ports.length >= MAX)
        throw new ApiError(409, "Too many exposed ports", `This sandbox exposes ${ports.length} ports, the most sandbox.ports.max_per_sandbox allows. Remove one, or raise the setting.`, "limit");
      const domain = body.domain?.trim().toLowerCase().replace(/\.$/, "") || undefined;
      if (domain && !/^[a-z0-9.-]+\.[a-z0-9-]+$/.test(domain)) throw new ApiError(422, "Domain not valid", `"${body.domain}" is not a domain name: use something like app.example.com.`, "invalid");
      const pub = mockBaseOf(body.via, "sandbox_ports"); // refuses a publisher that can't make names (Cloudflare without a wildcard)
      const host = `${body.port}-${s.id.replace(/_/g, "-")}.${pub.base}`;
      const p: SandboxPort = {
        port: body.port,
        host,
        url: `https://${host}`,
        domain,
        public: body.public ?? false,
        state: "provisioning",
        router: "n/caddy",
        via: pub.via,
        createdBy: "usr_mock",
        createdAt: at >= 0 ? ports[at]!.createdAt : new Date().toISOString(),
      };
      if (!p.public) token(id);
      if (at >= 0) ports[at] = p;
      else {
        ports.push(p);
        ports.sort((x, y) => x.port - y.port);
      }
      refreshPorts(s);
      save(s);
      const t = tokens.get(id);
      return { ...structuredClone(p), accessToken: p.public ? undefined : t, openUrl: openUrl(p, t) };
    },
    async unexpose(id, port) {
      await wait();
      const s = find(id);
      if (!s.ports?.some((p) => p.port === port)) throw new ApiError(404, "That port is not exposed", `${id} exposes no port ${port} (it may have been removed already).`, "not_found");
      s.ports = s.ports.filter((p) => p.port !== port);
      save(s);
    },
    async listening(id): Promise<ListeningPort[]> {
      await wait();
      const s = find(id);
      if (s.state !== "running") throw new ApiError(409, "The sandbox is not running", `It is ${s.state}. Resume it first.`, "not_running");
      const exposed = (n: number) => !!s.ports?.some((p) => p.port === n);
      return [
        { port: 3000, loopback: false, exposed: exposed(3000) },
        { port: 5173, loopback: true, exposed: exposed(5173) },
      ];
    },
  };
}
