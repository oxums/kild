import { describe, expect, it, vi } from "vitest";
import type { Blocked, JoinToken, Listener, Node, NodeOption, NodesCheck, NodesStep, Work } from "./api";
import { byKind, cannotRemove, cannotUpdate, checklist, checksOf, commandIn, couldBuild, dataStays, describe as describeNode, dims, dimText, drainPlan, expired, failedChecks, inNetwork, isPrivate, nameProblem, pickerItems, pickNode, progressText, regionProblem, regionsOf, removePlan, restarts, serverOnly, viasOf, wayArgs, type Plan } from "./logic";
import { nodeMenu } from "./menus";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));

const NOW = new Date(2026, 11, 22, 15, 0).getTime();
const at = (h: number, m: number) => new Date(2026, 11, 22, h, m).toISOString();
const w = (name: string, p: Partial<Work> = {}): Work => ({ kind: "sandbox", id: `sb_${name}`, name, state: "running", running: true, inUse: false, ...p });
const IDS: NodesStep["id"][] = ["command", "certificate", "connected", "containerd", "network", "ready"];
const steps = (s: string): NodesStep[] => [...s].map((c, i) => ({ id: IDS[i]!, title: "", state: c === "d" ? "done" : c === "r" ? "running" : c === "f" ? "failed" : "waiting" }));
const check = (step: NodesCheck["step"], p: Partial<NodesCheck> = {}): NodesCheck => ({ step, name: step, ok: true, ...p });
const node = (p: Partial<Node> = {}): Node => ({
  id: "node_1", name: "berlin", server: false, role: "services", via: "tcp", state: "ready", usable: true, stale: false, cordoned: false, needsUpdate: false, updating: false, checking: false, public: false, carriesPorts: true,
  version: "1.4.0", address: "203.0.113.21", lastSeen: at(14, 2), checks: [], steps: steps("dddddd"), warnings: [], work: [], ...p,
});
const server = node({ id: "server", name: "server", server: true, role: "services_and_builds" });
const word = (p: Partial<Node>) => describeNode(node(p), NOW);

const a = { open: () => {}, rename: () => {}, replace: () => {}, swap: () => {} };
const menu = (n: Node, all = [server, n]) => nodeMenu(n, all, "1.5.0", a).filter((e) => e.kind === "item");
const labels = (n: Node) => menu(n).map((e) => e.label);
const off = (n: Node, label: string) => menu(n).find((e) => e.label === label)?.disabled;

describe("commandIn", () => {
  it("takes the command off a text that ends in one, and leaves every other alone", () => {
    expect(commandIn("Tailscale is off: someone ran tailscale down. Turn it back on: sudo tailscale up")).toEqual(["Tailscale is off: someone ran tailscale down. Turn it back on:", "sudo tailscale up"]);
    expect(commandIn("Install it: curl -fsSL https://tailscale.com/install.sh | sh")).toEqual(["Install it:", "curl -fsSL https://tailscale.com/install.sh | sh"]);
    expect(commandIn("edge runs an older version of Kild. Update it: kild nodes update edge")[1]).toBe("kild nodes update edge");
    for (const s of ["", "Turn it on: kild config set cluster.listen :7443", "Run sudo tailscale up on it"]) expect(commandIn(s)).toEqual([s]); // a setting is a link instead
  });
});

