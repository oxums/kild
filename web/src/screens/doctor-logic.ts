// Pure logic shared by the setup wizard's host/reachability steps and the
// doctor page: the report's shape (core/doctor/doctor.go), how checks roll up
// into one status, which components a missing capability turns off, domain
// parsing for the live DNS test, and the instance.yaml export.
//
// Status is never colour alone (WCAG 2.2 SC 1.4.1 "Use of Color"): every
// status has a glyph and a word as well, see `statusWord`.

export type CheckStatus = "ok" | "warn" | "fail" | "skip";
export type CheckGroup = "host" | "network" | "components";

export interface Check {
  id: string;
  group: CheckGroup;
  title: string;
  status: CheckStatus;
  value?: string;
  detail?: string;
  /** How to fix it, as prose (may name a setting). */
  fix?: string;
  /** The exact shell command that fixes it, nothing else; copy buttons copy only this. */
  command?: string;
  /** host.parts: every part of Kild on a processor they are not all built for. */
  parts?: Part[];
}

/** One line of "What works on this machine" (core/doctor/parts.go). */
export interface Part {
  title: string;
  works: boolean;
  /** Works: what to know. Does not: why, and what to use instead. */
  detail?: string;
}

export interface HostInfo {
  os: string;
  arch: string;
  distro?: string;
  kernel?: string;
  cpus: number;
  cpuModel?: string;
  memTotal?: number;
  memAvailable?: number;
  dataDir?: string;
  diskTotal?: number;
  diskFree?: number;
  cgroupV2: boolean;
  kvm: boolean;
  systemd: boolean;
  container?: string;
  docker: boolean;
  firewall?: string[] | null;
  publicIp?: string;
}

export interface Report {
  at: string;
  host: HostInfo;
  checks: Check[] | null;
}

export type Overall = "ok" | "warn" | "fail";

/** The most severe status; skip counts as ok (it couldn't be checked here, nothing is wrong). */
export function worst(checks: readonly Check[]): Overall {
  let w: Overall = "ok";
  for (const c of checks) {
    if (c.status === "fail") return "fail";
    if (c.status === "warn") w = "warn";
  }
  return w;
}

export const isProblem = (c: Check) => c.status === "warn" || c.status === "fail";

export function countBy(checks: readonly Check[]): Record<CheckStatus, number> {
  const n: Record<CheckStatus, number> = { ok: 0, warn: 0, fail: 0, skip: 0 };
  for (const c of checks) n[c.status]++;
  return n;
}

export const statusWord: Record<CheckStatus, string> = { ok: "OK", warn: "Warning", fail: "Problem", skip: "Not checked" };

/** "All good", "2 warnings", "1 problem, 3 warnings". */
export function summary(checks: readonly Check[]): string {
  const n = countBy(checks);
  if (!n.fail && !n.warn) return checks.length ? "Everything looks good" : "No checks yet";
  const parts = [];
  if (n.fail) parts.push(`${n.fail} problem${n.fail === 1 ? "" : "s"}`);
  if (n.warn) parts.push(`${n.warn} warning${n.warn === 1 ? "" : "s"}`);
  return parts.join(", ");
}

/**
 * What a missing host capability turns off and what to use instead
 * (docs/12-ui-ux.md "First run" step 2). Only for checks that aren't ok.
 */
export function impactOf(c: Check): { disables: string; instead: string } | undefined {
  if (c.status === "ok" || c.status === "skip") return undefined;
  switch (c.id) {
    case "host.os":
      return { disables: "Every real runtime: containers, the bridge network and the Caddy ingress", instead: "The fake components, for trying the dashboard. Install on Linux for real apps." };
    case "host.arch":
      return { disables: "The parts listed under What works on this machine", instead: "An x86-64 or arm64 host for production" };
    case "host.cgroup":
      return { disables: "Per-service CPU and memory limits, and live metrics", instead: "Boot with cgroup v2; services still run, unlimited and unmeasured" };
    case "host.kvm":
      return { disables: "MicroVM runtimes (Firecracker)", instead: "Containers (c/container), which work as usual" };
    case "host.systemd":
      return { disables: "Restart after a crash or reboot (the installer's services)", instead: "Another supervisor running kild server" };
    case "host.firewall":
      return c.value === "no tools"
        ? { disables: "The bridge network (n/bridge) and service isolation", instead: "Install nftables" }
        : undefined;
    case "host.container":
      return { disables: "Components that need namespaces, cgroups or KVM", instead: "A Linux VM or VPS" };
    case "host.memory":
    case "host.disk":
      return c.status === "fail" ? { disables: "Builds and deploys", instead: "More room on this host" } : undefined;
    default:
      return undefined;
  }
}

/** Order of the wizard's host chips; anything else follows in report order. */
const CHIP_ORDER = ["host.os", "host.arch", "host.parts", "host.cpu", "host.memory", "host.disk", "host.cgroup", "host.kvm", "host.systemd", "host.docker", "host.firewall", "host.container"];

export function hostChips(checks: readonly Check[]): Check[] {
  const rank = (c: Check) => {
    const i = CHIP_ORDER.indexOf(c.id);
    return i < 0 ? CHIP_ORDER.length : i;
  };
  return checks.filter((c) => c.group === "host").sort((a, b) => rank(a) - rank(b));
}

// ---- domains ----

const LABEL = /^(?!-)[a-z0-9-]{1,63}(?<!-)$/;

