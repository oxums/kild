import { describe, expect, it } from "vitest";
import { credUse, fixedByToken, gitHostOf, newTokenUrl, pushBanner } from "./gitcreds";

const host = (s: string) => {
  const r = gitHostOf(s);
  return "host" in r ? r.host : `error: ${r.error}`;
};

describe("gitHostOf (same rules as core/coding GitHost)", () => {
  it("normalises hosts, URLs, user info and the default port", () => {
    expect(host("github.com")).toBe("github.com");
    expect(host("  GitHub.COM ")).toBe("github.com");
    expect(host("https://github.com/acme/api.git")).toBe("github.com");
    expect(host("HTTPS://user:tok@GitLab.com:443/a/b")).toBe("gitlab.com");
    expect(host("github.com:443")).toBe("github.com");
    expect(host("git.example.com:8443")).toBe("git.example.com:8443");
    expect(host("git.example.com:08443")).toBe("git.example.com:8443");
    expect(host("github.com.")).toBe("github.com");
    expect(host("me@github.com/acme")).toBe("github.com");
    expect(host("[::1]:8443")).toBe("[::1]:8443");
    expect(host("forgejo")).toBe("forgejo");
  });
  it("refuses with what to type instead", () => {
    expect(host("")).toMatch(/^error: Empty/);
    expect(host("git@github.com:acme/api")).toMatch(/SSH address/);
    expect(host("http://github.com")).toMatch(/HTTPS only/);
    expect(host("bücher.de")).toMatch(/punycode/);
    expect(host("https://bücher.de")).toMatch(/punycode/);
    expect(host("exa mple.com")).toMatch(/Not a host name/);
    expect(host("host:0")).toMatch(/1 to 65535/);
    expect(host("host:70000")).toMatch(/1 to 65535/);
    expect(host("-bad.com")).toMatch(/Not a host name/);
    expect(host("github.com")).not.toMatch(/error/);
  });
});

describe("credential state", () => {
  const now = Date.parse("2026-12-21T12:00:00Z");
  it("says refused first, then last use", () => {
    expect(credUse({ host: "h", rejectedAt: "2026-12-21T11:00:00Z", lastUsedAt: "2026-12-21T11:59:00Z" }, now)).toEqual({ text: "Refused 1h ago: replace it", tone: "danger" });
    expect(credUse({ host: "h", lastUsedAt: "2026-12-21T11:55:00Z" }, now)).toEqual({ text: "Used 5m ago", tone: "muted" });
    expect(credUse({ host: "h" }, now).text).toBe("Not used yet");
  });
});

describe("push banner", () => {
  it("shows only when pushes will fail", () => {
    expect(pushBanner("ready")).toBeNull();
    expect(pushBanner("unknown")).toBeNull();
    expect(pushBanner(undefined)).toBeNull();
    expect(pushBanner("rejected")).toBe("danger");
    expect(pushBanner("no_credential")).toBe("warning");
    expect(pushBanner("off")).toBe("warning");
    expect(fixedByToken("no_credential")).toBe(true);
    expect(fixedByToken("off")).toBe(false);
  });
  it("links to token pages of well-known hosts only", () => {
    expect(newTokenUrl("github.com")).toMatch(/^https:\/\/github\.com\//);
    expect(newTokenUrl("git.example.com")).toBeNull();
  });
});