describe("what a state is called", () => {
  it("has a word for every state", () => {
    expect(word({}).word).toBe("Ready");
    expect(word({ state: "joining" }).word).toBe("Joining");
    expect(word({ state: "cordoned" }).word).toBe("No new work");
    expect(word({ state: "drained" }).word).toBe("Drained");
    expect(word({ state: "needs_update" }).word).toBe("Needs update");
    expect(word({ state: "not_ready", detail: "No disk." })).toMatchObject({ word: "Not ready", detail: "No disk." });
    expect(word({ updating: true }).word).toBe("Updating");
    expect(describeNode(server, NOW)).toMatchObject({ word: "Ready", detail: "Services, databases and crons run here." });
    expect(word({}).detail).toContain("sandboxes");
    expect(word({ arch: "riscv64" }).detail).not.toContain("sandboxes"); // no gVisor there
  });
  it("says since when a node is silent, and that nobody knows what runs there", () => {
    expect(word({ state: "unreachable", stale: true, work: [w("a")] })).toMatchObject({ word: "Unreachable since 14:02", detail: "What runs there may still run. Kild cannot see it until it answers." });
    expect(word({ state: "unreachable", stale: true, work: [w("a", { running: false })] }).detail).toBe("Nothing was running there.");
    expect(word({ state: "unreachable", lastSeen: new Date(2026, 11, 3, 9, 5).toISOString() }).word).toBe("Unreachable since 3 Dec 09:05");
    const closed = "HTTP is switched off for nodes. Turn it on: kild config set cluster.https.enabled true"; // by somebody here, so the machine is not to blame
    expect(word({ state: "unreachable", stale: true, closed, work: [w("a")] }).detail).toBe(`${closed}. What runs there keeps running.`);
    expect(word({ state: "joining", closed }).detail).toBe(`${closed}.`); // nothing runs there yet
    expect(word({ stale: true }).word).toBe("Reconnecting");
  });
  it("counts what a drain still waits for", () => {
    const drain = { startedAt: at(14, 0), asksAt: at(15, 10), asks: false, done: false };
    expect(word({ state: "draining", drain, work: [w("a"), w("b"), w("c", { running: false })] })).toMatchObject({ word: "Draining, 2 left", detail: "Waits for what is in use, until 15:10." });
    expect(word({ state: "draining", drain: { ...drain, asks: true }, work: [w("a")] }).detail).toMatch(/^Still in use/);
  });
  it("has no numbers before the first heartbeat", () => {
    expect(dimText("memory", dims(undefined).memory)).toBe("not known yet");
    expect(dimText("cpu", dims({ cpuCores: 1, load: 0.5, memoryTotal: 0, memoryAvailable: 0, swapTotal: 0, swapFree: 0, diskFree: 0, diskTotal: 0 }).cpu)).toBe("load 0.50 of 1 core");
  });
});

