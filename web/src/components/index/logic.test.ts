import { describe, expect, it } from "vitest";
import type { ComponentPermission, IndexItem, IndexOperation, IndexVersionView } from "./api";
import { absence, laterOperation, permissionLine, revokedText, safeUrl, splitPermissions, statusOf, updatePlan, urlText } from "./logic";

const NOW = Date.parse("2026-12-22T12:00:00Z");
const ver = (v: Partial<IndexVersionView> = {}): IndexVersionView => ({ version: "3.2.0", published: "2026-12-20T12:00:00Z", platforms: [], permissions: [], newPermissions: [], needs: [], tier: "verified", ...v });
const item = (i: Partial<IndexItem> = {}): IndexItem => ({ id: "n/traefik", index: "kild", official: true, kind: "ingress", name: "Traefik", summary: "Routes traffic.", publisher: "Acme", tier: "verified", tags: ["proxy"], alsoIn: [], update: false, latest: ver(), ...i });
const at = (i: Partial<NonNullable<IndexItem["installed"]>> = {}) => ({ version: "3.1.0", file: "n-traefik.kild.kpkg", pinned: false, at: "2026-11-01T12:00:00Z", instances: 1, index: "kild", ...i });
const op = (o: Partial<IndexOperation> = {}): IndexOperation => ({ component: "n/traefik", index: "kild", version: "3.2.0", phase: "download", done: 0, total: 0, startedAt: "2026-12-22T11:59:00Z", ...o });
const update = (i: Partial<IndexItem> = {}) => item({ installed: at(), update: true, ...i });

describe("permissions", () => {
  const p = (name: string, values?: string[], write?: boolean): ComponentPermission => ({ name, values, write });

  it("warns about one this Kild does not know", () => {
    expect(permissionLine(p("telepathy", ["all"]))).toMatchObject({ title: "telepathy (this Kild does not know what that is)", only: "It names: all", risky: true });
  });

  it("lists as absent only what is absent, and never says cannot", () => {
    expect(absence([p("internet")])).toBe("It does not ask for: root, secrets, firewall changes.");
    expect(absence([p("network"), p("secrets")])).toBe("It does not ask for: root.");
    expect(absence([p("root")])).toBe(""); // root reads every secret
    expect(absence([])).toBe("");
  });

  it("splits an update into what is new and what stays", () => {
    const files = p("files", ["/etc/a", "/etc/b"], true);
    const { fresh, same } = splitPermissions({ permissions: [files, p("network"), p("internet")], newPermissions: [p("files", ["/etc/b"], true), p("network")] });
    expect(fresh.map((x) => x.name)).toEqual(["files", "network"]);
    expect(same).toEqual([{ ...files, values: ["/etc/a"] }, p("internet")]);
  });
});

describe("statusOf", () => {
  it("shows the one thing that matters most", () => {
    const text = (i: IndexItem) => statusOf(i).text;
    expect(text(item())).toBe("");
    expect(text(item({ index: "kild-official", official: false }))).toBe("From kild-official");
    // A name that borrows trust is said on the card, before anybody opens it.
    expect(statusOf(item({ index: "my-lab", official: false, notKild: true, lookalike: "n/caddy" }))).toEqual({ text: "Not from Kild: my-lab", tone: "warning" });
    expect(statusOf(item({ index: "my-lab", official: false, lookalike: "n/caddy" }))).toEqual({ text: "Looks like n/caddy", tone: "warning" });
    expect(text(item({ alsoIn: ["my-lab"] }))).toBe("From Kild's index");
    expect(text(item({ latest: ver({ blocked: "x", blockedTag: "Needs Kild 0.14" }) }))).toBe("Needs Kild 0.14");
    expect(text(update())).toBe("3.1.0 to 3.2.0");
    expect(text(update({ latest: ver({ newPermissions: [{ name: "root" }] }) }))).toBe("Update, asks for more");
    expect(text(update({ installed: at({ revoked: { type: "malware", reason: "x", date: "2026-12-12T00:00:00Z" } }) }))).toBe("3.1.0 was withdrawn");
    expect(text(item({ installed: at({ pinned: true }) }))).toBe("Pinned to 3.1.0");
  });
});

describe("laterOperation", () => {
  it("never takes progress back, and lets a new installation in", () => {
    const started = op();
    const half = op({ done: 5, total: 10 });
    const done = op({ phase: "done", finishedAt: "x" });
    expect(laterOperation(done, started)).toBe(done); // the answer came after the events
    expect(laterOperation(half, started)).toBe(half);
    expect(laterOperation(half, done)).toBe(done);
    const next = op({ startedAt: "2026-12-22T12:30:00Z" });
    expect(laterOperation(done, next)).toBe(next);
    expect(laterOperation(next, done)).toBe(next);
  });
});

describe("updatePlan", () => {
  it("takes only what asks for nothing new and keeps its key", () => {
    const [ok, asks, key, pinned, busy, none] = [
      update({ id: "n/a" }),
      update({ id: "n/b", latest: ver({ newPermissions: [{ name: "network" }] }) }),
      update({ id: "n/c", keyChanged: "They called." }),
      update({ id: "n/d", installed: at({ pinned: true }) }),
      update({ id: "n/e", operation: op() }),
      item({ id: "n/f", installed: at() }),
    ];
    expect(updatePlan([ok, asks, key, pinned, busy, none])).toEqual({ now: [ok], review: [asks, key], pinned: [pinned] });
  });
});

describe("revokedText", () => {
  const rev = { type: "vulnerability" as const, reason: "it leaks keys", date: "2026-12-12T12:00:00Z", fixed: "3.1.1" };

  it("goes back when there is no fix, but not to a taken-over publisher", () => {
    const i = item({ installed: at({ previous: "3.0.4" }) });
    expect(revokedText(i, { ...rev, fixed: undefined }, 1, NOW)).toMatchObject({ way: { version: "3.0.4", label: "Go back to 3.0.4", update: false } });
    expect(revokedText({ ...i, installed: { ...i.installed!, previousRevoked: true } }, { ...rev, fixed: undefined }, 1, NOW).way).toBeUndefined();
    const bad = revokedText(i, { ...rev, fixed: undefined, type: "malware" }, 1, NOW);
    expect(bad.body).toContain("Stop it now, then change every secret it could see.");
    expect(bad.way).toBeUndefined();
  });
});

describe("words", () => {
  it("opens only https links", () => {
    expect(safeUrl("https://a.example.com/x")).toBe("https://a.example.com/x");
    for (const u of ["javascript:alert(1)", "http://a.example.com", "data:text/html,x", "https://%", "", undefined]) expect(safeUrl(u)).toBeUndefined();
  });

  it("shows where a link leads, also to a look-alike host", () => {
    expect(urlText("https://a.example.com/x/?q=1")).toBe("a.example.com/x");
    expect(urlText("https://kıld.example.com/")).toBe("xn--kld-jua.example.com");
  });
});
