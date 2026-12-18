import { describe, expect, it } from "vitest";
import { accessSig, accessSteps, addressReach, filterRepos, sameAddress, withBrowser, hideAccess, parseHidden, moveActive, pickerQuery, pickerState, promptVisible, repoRef, reposLabel, scrollFor, since, sortRepos } from "./logic";
import type { GitHubApp, GitHubRepo, SourceAccess } from "./types";

const repo = (fullName: string, p: Partial<GitHubRepo> = {}): GitHubRepo => {
  const [owner, name] = fullName.split("/") as [string, string];
  return { instanceId: "g1", installationId: 1, id: fullName, fullName, owner, name, ownerAvatarUrl: "", private: false, defaultBranch: "main", webUrl: "", description: "", pushedAt: "2026-01-01T00:00:00Z", yours: false, ...p };
};
const app = (counts: number[]): GitHubApp => ({
  instanceId: "g1",
  name: "github",
  running: true,
  appName: "Kild",
  slug: "kild",
  owner: "acme",
  htmlUrl: "",
  settingsUrl: "",
  installUrl: "",
  webUrl: "https://github.com",
  repoCount: counts.reduce((a, b) => a + b, 0),
  installations: counts.map((n, i) => ({ id: i, account: `a${i}`, accountType: "User", avatarUrl: "", htmlUrl: "", repositorySelection: "all", repoCount: n, suspended: false })),
});

describe("pickerQuery", () => {
  it("a GitHub URL selects without filtering", () => {
    expect(pickerQuery("https://github.com/Acme/Web.git")).toEqual({ filter: "", selected: "acme/web" });
    expect(pickerQuery("github.com/acme/web/tree/dev")).toEqual({ filter: "", selected: "acme/web" });
  });
  it("owner/name filters and selects; other text only filters", () => {
    expect(pickerQuery(" acme/web ")).toEqual({ filter: "acme/web", selected: "acme/web" });
    expect(pickerQuery("shop api")).toEqual({ filter: "shop api" });
    expect(pickerQuery("")).toEqual({ filter: "" });
  });
});

describe("sortRepos", () => {
  const rs = [repo("a/old", { pushedAt: "2025-01-01T00:00:00Z" }), repo("a/new", { pushedAt: "2026-06-01T00:00:00Z" }), repo("b/mine", { yours: true, pushedAt: "2024-01-01T00:00:00Z" }), repo("a/same")];
  it("yours first, then newest push, then name", () => {
    expect(sortRepos(rs, true).map((r) => r.fullName)).toEqual(["b/mine", "a/new", "a/same", "a/old"]);
  });
  it("without yours-first, push time only", () => {
    expect(sortRepos(rs, false).map((r) => r.fullName)).toEqual(["a/new", "a/same", "a/old", "b/mine"]);
  });
  it("bad dates sort last, by name", () => {
    expect(sortRepos([repo("z/x", { pushedAt: "" }), repo("a/x", { pushedAt: "" })], false).map((r) => r.fullName)).toEqual(["a/x", "z/x"]);
  });
});

describe("filterRepos", () => {
  const rs = [repo("acme/docs", { description: "the web site" }), repo("acme/admin-web"), repo("web/tools"), repo("acme/webshop")];
  it("name prefix beats owner/name substring beats description", () => {
    expect(filterRepos(rs, "web").map((r) => r.fullName)).toEqual(["web/tools", "acme/webshop", "acme/admin-web", "acme/docs"]);
  });
  it("an exact name ranks first", () => {
    expect(filterRepos([repo("a/shop-go"), repo("a/shop")], "shop").map((r) => r.fullName)).toEqual(["a/shop", "a/shop-go"]);
    expect(filterRepos([repo("a/shop-go"), repo("a/shop")], "a/shop").map((r) => r.fullName)).toEqual(["a/shop", "a/shop-go"]);
  });
  it("every word must match somewhere", () => {
    expect(filterRepos(rs, "acme site").map((r) => r.fullName)).toEqual(["acme/docs"]);
    expect(filterRepos(rs, "nothing")).toEqual([]);
  });
  it("empty filter keeps the order", () => {
    expect(filterRepos(rs, "  ")).toEqual(rs);
  });
});

describe("moveActive", () => {
  it("arrows wrap and start from the ends", () => {
    expect(moveActive("ArrowDown", -1, 3, 5)).toBe(0);
    expect(moveActive("ArrowDown", 2, 3, 5)).toBe(0);
    expect(moveActive("ArrowUp", -1, 3, 5)).toBe(2);
    expect(moveActive("ArrowUp", 0, 3, 5)).toBe(2);
  });
  it("pages clamp, Home and End jump", () => {
    expect(moveActive("PageDown", 1, 10, 5)).toBe(6);
    expect(moveActive("PageDown", 8, 10, 5)).toBe(9);
    expect(moveActive("PageUp", 2, 10, 5)).toBe(0);
    expect(moveActive("Home", 7, 10, 5)).toBe(0);
    expect(moveActive("End", 0, 10, 5)).toBe(9);
  });
  it("other keys and empty lists", () => {
    expect(moveActive("a", 0, 3, 5)).toBeUndefined();
    expect(moveActive("ArrowDown", 0, 0, 5)).toBe(-1);
    expect(moveActive("Home", 0, 0, 5)).toBeUndefined();
  });
});