describe("the join checklist", () => {
  const states = (n?: Node) => checklist(n).map((r) => r.state);
  it("does not wait for a command that is over", () => {
    expect(checklist(undefined, true).map((r) => r.state)).toEqual(["failed", "waiting", "waiting", "waiting", "waiting", "waiting"]);
    expect(checklist(undefined, true)[0]!.title).toBe("The command did not run");
  });
  it("always has six rows, and waits for the command first", () => {
    expect(states()).toEqual(["running", "waiting", "waiting", "waiting", "waiting", "waiting"]);
    expect(progressText(undefined)).toBe("Waiting for the command to run.");
  });
  it("ticks as the node reports", () => {
    expect(progressText(node({ state: "joining", steps: steps("ddrwww") }))).toBe("berlin joined. Connecting.");
    expect(states(node())).toEqual(Array(6).fill("done"));
    expect(progressText(node())).toBe("berlin is ready.");
  });
  it("does not claim to test a sandbox where gVisor does not exist", () => {
    const last = (arch: string) => checklist(node({ arch, state: "joining", steps: steps("dddddr") })).at(-1)!.title;
    expect(last("arm64")).toBe("Starting a test sandbox");
    expect(last("riscv64")).toBe("Getting it ready");
  });
  it("shows a failed check's own fix at its step, and not again at the last one", () => {
    const n = node({ state: "not_ready", steps: steps("dddfdf"), checks: [check("containerd", { ok: false, fix: "Install it.", command: "sudo apt-get install -y containerd" })] });
    const rows = checklist(n);
    expect(rows[3]).toMatchObject({ state: "failed", title: "containerd is missing", problems: [{ command: "sudo apt-get install -y containerd" }] });
    expect(rows[5]).toMatchObject({ state: "waiting", problems: [] });
    expect(progressText(n)).toBe("berlin joined and needs a fix before it takes work.");
  });
  it("puts a sandbox or system problem at the last step", () => {
    const rows = checklist(node({ state: "not_ready", steps: steps("dddddf"), checks: [check("sandboxes", { ok: false, fix: "Install runsc." }), check("system")] }));
    expect(rows[5]).toMatchObject({ state: "failed", problems: [{ fix: "Install runsc." }] });
  });
  it("explains a machine that joined and vanished", () => {
    const rows = checklist(node({ state: "unreachable", stale: true, steps: steps("ddrwww") }));
    expect(rows[2]).toMatchObject({ state: "failed", title: "It stopped answering", problems: [{ command: "sudo journalctl -u kild-agent -n 50" }] });
    const shut = checklist(node({ state: "unreachable", stale: true, steps: steps("ddrwww"), closed: "Port 7443 is taken by caddy (pid 812)" }));
    expect(shut[2]!.problems).toEqual([{ name: "", fix: "Port 7443 is taken by caddy (pid 812)." }]);
  });
  const blocked = (p: Partial<Blocked> = {}): Blocked => ({ via: "tcp", at: at(14, 2), waits: true, switches: false, reason: "192.168.1.5:7443 does not answer", command: "sudo ufw allow 7443/tcp", ...p });
  it("names the step where TCP does not get through, before a machine joined and after", () => {
    const rows = checklist(undefined, false, blocked());
    expect(rows.map((r) => r.state)).toEqual(["done", "failed", "waiting", "waiting", "waiting", "waiting"]);
    expect(rows[1]).toMatchObject({ title: "TCP does not get through", problems: [{ detail: "192.168.1.5:7443 does not answer.", command: "sudo ufw allow 7443/tcp" }] });
    expect(progressText(undefined, blocked())).toBe("TCP does not get through.");
    expect(rows.map((r) => !!r.http)).toEqual([false, true, false, false, false, false]); // the way out is offered there
    expect(checklist(undefined, false, blocked({ switches: true }))[1]).toEqual({ id: "certificate", state: "running", title: "Going over to HTTP", problems: [] });
    expect(progressText(undefined, blocked({ switches: true, waits: false }))).toBe("Waiting for the command to run."); // it stopped there, so the same command has to run again
    expect(checklist(undefined, true, blocked()).map((r) => r.state)).toEqual(rows.map((r) => r.state)); // also once the command is over: it did run
    const n = node({ state: "unreachable", stale: true, steps: steps("ddfwww"), blocked: blocked() });
    expect(checklist(n)[2]).toMatchObject({ state: "failed", title: "TCP does not get through", problems: [{ fix: "Open the port on this server, or use HTTP instead." }] });
    expect(describeNode(n, NOW).detail).toBe("TCP does not get through: 192.168.1.5:7443 does not answer. What runs there keeps running.");
    expect(checklist(undefined, false, blocked({ command: undefined, waits: false }))[1]!.problems[0]!.fix).toBe("Open the way for TCP, or use HTTP instead. Then run the command there again.");
  });
  it("says the same of Tailscale, with the rule that is missing or without a fix it knows", () => {
    const over = (p: Partial<Blocked> = {}) => blocked({ via: "tailscale", reason: "100.64.0.2:7443 does not answer", command: undefined, rule: "{}", ...p });
    expect(checklist(undefined, false, over())[1]).toMatchObject({ title: "Tailscale does not get through", problems: [{ fix: "Add this to the grants in your tailnet's access controls, or use HTTP instead.", rule: "{}" }] });
    expect(progressText(undefined, over())).toBe("Tailscale does not get through.");
    expect(checklist(undefined, false, over({ rule: undefined }))[1]!.problems[0]!.fix).toBe("Put that right, or use HTTP instead.");
    expect(word({ state: "unreachable", stale: true, blocked: over() }).detail).toBe("Tailscale does not get through: 100.64.0.2:7443 does not answer. What runs there keeps running.");
  });
  it("knows a command that ran out, whatever the browser's clock says", () => {
    const t = { expiresAt: at(15, 30) } as JoinToken;
    const [got, before, after] = [NOW, NOW + 29 * 60_000, NOW + 31 * 60_000];
    expect(expired(t, got, before)).toBe(false);
    expect(expired(t, got, after)).toBe(true);
    expect(expired({ ...t, nodeId: "node_1" }, got, after)).toBe(false); // it was used in time
    expect(expired(t, after, after)).toBe(false); // over on arrival: the clock is wrong
  });
});

