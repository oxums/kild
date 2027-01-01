import { describe, expect, it } from "vitest";
import { gitHostOf } from "./gitcreds";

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
});
