import { describe, expect, it } from "vitest";
import type { ComponentPermission, IndexItem, IndexOperation, IndexSource, IndexVersionView } from "./api";
import { absence, buttonState, checkedText, compareVersions, day, didYouMean, emptyText, filterItems, groupByKind, kindChoices, kindName, laterOperation, LEAVES_SANDBOX, nothing, permissionLine, revokedText, safeUrl, since, size, sizeOf, sourceLine, splitPermissions, statusOf, trustChoices, updatePlan, urlText, type Filter } from "./logic";

const NOW = Date.parse("2026-12-22T12:00:00Z");
const ver = (v: Partial<IndexVersionView> = {}): IndexVersionView => ({ version: "3.2.0", published: "2026-12-20T12:00:00Z", platforms: [], permissions: [], newPermissions: [], needs: [], tier: "verified", ...v });
const item = (i: Partial<IndexItem> = {}): IndexItem => ({ id: "n/traefik", index: "kild", official: true, kind: "ingress", name: "Traefik", summary: "Routes traffic.", publisher: "Acme", tier: "verified", tags: ["proxy"], alsoIn: [], update: false, latest: ver(), ...i });
const at = (i: Partial<NonNullable<IndexItem["installed"]>> = {}) => ({ version: "3.1.0", file: "n-traefik.kild.kpkg", pinned: false, at: "2026-11-01T12:00:00Z", instances: 1, index: "kild", ...i });
const op = (o: Partial<IndexOperation> = {}): IndexOperation => ({ component: "n/traefik", index: "kild", version: "3.2.0", phase: "download", done: 0, total: 0, startedAt: "2026-12-22T11:59:00Z", ...o });
const update = (i: Partial<IndexItem> = {}) => item({ installed: at(), update: true, ...i });