describe("what a machine is for", () => {
  const can = check("builds");
  const cannot = check("builds", { ok: false, detail: "Its kernel refuses", fix: "Allow it", command: "sysctl" });
  const looking = check("builds", { ok: false, detail: "Its agent is looking whether it can" });
  const making = w("web", { kind: "build", id: "dep_1", inUse: true, resourceId: "res_1" });
  const forge = (p: Partial<Node> = {}) => node({ id: "node_2", name: "forge", role: "builds", builds: can, steps: [], ...p });
  const names = (p: Plan) => p.groups.map((g) => [g.label, g.work.map((x) => x.name)]);

  it("is said of every machine that is ready", () => {
    expect(word({}).detail).toBe("Takes services, sandboxes and dev boxes.");
    expect(word({ role: "services_and_builds" }).detail).toBe("Takes services, sandboxes, dev boxes and builds.");
    expect(word({ role: "builds" }).detail).toBe("Builds images for the other machines.");
    const main = (role: Node["role"]) => describeNode({ ...server, role }, NOW).detail;
    expect(main("services")).toBe("Services, databases and crons run here. Other machines build the images.");
    expect(main("builds")).toBe("Builds images. New services start on other machines.");
    expect(main("none")).toBe("New services and builds go to other machines.");
  });
  it("offers builds only while the server makes them all and a node could", () => {
    const n = node({ builds: can });
    expect(couldBuild([server, n, node({ builds: cannot })])).toEqual([n]);
    for (const p of [{ stale: true }, { needsUpdate: true }, { builds: undefined }]) expect(couldBuild([server, { ...n, ...p }])).toEqual([]);
    expect(couldBuild([server, n, forge({ builds: cannot })])).toEqual([]); // somebody chose already
    expect(couldBuild([{ ...server, role: "services" }, n])).toEqual([]); // the server does not build either
  });
  it("counts whether it can build only where it should", () => {
    expect(checksOf(node({ builds: cannot }))).toEqual([]);
    expect(failedChecks(node({ builds: cannot, role: "services_and_builds" }))).toEqual([cannot]);
    expect(failedChecks(forge({ builds: looking }))).toEqual([]); // nobody has to do anything about that
  });
  it("needs five steps for builds alone, and shows its own fix at the one about builds", () => {
    expect(checklist(undefined, false, undefined, "builds").map((r) => r.id)).toEqual(["command", "certificate", "connected", "builds", "ready"]);
    const five = (s: string): NodesStep[] => [...s].map((c, i) => ({ id: (["command", "certificate", "connected", "builds", "ready"] as const)[i]!, title: "", state: c === "d" ? "done" : c === "f" ? "failed" : "waiting" }));
    const rows = checklist(forge({ state: "not_ready", builds: cannot, steps: five("dddfw") }));
    expect(rows[3]).toMatchObject({ state: "failed", title: "It cannot build yet", problems: [{ command: "sysctl" }] });
    expect(rows[4]).toMatchObject({ state: "waiting", problems: [] });
  });
  it("is part of the command only for builds alone", () => {
    const ways = [{ via: "http" as const, servers: ["https://k"], asks: false }];
    expect(wayArgs(ways, "http", false)).toBe(" --via http --server 'https://k'");
    expect(wayArgs(ways, "http", false, true)).toBe(" --via http --server 'https://k' --only-builds");
  });
  it("is in the menu, and what is only for services is off on one that only builds", () => {
    const sub = (n: Node, label: string, all = [server, n]) => nodeMenu(n, all, "1.5.0", a).find((e) => e.kind === "submenu" && e.label === label);
    const roles = (n: Node, all?: Node[]) => {
      const e = sub(n, "What it is for", all);
      return e?.kind === "submenu" ? e.items.map((x) => (x.kind === "item" ? `${x.label}${x.checked ? " on" : ""}` : "")) : undefined;
    };
    expect(roles(node())).toEqual(["Services and builds", "Services only on", "Builds only"]);
    expect(roles(server, [server, node()])).toEqual(["Services and builds on", "Services only", "Builds only"]);
    expect(roles(server, [server])).toBeUndefined(); // one machine: nothing new
    expect(sub(forge(), "Region")).toMatchObject({ disabled: "It only builds images" });
    expect(off(forge(), "Serves public traffic")).toBe("It only builds images");
    expect(off(forge({ public: true }), "Serves public traffic")).toBe(false); // the way back stays
    expect(labels(forge({ work: [making] }))).not.toContain("Remove without stopping its work…"); // a build leaves nothing there
  });
  it("keeps one that only builds out of the network, unless something of before runs there", () => {
    expect([server, node(), forge(), forge({ work: [making] })].map(inNetwork)).toEqual([true, true, false, false]);
    expect(inNetwork(forge({ work: [making, w("db", { kind: "service with a volume" })] }))).toBe(true);
  });
  it("a build is waited for or built elsewhere, and never paused or lost", () => {
    const n = forge({ work: [making] });
    expect(names(drainPlan(n, false))).toEqual([["Built there now, and waited for", ["web"]]]);
    expect(drainPlan(n, false)).toMatchObject({ lead: "forge gets no new work.", note: expect.not.stringContaining("paused") });
    expect(drainPlan(n, true)).toMatchObject({ title: "Stop the rest on forge now?", confirmLabel: "Stop now", groups: [{ label: "Stopped now, and built on another machine" }] });
    expect(drainPlan(node({ work: [making, w("box")] }), true).confirmLabel).toBe("Pause now");
    expect(removePlan(n, NOW)).toMatchObject({ typed: false, lead: "What it builds now starts again elsewhere. forge leaves this Kild, and its certificate stops working.", groups: [{ label: "Built on another machine" }] });
    const lost = removePlan(forge({ state: "unreachable", stale: true, work: [making] }), NOW);
    expect(lost).toMatchObject({ typed: true, work: "leave", groups: [{ label: "Built on another machine" }] });
    expect(lost.lead).toBe("Kild has not reached forge since 14:02, so nothing on it is stopped. Here its certificate stops working.");
    expect(word({ state: "unreachable", stale: true, work: [making] }).detail).toBe("What it was building starts on another machine if it stays away.");
    expect(restarts(n)).toBe("What it builds now starts again on another machine.");
    expect(restarts(forge())).toBe("Its agent restarts.");
  });
});