describe("labels", () => {
  it("repoRef uses the web host (GHES) or github.com", () => {
    expect(repoRef(repo("acme/web"))).toBe("github.com/acme/web");
    expect(repoRef(repo("acme/web", { webUrl: "https://git.corp.dev/acme/web" }))).toBe("git.corp.dev/acme/web");
  });
  it("since: minutes to years", () => {
    const now = Date.parse("2026-12-13T12:00:00Z");
    const at = (s: number) => new Date(now - s * 1000).toISOString();
    expect(since(at(10), now)).toBe("just now");
    expect(since(at(300), now)).toBe("5m ago");
    expect(since(at(3 * 3600), now)).toBe("3h ago");
    expect(since(at(3 * 86400), now)).toBe("3d ago");
    expect(since(at(120 * 86400), now)).toBe("4mo ago");
    expect(since(at(800 * 86400), now)).toBe("2y ago");
    expect(since("nope", now)).toBe("");
    expect(since(new Date(now + 5000).toISOString(), now)).toBe("just now");
  });
  it("scrollFor keeps rows in view", () => {
    expect(scrollFor(0, 34, 100, 170)).toBe(0);
    expect(scrollFor(10, 34, 0, 170)).toBe(34 * 11 - 170);
    expect(scrollFor(3, 34, 34, 170)).toBe(34);
  });
  it("reposLabel", () => {
    expect(reposLabel([app([1])])).toBe("1 repository");
    expect(reposLabel([app([100, 52])])).toBe("152 repositories in 2 accounts");
  });
});

describe("pickerState", () => {
  it("covers every state", () => {
    expect(pickerState(undefined, true, false)).toBe("loading");
    expect(pickerState(undefined, false, false)).toBe("error");
    expect(pickerState({ canUse: true, apps: [] }, false, true)).toBe("error");
    expect(pickerState({ canUse: true, apps: [] }, false, false)).toBe("no-app");
    expect(pickerState({ canUse: false, apps: [app([1])] }, false, false)).toBe("not-shared");
    expect(pickerState({ canUse: true, apps: [app([])] }, false, false)).toBe("no-install");
    expect(pickerState({ canUse: true, apps: [app([3])] }, false, false)).toBe("ready");
  });
});

describe("approve-from-GitHub prompt", () => {
  const inst = (id: string, granted: boolean, suspended = false) => ({ id, account: id, organization: false, granted, suspended, settingsUrl: `https://github.com/settings/installations/${id}` });
  const access = (p: Partial<SourceAccess>): SourceAccess => ({
    instanceId: "g1", appName: "Kild", permission: "checks: write", ready: false, pending: "app", appGranted: false,
    appSettingsUrl: "https://github.com/settings/apps/kild/permissions", installations: [inst("acme", false)], checkedAt: "", ...p,
  });

  it("names the step to do", () => {
    expect(accessSteps(access({}))).toEqual({ app: "now", installations: "later" });
    expect(accessSteps(access({ appGranted: true, pending: "installations" }))).toEqual({ app: "done", installations: "now" });
    expect(accessSteps(access({ appGranted: true, ready: true, pending: "", installations: [inst("acme", true), inst("old", false, true)] }))).toEqual({ app: "done", installations: "done" });
  });

  it("stays hidden only for the state that was dismissed, until the snooze ends", () => {
    const a = access({});
    const d = { sig: accessSig(a), until: 1000 };
    expect(promptVisible(a, undefined, 0)).toBe(true);
    expect(promptVisible(a, d, 999)).toBe(false);
    expect(promptVisible(a, d, 1000)).toBe(true);
    // Step 1 done: a new state, so it shows again at once.
    expect(promptVisible(access({ appGranted: true, pending: "installations" }), d, 0)).toBe(true);
    expect(promptVisible(access({ ready: true, pending: "", appGranted: true }), undefined, 0)).toBe(false);
    expect(promptVisible(null, undefined, 0)).toBe(false);
  });

  it("keeps hidden prompts in the user setting, dropping lapsed ones and garbage", () => {
    expect(parseHidden("")).toEqual({});
    expect(parseHidden("not json")).toEqual({});
    expect(parseHidden('{"g1":{"sig":"x","until":5},"bad":{"until":"soon"}}')).toEqual({ g1: { sig: "x", until: 5 } });
    const next = hideAccess({ old: { sig: "y", until: 10 }, live: { sig: "z", until: 500 } }, access({}), 100, 60);
    expect(next).toEqual({ live: { sig: "z", until: 500 }, g1: { sig: accessSig(access({})), until: 160 } });
  });
});

describe("forge addresses", () => {
  it("judges reach as the server does: local names and private ranges get no webhooks", () => {
    expect(addressReach("https://kild.example.com")).toBe("internet");
    expect(addressReach("http://localhost:8080")).toBe("local");
    expect(addressReach("http://app.localhost")).toBe("local");
    expect(addressReach("http://192.168.1.4:8080")).toBe("local");
    expect(addressReach("http://[::1]:8080")).toBe("local");
    expect(addressReach("not a url")).toBe("local");
  });

  it("adds this browser's address once", () => {
    const tunnel = { url: "https://kild.acme.dev", label: "Tunnel", source: "tunnel" as const, reach: "internet" as const };
    expect(sameAddress("https://KILD.acme.dev/", "https://kild.acme.dev")).toBe(true);
    expect(withBrowser([tunnel], "https://kild.acme.dev")).toEqual([tunnel]);
    const out = withBrowser([tunnel], "http://localhost:5173");
    expect(out).toHaveLength(2);
    expect(out[1]).toMatchObject({ url: "http://localhost:5173", source: "browser", reach: "local" });
  });
});