describe("permissions", () => {
  const p = (name: string, values?: string[], write?: boolean): ComponentPermission => ({ name, values, write });

  it("says each in plain words, with what exactly", () => {
    expect(permissionLine(p("root"))).toMatchObject({ title: "Control this whole server", risky: true });
    expect(permissionLine(p("files", ["/etc/nginx"], true))).toMatchObject({ title: "Read and change files outside its own folder", only: "It names: /etc/nginx", risky: true });
    expect(permissionLine(p("files", ["/etc/nginx"])).title).toBe("Read files outside its own folder");
    expect(permissionLine(p("network")).note).toBe("A mistake here can cut off your sites or your own access.");
    expect(permissionLine(p("listen", ["80", "443"]))).toMatchObject({ title: "Accept connections on ports 80 and 443", risky: false });
    expect(permissionLine(p("listen", ["80"])).title).toBe("Accept connections on port 80");
    expect(permissionLine(p("internet"))).toMatchObject({ title: "Connect to the internet", risky: false });
  });

  it("warns about one this Kild does not know", () => {
    expect(permissionLine(p("telepathy", ["all"]))).toMatchObject({ title: "telepathy (this Kild does not know what that is)", only: "It names: all", risky: true });
  });

  it("says what leaving the sandbox means, first and as something new", () => {
    const line = permissionLine(p(LEAVES_SANDBOX));
    expect(line).toMatchObject({ title: "Leave the sandbox", risky: true });
    expect(line.note).toContain("nothing holds it to its list");
    const { fresh, same } = splitPermissions({ permissions: [p("internet")], newPermissions: [p(LEAVES_SANDBOX)] });
    expect(fresh.map((x) => x.name)).toEqual([LEAVES_SANDBOX]);
    expect(same).toEqual([p("internet")]);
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

describe("buttonState", () => {
  const kind = (i: IndexItem, waiting?: boolean) => buttonState(i, waiting).kind;

  it("follows what is installed", () => {
    expect(kind(item())).toBe("install");
    expect(kind(item(), true)).toBe("waiting");
    expect(kind(item({ installed: at({ instances: 0 }) }))).toBe("setup");
    expect(kind(item({ installed: at() }))).toBe("open");
    const revoked = { type: "malware" as const, reason: "x", date: "2026-12-12T00:00:00Z" };
    expect(buttonState(item({ installed: at({ instances: 0, revoked }) }))).toMatchObject({ kind: "blocked", label: "Set up" });
    expect(kind(item({ installed: at({ revoked }) }))).toBe("open");
    expect(kind(update())).toBe("update");
    expect(kind(item({ installed: at({ error: "The file is gone." }) }))).toBe("reinstall");
    expect(kind(item({ gone: true, latest: undefined, installed: at() }))).toBe("open");
  });

  it("follows an installation", () => {
    expect(kind(item({ operation: op() }))).toBe("waiting");
    expect(buttonState(item({ operation: op({ done: 12 * 2 ** 20, total: 40 * 2 ** 20 }) }))).toEqual({ kind: "downloading", progress: 0.3, tip: "12 of 40 MB. Click to cancel." });
    for (const phase of ["check", "install", "restart", "rollback"] as const) expect(kind(item({ operation: op({ phase }) }))).toBe("working");
    expect(kind(item({ operation: op({ phase: "canceled", finishedAt: "x" }) }))).toBe("install");
  });

  it("offers to try again only what can still be installed", () => {
    const failed = op({ phase: "failed", finishedAt: "x", error: "No space left." });
    expect(buttonState(item({ operation: failed }))).toEqual({ kind: "retry", tip: "No space left." });
    expect(kind(update({ operation: failed }))).toBe("retry");
    expect(kind(item({ operation: failed, latest: ver({ blocked: "Withdrawn." }) }))).toBe("blocked");
    expect(kind(item({ operation: failed, installed: at({ version: "3.2.0" }) }))).toBe("open");
  });

  it("says why it is blocked, also when another index has it installed", () => {
    expect(buttonState(item({ latest: ver({ blocked: "It needs Kild 0.14." }) }))).toEqual({ kind: "blocked", label: "Install", tip: "It needs Kild 0.14." });
    expect(kind(item({ installed: at({ index: "other" }), latest: ver({ blocked: "It is installed from other." }) }))).toBe("blocked");
    expect(buttonState(item({ builtin: true, latest: ver({ blocked: "Built in." }) }))).toMatchObject({ label: "Built in" });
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

describe("filters", () => {
  const items = [
    item(),
    item({ id: "n/mesh", name: "Mesh for Traefik", tier: "community" }),
    item({ id: "dns/meridian", kind: "dns", name: "Meridian DNS", tier: "community", tags: ["domains"], summary: "Works beside Traefik." }),
    item({ id: "dns/atoll", kind: "dns", name: "Atoll", tier: "official", installed: at() }),
  ];
  const f = (x: Partial<Filter> = {}): Filter => ({ q: "", view: "all", ...x });
  const ids = (x: Partial<Filter>) => filterItems(items, f(x)).map((i) => i.id);

  it("needs every word, and puts names that start with it first", () => {
    expect(ids({ q: "traefik" })).toEqual(["n/traefik", "n/mesh", "dns/meridian"]);
    expect(ids({ q: "dns domains" })).toEqual(["dns/meridian"]);
    expect(ids({ view: "installed" })).toEqual(["dns/atoll"]);
    expect(ids({ view: "updates" })).toEqual([]);
  });

  it("counts what the other filters leave, zeros included", () => {
    expect(kindChoices(items, f({ kind: "dns", trust: "verified" })).map((c) => [c.value, c.count])).toEqual([["dns", 0], ["ingress", 1]]);
    expect(trustChoices(items, f({ kind: "dns", trust: "verified" })).map((c) => c.count)).toEqual([1, 0, 1]);
  });

  it("groups by kind", () => {
    expect(groupByKind(items).map((g) => [g.label, g.items.length])).toEqual([["DNS providers", 2], ["Ingress", 2]]);
  });

  it("finds what somebody meant", () => {
    expect(didYouMean(items, "trafik")).toBe("Traefik");
    expect(didYouMean(items, "atol")).toBe("Atoll");
    expect(didYouMean(items, "zzzzzz")).toBeUndefined();
    expect(didYouMean(items, "at")).toBeUndefined();
  });

  it("explains an empty result and the way out", () => {
    expect(nothing(items, f({ q: "trafik" }), "")).toMatchObject({ title: "No components match “trafik”", meant: "Traefik" });
    const dns = nothing(items, f({ kind: "dns", trust: "verified" }), "");
    expect(dns).toMatchObject({ title: "No verified DNS providers", body: "2 match without the Trust filter." });
    expect(dns.loosen?.to).toEqual(f({ kind: "dns", trust: undefined }));
    expect(nothing(items, f({ view: "updates" }), "Checked 2 hours ago.")).toEqual({ title: "Everything is up to date", body: "Checked 2 hours ago." });
    expect(nothing(items, f({ view: "installed" }), "").title).toBe("Nothing installed from the index yet");
  });
});

describe("sourceLine", () => {
  const s = (x: Partial<IndexSource> = {}): IndexSource => ({ id: "a", name: "kild", official: true, location: "https://index.example.com", state: "ready", components: 12, checkedAt: "2026-12-22T10:00:00Z", created: "2026-12-08T10:00:00Z", expires: "2026-12-12T10:00:00Z", ...x });

  it("is quiet when all is well", () => {
    expect(sourceLine(s(), NOW)).toEqual({ tone: "quiet", title: "Kild's index · 12 components · checked 2 hours ago" });
  });

  it("puts a refused list before a frozen one, and a frozen one before no connection", () => {
    const refused = sourceLine(s({ state: "frozen", refused: true, error: "its signature is wrong" }), NOW);
    expect(refused).toMatchObject({ tone: "danger", title: "The new list of Kild's index was refused" });
    expect(refused.text).toBe("Its signature is wrong. Kild kept the list from 2 hours ago. If you did not change the index, someone may be tampering with it.");
    const frozen = sourceLine(s({ state: "frozen", error: "no such host" }), NOW);
    expect(frozen).toMatchObject({ tone: "warning", title: "Kild's index: this list has not been renewed since 8 Dec" });
    expect(frozen.text).toContain("component.index.urls");
    expect(sourceLine(s({ error: "no such host", checkedAt: "2026-12-19T12:00:00Z" }), NOW)).toMatchObject({ tone: "warning", title: "Kild's index: showing the list from 3 days ago", file: true, retry: true });
  });

  it("does not pretend when there is no list", () => {
    expect(sourceLine(s({ state: "notReady", name: "" }), NOW)).toEqual({ tone: "quiet", title: "Kild's own index · not published yet" });
    expect(sourceLine(s({ state: "empty", checkedAt: undefined }), NOW)).toMatchObject({ tone: "info", title: "Kild's index: no list yet", retry: true });
    expect(sourceLine(s({ state: "empty", error: "no such host" }), NOW)).toMatchObject({ tone: "warning", file: true });
  });

  it("says on an empty page why it is empty, without promising a list", () => {
    const title = (sources: IndexSource[], error?: string) => emptyText({ sources, error }).title;
    expect(title([s({ state: "notReady" })])).toBe("Kild's own index is not published yet");
    expect(title([])).toBe("No index is set up");
    expect(title([], "no key")).toBe("Nothing to browse yet");
    expect(emptyText({ sources: [s({ state: "empty", error: "no such host" })] }).body).toContain("above");
    expect(title([s({ state: "notReady" }), s({ id: "b", official: false, components: 0 })])).toBe("The index lists no components yet");
  });

  it("is as old as the oldest index", () => {
    expect(checkedText([s(), s({ checkedAt: "2026-12-20T12:00:00Z" })], NOW)).toBe("Checked 2 days ago.");
    expect(checkedText([s({ checkedAt: undefined })], NOW)).toBe("");
  });
});

it("puts a prerelease before its release", () => {
  expect(["1.0.0", "1.0.0-rc.10", "1.0.0-rc.9", "0.9.0", "1.10.0", "1.9.0"].toSorted(compareVersions)).toEqual(["0.9.0", "1.0.0-rc.9", "1.0.0-rc.10", "1.0.0", "1.9.0", "1.10.0"]);
});

describe("revokedText", () => {
  const rev = { type: "vulnerability" as const, reason: "it leaks keys", date: "2026-12-12T12:00:00Z", fixed: "3.1.1" };

  it("names the fix, and says it runs only when it does", () => {
    const i = update({ latest: ver({ version: "3.1.1" }) });
    const t = revokedText(i, rev, 1, NOW);
    expect(t.title).toBe("Traefik 3.1.0 was withdrawn on 12 Dec");
    expect(t.body).toBe("Reason: It leaks keys. It is still running, because stopping it could take your sites down. Update to 3.1.1, which fixes this.");
    expect(t.way).toEqual({ version: "3.1.1", label: "Update", update: true });
    expect(revokedText(i, rev, 0, NOW).body).not.toContain("running");
  });

  it("goes back when there is no fix, but not to a taken-over publisher", () => {
    const i = item({ installed: at({ previous: "3.0.4" }) });
    expect(revokedText(i, { ...rev, fixed: undefined }, 1, NOW)).toMatchObject({ way: { version: "3.0.4", label: "Go back to 3.0.4", update: false } });
    expect(revokedText({ ...i, installed: { ...i.installed!, previousRevoked: true } }, { ...rev, fixed: undefined }, 1, NOW).way).toBeUndefined();
    const bad = revokedText(i, { ...rev, fixed: undefined, type: "malware" }, 1, NOW);
    expect(bad.body).toContain("Stop it now, then change every secret it could see.");
    expect(bad.way).toBeUndefined();
  });

  it("does not promise a fix that cannot be installed here", () => {
    const t = revokedText(item({ installed: at(), latest: ver({ blocked: "It needs Kild 0.14." }) }), rev, 0, NOW);
    expect(t.body).toContain("3.1.1 fixes this, but it cannot be installed here: It needs Kild 0.14.");
    expect(t.way).toBeUndefined();
  });
});

describe("words", () => {
  it("formats sizes, ages and days", () => {
    expect([size(9.4 * 2 ** 20), size(undefined), sizeOf(0, 2 ** 20)]).toEqual(["9.4 MB", "", "0 of 1 MB"]);
    expect(["2026-12-22T11:59:40Z", "2026-12-22T11:59:00Z", "2026-12-22T10:00:00Z", "2026-12-19T12:00:00Z"].map((t) => since(t, NOW))).toEqual(["just now", "1 minute ago", "2 hours ago", "3 days ago"]);
    expect([day("2026-09-08T12:00:00Z", NOW), day("2025-12-08T12:00:00Z", NOW)]).toEqual(["8 Sep", "8 Dec 2025"]);
  });

  it("opens only https links", () => {
    expect(safeUrl("https://a.example.com/x")).toBe("https://a.example.com/x");
    for (const u of ["javascript:alert(1)", "http://a.example.com", "data:text/html,x", "https://%", "", undefined]) expect(safeUrl(u)).toBeUndefined();
  });

  it("shows where a link leads, also to a look-alike host", () => {
    expect(urlText("https://a.example.com/x/?q=1")).toBe("a.example.com/x");
    expect(urlText("https://kıld.example.com/")).toBe("xn--kld-jua.example.com");
  });

  it("draws a kind named like a member of every object", () => {
    expect(kindName({ kind: "constructor", id: "toString/x" })).toBe("constructor");
  });

  it("doesn't call an unknown kind by the name of a known one", () => {
    expect(kindName({ kind: "teleport", id: "dns/x" })).toBe("teleport");
    expect(kindName({ kind: "", id: "x/y" })).toBe("x");
  });
});