describe("the menu of a node", () => {
  it("starts with Open and ends with Remove, on its own", () => {
    expect(labels(node())).toEqual(["Open", "Run checks", "Copy address", "Rename…", "Manage swap…", "Serves public traffic", "Carries ports of others", "Stop new work", "Move work away…", "Update", "Replace this machine…", "Remove…"]);
    expect(nodeMenu(node(), [], "1.5.0", a).at(-1)).toMatchObject({ danger: true });
  });
  it("has the other way to connect as one click, and asks for an address on the page where TCP needs one", () => {
    const ways = (n: Node, asks = false) => {
      const e = nodeMenu(n, [], "1.5.0", { ...a, asksAddress: () => asks }).find((x) => x.kind === "submenu" && x.label === "Connection");
      return e?.kind === "submenu" ? { disabled: e.disabled, items: e.items.map((x) => (x.kind === "item" ? `${x.label}${x.checked ? " on" : ""}` : "")) } : undefined;
    };
    expect(ways(node())).toEqual({ disabled: false, items: ["TCP on", "HTTP"] });
    expect(ways(node({ via: "http" }), true)).toEqual({ disabled: false, items: ["TCP…", "HTTP on"] });
    expect(ways(node({ state: "unreachable", stale: true }))!.disabled).toBe("Kild cannot reach it");
    expect(ways(node({ state: "unreachable", stale: true, blocked: { via: "tcp", at: "", reason: "", waits: true, switches: false } }))!.disabled).toBe(false);
    expect(ways(server)).toBeUndefined();
  });
  it("has Tailscale among the ways while there is a tailnet, and its command names the dashboard's address last", () => {
    const ways: Listener["ways"] = [{ via: "tcp", servers: ["203.0.113.10:7443"], asks: false }, { via: "http", servers: ["https://kild.example.com"], asks: false }, { via: "tailscale", servers: ["100.64.0.2:7443", "kild.example.ts.net:7443"], asks: false }];
    expect([viasOf(undefined), viasOf(ways.slice(0, 2)), viasOf(ways)]).toEqual([["tcp", "http"], ["tcp", "http"], ["tcp", "http", "tailscale"]]);
    const e = nodeMenu(node({ via: "tailscale" }), [], "1.5.0", { ...a, vias: viasOf(ways) }).find((x) => x.kind === "submenu" && x.label === "Connection");
    expect(e?.kind === "submenu" && e.items).toMatchObject([{ label: "TCP", checked: false }, { label: "HTTP", checked: false }, { label: "Tailscale", checked: true }]);
    expect(wayArgs(ways, "tailscale", false)).toBe(" --via tailscale --server '100.64.0.2:7443' --server 'kild.example.ts.net:7443' --server 'https://kild.example.com'");
    expect(wayArgs(ways, "http", true)).toBe(" --via http --server 'https://kild.example.com' --replace");
  });
  it("offers the way back of what is on", () => {
    expect(labels(node({ state: "cordoned", cordoned: true }))).toContain("Allow new work");
    const draining = node({ state: "draining", cordoned: true, drain: { startedAt: at(14, 0), asksAt: at(15, 10), asks: false, done: false } });
    expect(labels(draining)).toEqual(expect.arrayContaining(["Allow new work", "Cancel drain", "Pause the rest now…"]));
    expect(labels(draining)).not.toContain("Move work away…");
  });
  it("keeps what an unreachable node cannot do in place, with the reason", () => {
    const n = node({ state: "unreachable", stale: true });
    expect(labels(n)).toEqual(labels(node()));
    for (const l of ["Run checks", "Move work away…", "Update"]) expect(off(n, l)).toBe("Kild cannot reach it");
    expect(off(n, "Remove…")).toBeFalsy();
  });
  it("does not remove a node that only reconnects, and says when it can", () => {
    for (const p of [{}, { state: "cordoned", cordoned: true }, { updating: true }] as Partial<Node>[]) expect(off(node({ ...p, stale: true, work: [w("a")] }), "Remove…")).toMatch(/^Its connection just ended\. Wait a few seconds/);
    expect(cannotRemove(node())).toBe(false);
    expect(cannotRemove(node({ state: "joining", stale: true }))).toBe(false); // it never connected: nothing to wait for
  });
  it("offers to leave its work last, only on a connected node that has some", () => {
    const label = "Remove without stopping its work…";
    expect(nodeMenu(node({ work: [w("a")] }), [], "1.5.0", a).at(-1)).toMatchObject({ label, danger: true });
    expect(labels(node())).not.toContain(label);
    expect(labels(node({ stale: true, work: [w("a")] }))).not.toContain(label);
    expect(labels(node({ state: "unreachable", stale: true, work: [w("a")] }))).not.toContain(label); // Remove does just that there
  });
  it("never removes the server", () => {
    expect(off(server, "Remove…")).toBe("Kild itself runs on this machine");
    expect(labels(server)).not.toContain("Move work away…");
  });
  it("updates one node at a time, and only forward", () => {
    const n = node();
    expect(cannotUpdate(n, [server, n], "1.5.0")).toBe(false);
    expect(cannotUpdate(n, [server, n], "1.4.0")).toBe("It already runs 1.4.0");
    expect(cannotUpdate(n, [server, n], "1.3.9")).toMatch(/newer than the server/);
    expect(cannotUpdate(n, [server, n], "dev")).toMatch(/development build/);
    expect(cannotUpdate(n, [server, n, node({ id: "node_2", name: "paris", updating: true })], "1.5.0")).toMatch(/^paris is updating/);
  });
});