/**
 * What the user typed (a bare domain, a URL, a trailing dot) → a domain, or why it isn't one.
 * Empty input is null: the field is optional.
 */
export function parseDomain(input: string): { domain: string } | { error: string } | null {
  let s = input.trim().toLowerCase();
  if (!s) return null;
  s = s.replace(/^[a-z][a-z0-9+.-]*:\/\//, "").replace(/[/?#].*$/, "").replace(/\.$/, "");
  if (s.includes("@")) return { error: "That looks like an email address. Enter only the domain, like apps.example.com." };
  if (/:\d+$/.test(s)) return { error: "Leave out the port: the ingress serves 80 and 443." };
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(s) || s.includes(":")) return { error: "That's an IP address. Enter a domain whose A record points at it." };
  if (s.length > 253) return { error: "A domain is at most 253 characters." };
  const labels = s.split(".");
  if (labels.length < 2) return { error: `Add the top-level domain, like ${s || "example"}.com.` };
  if (s === "localhost" || labels.at(-1) === "localhost") return { error: "localhost only works on this machine. Enter a public domain." };
  const bad = labels.find((l) => !LABEL.test(l));
  if (bad !== undefined) return { error: bad ? `“${bad}” isn't a valid part of a domain: use letters, digits and hyphens, not at the ends.` : "There's an empty part (two dots in a row)." };
  return { domain: s };
}

/** server.public_url → its domain, when it is a public one (not localhost or an IP). */
export function domainOfUrl(url: string | undefined): string | undefined {
  if (!url) return undefined;
  try {
    const r = parseDomain(new URL(url).hostname);
    return r && "domain" in r ? r.domain : undefined;
  } catch {
    return undefined;
  }
}

export const publicUrlFor = (domain: string) => `https://${domain}`;

// ---- export ----

export interface WizardChoices {
  reach: "public" | "cloudflare" | "tailscale";
  /** The domain the user chose with "Use this domain". */
  domain?: string;
  dataDir?: string;
}

/** The chosen values as an instance.yaml the server reads at start (cmd/kild/server.go loadFile). */
export function instanceYaml(c: WizardChoices, at: Date): string {
  const lines = [
    `# Kild instance configuration, exported by the setup wizard on ${at.toISOString()}.`,
    `# Put it at <data dir>/instance.yaml (or pass --config) and restart kild.`,
    `# Values here replace the defaults and lock the matching instance setting in the dashboard;`,
    `# KILD_* environment variables override them.`,
    ``,
    `server:`,
  ];
  if (c.domain) lines.push(`  public_url: ${JSON.stringify(publicUrlFor(c.domain))}`);
  else lines.push(`  # public_url: "https://apps.example.com"  # no domain chosen yet`);
  lines.push(
    ``,
    `# Reachability: public address (Cloudflare Tunnel and Tailscale arrive in a later release).`,
    `# Storage: SQLite and local disk${c.dataDir ? ` in ${c.dataDir}` : ""}, the defaults; nothing to set.`,
    `# Components (containers, ingress, …) are instances in the database, not settings: create them`,
    `# in the setup wizard or on the Components page (POST /v1/setup/components does the same).`,
    ``,
  );
  return lines.join("\n");
}

/** `attachment; filename="x.txt"` → x.txt */
export function fileNameOf(disposition: string | null, fallback: string): string {
  const m = disposition?.match(/filename\*?=(?:UTF-8'')?"?([^";]+)"?/i);
  return m?.[1] ? decodeURIComponent(m[1]) : fallback;
}

// ---- the live DNS test ----

export type DnsPhase = "idle" | "invalid" | "typing" | "checking" | "done" | "error";

/**
 * Where the debounced DNS test is: nothing typed, not a domain, still typing (waiting
 * for the pause), the request running, a result, or the request failed.
 */
export function dnsPhase(s: { input: string; settled: string; fetching: boolean; hasResult: boolean; failed: boolean }): DnsPhase {
  const parsed = parseDomain(s.input);
  if (!parsed) return "idle";
  if ("error" in parsed) return "invalid";
  if (s.input !== s.settled) return "typing";
  if (s.fetching) return "checking";
  if (s.failed) return "error";
  return s.hasResult ? "done" : "checking";
}

const CHIP_LABEL: Record<string, string> = {
  "host.os": "OS",
  "host.arch": "Arch",
  "host.parts": "Works",
  "host.cpu": "CPU",
  "host.memory": "Memory",
  "host.disk": "Disk",
  "host.cgroup": "cgroup v2",
  "host.kvm": "KVM",
  "host.systemd": "Init",
  "host.docker": "Docker",
  "host.firewall": "Firewall",
  "host.container": "Env",
  "host.agent_state": "Agent dir",
  "network.public_ip": "Public IP",
};

/** The short name a chip shows (the popover has the full title). */
export const chipLabel = (c: Check) => CHIP_LABEL[c.id] ?? c.title;

// ---- proposed components ----

/** What the wizard ticks by default: what the server recommends, else everything this host can run that isn't set up yet. */
export function defaultPicks(ps: readonly { component: string; available: boolean; existing?: string; recommended?: boolean; needsSetup?: boolean }[]): Set<string> {
  return new Set(ps.filter((p) => p.recommended ?? (p.available && !p.existing && !p.needsSetup)).map((p) => p.component));
}