describe("what a confirmation says", () => {
  const names = (p: Plan) => p.groups.map((g) => [g.label, g.work.map((x) => x.name)]);
  const n = node({ work: [w("idle"), w("busy", { inUse: true }), w("asleep", { running: false })] });
  it("a drain names what is paused and what is waited for, and deletes nothing", () => {
    const p = drainPlan(n, false);
    expect(names(p)).toEqual([["Paused now", ["idle"]], ["In use, and waited for", ["busy"]]]);
    expect(p.note).toMatch(/^Nothing is deleted\./);
    expect(p.typed).toBe(false);
    expect(names(drainPlan(n, true))[1]![0]).toBe("In use, and paused now too");
    expect(drainPlan(node(), false).lead).toMatch(/Nothing runs there now/);
  });
  it("a removal names what is deleted, and asks for the name when there is something", () => {
    expect(names(removePlan(n, NOW))).toEqual([["Deleted", ["idle", "busy", "asleep"]]]);
    expect(removePlan(n, NOW).typed).toBe(true);
    expect(removePlan(node(), NOW)).toMatchObject({ typed: false, groups: [], work: "delete" });
    expect(removePlan(n, NOW).work).toBe("delete");
  });
  it("an unreachable node's work is lost, never deleted", () => {
    for (const work of [n.work, []]) {
      const p = removePlan(node({ state: "unreachable", stale: true, work }), NOW);
      expect(p).toMatchObject({ typed: true, work: "leave" });
      expect(p.lead).toMatch(/not reached berlin since 14:02.*marked lost/);
      expect(JSON.stringify(p)).not.toMatch(/deleted/i);
      expect(p.note).toContain("sudo kild agent leave");
    }
    expect(names(removePlan(node({ state: "unreachable", stale: true, work: n.work }), NOW))).toEqual([["May keep running on that machine", ["idle", "busy"]], ["Stays on that machine's disk", ["asleep"]]]);
    expect(removePlan(node({ state: "joining", stale: true, lastSeen: undefined }), NOW)).toMatchObject({ work: "leave", lead: expect.stringMatching(/^berlin never connected/) });
  });
  it("leaving the work of a connected node says what keeps running, and how to clean it up", () => {
    const p = removePlan(n, NOW, true);
    expect(p).toMatchObject({ title: "Remove berlin without stopping its work?", typed: true, work: "leave" });
    expect(names(p)).toEqual([["Keeps running on that machine", ["idle", "busy"]], ["Stays on that machine's disk", ["asleep"]]]);
    expect(p.lead).toMatch(/^Nothing on berlin is stopped.*marked lost.*rebuilt elsewhere/);
    expect(p.lead).not.toMatch(/not reached|deleted/);
    expect(p.note).toContain("sudo kild agent leave");
  });
  it("services go elsewhere, and one with a volume waits for its data to be moved", () => {
    const s = node({ work: [w("idle"), w("web", { kind: "service" }), w("db", { kind: "service with a volume", inUse: true })] });
    expect(names(drainPlan(s, false))).toEqual([["Started on other nodes, without a gap", ["web"]], ["Their data is here, and waited for", ["db"]], ["Paused now", ["idle"]]]);
    expect(drainPlan(s, true)).toMatchObject({ confirmLabel: "Move and pause now", groups: expect.arrayContaining([expect.objectContaining({ label: "Moved with their data now, and stopped for the end of the copy" })]) });
    expect(byKind(s.work).map((g) => [g.kind, g.items.length])).toEqual([["sandbox", 1], ["service", 2]]);
    // Its data is never deleted along with the node.
    expect(dataStays(s)).toMatch(/^The data of db is on it\. Move it to another node first/);
    expect(off(s, "Remove…")).toBe(dataStays(s));
    expect(off(s, "Remove without stopping its work…")).toBeFalsy();
    expect(dataStays(node({ work: s.work.slice(0, 2) }))).toBe(false);
    const p = removePlan(node({ work: s.work.slice(0, 2) }), NOW);
    expect(names(p)).toEqual([["Started on other nodes first", ["web"]], ["Deleted", ["idle"]]]);
    expect(removePlan(node({ state: "unreachable", stale: true, work: s.work }), NOW).lead).toMatch(/its services start on other nodes \(not those with a volume/);
  });
  it("a region has a name a project file can hold, and is offered once", () => {
    for (const ok of ["", "eu-west", "a1"]) expect(regionProblem(ok)).toBe("");
    for (const bad of ["EU", "eu west", "-eu"]) expect(regionProblem(bad)).not.toBe("");
    expect(regionsOf([{ region: "us" }, {}, { region: "eu" }, { region: "us" }])).toEqual(["eu", "us"]);
  });
  it("offers the regions there are, and the server has no other choice", () => {
    const items = (of: Node, all: Node[]) => nodeMenu(of, all, "1.5.0", a).flatMap((e) => (e.kind === "submenu" && e.label === "Region" ? e.items.flatMap((x) => (x.kind === "item" ? [x.label] : [])) : []));
    expect(items(node({ region: "eu" }), [node({ region: "eu" }), node({ region: "us" })])).toEqual(["eu", "us", "No region", "New region…"]);
    expect(labels(node())).toContain("Serves public traffic");
    expect(labels(server)).not.toContain("Serves public traffic");
    expect(items(server, [server])).toEqual([]); // one machine: nothing new
    expect(items(server, [server, node()])).toEqual(["New region…"]);
  });
  it("checks a name like the server does", () => {
    for (const ok of ["a", "berlin-1", "a".repeat(40)]) expect(nameProblem(ok)).toBe("");
    for (const bad of ["", "Berlin", "-a", "a-", "a_b", "a".repeat(41), "server"]) expect(nameProblem(bad)).not.toBe("");
  });
});

describe("the node picker", () => {
  const nodes: NodeOption[] = [
    { id: "server", name: "Server", arch: "amd64", usable: true },
    { id: "node_old", name: "attic", arch: "amd64", usable: false, reason: "It is unreachable" },
    { id: "node_arm", name: "ampere", arch: "arm64", usable: true },
  ];
  it("has nothing to pick with a single machine", () => {
    expect(pickerItems(undefined, true)).toEqual([]);
    expect(pickerItems([], true)).toEqual([]);
    expect(pickNode(undefined, undefined, "auto").send).toBeUndefined();
    expect(pickNode(undefined, undefined, "auto", "node_arm").send).toBeUndefined(); // it went away meanwhile
  });
  it("lists Auto first and the unusable last, with the reason", () => {
    expect(pickerItems(nodes, true).map((i) => [i.value, !!i.disabled])).toEqual([["auto", false], ["server", false], ["node_arm", false], ["node_old", true]]);
    expect(pickerItems(nodes, true).at(-1)!.description).toBe("It is unreachable");
    expect(pickerItems(nodes, false)[0]!.value).toBe("server");
  });
  it("sends nothing while the setting decides", () => {
    expect(pickNode(nodes, "auto", "auto")).toEqual({ value: "auto", send: undefined });
    expect(pickNode(nodes, "ampere", "auto")).toEqual({ value: "node_arm", send: undefined });
    expect(pickNode(nodes, "auto", "server")).toEqual({ value: "server", send: undefined });
    expect(pickNode(nodes, "ampere", "auto", "auto")).toEqual({ value: "auto", send: "auto" });
    expect(pickNode(nodes, "auto", "auto", "node_arm")).toEqual({ value: "node_arm", send: "node_arm" });
  });
  it("never swaps a machine that takes nothing now for another one", () => {
    expect(pickNode(nodes, "attic", "auto")).toEqual({ value: "node_old", send: undefined });
    expect(pickNode(nodes, "attic", "server")).toEqual({ value: "node_old", send: undefined });
    expect(pickNode(nodes, "attic", "auto", "auto")).toEqual({ value: "auto", send: "auto" }); // the person may
    expect(pickNode(nodes, "auto", "auto", "node_old")).toEqual({ value: "node_old", send: "node_old" });
    expect(pickNode(nodes, "ampere", "auto", "node_gone")).toEqual({ value: "node_arm", send: undefined }); // an old link
    const priv = serverOnly(nodes, "Needs the server");
    expect(pickNode(priv, "ampere", "auto")).toEqual({ value: "node_arm", send: undefined });
    expect(pickNode(priv, "auto", "auto")).toEqual({ value: "auto", send: undefined });
    expect(pickerItems(priv, true).filter((i) => i.disabled).map((i) => i.description)).toEqual(["Needs the server", "Needs the server"]);
  });
  it("shows a setting that names no machine as it is", () => {
    const { value, send } = pickNode(nodes, "removed-one", "auto");
    expect([value, send]).toEqual(["removed-one", undefined]);
    expect(pickerItems(nodes, true, value).at(-1)).toMatchObject({ value, disabled: true, description: expect.stringContaining("sandbox.node") });
    expect(pickerItems(nodes, true, "node_arm")).toHaveLength(4);
  });
});

it("knows the addresses that only the own network reaches", () => {
  for (const a of ["10.1.2.3", "192.168.178.20", "172.16.0.9", "172.31.9.9", "100.101.102.103", "127.0.0.1", "::1", "fe80::1", "fd12::7"]) expect(isPrivate(a), a).toBe(true);
  for (const a of ["203.0.113.7", "172.32.0.1", "100.128.0.1", "2001:db8::7", "11.0.0.1"]) expect(isPrivate(a), a).toBe(false);
});
