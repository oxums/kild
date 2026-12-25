import { beforeEach, describe, expect, it, vi } from "vitest";
import { chipLabel, defaultPicks, dnsPhase, domainOfUrl, fileNameOf, hostChips, impactOf, instanceYaml, parseDomain, summary, worst, type Check } from "./doctor-logic";
import { clearWizard, loadWizard, saveWizard } from "./setup-wizard";
import { checkMenu } from "./doctor-parts";

const c = (id: string, status: Check["status"], extra: Partial<Check> = {}): Check => ({ id, group: "host", title: id, status, ...extra });

describe("worst and summary", () => {
  it("rolls up with skip as ok", () => {
    expect(worst([])).toBe("ok");
    expect(worst([c("a", "ok"), c("b", "skip")])).toBe("ok");
    expect(worst([c("a", "ok"), c("b", "warn")])).toBe("warn");
    expect(worst([c("a", "warn"), c("b", "fail"), c("c", "ok")])).toBe("fail");
  });
  it("says it in words", () => {
    expect(summary([c("a", "ok")])).toBe("Everything looks good");
    expect(summary([c("a", "fail"), c("b", "warn"), c("c", "warn")])).toBe("1 problem, 2 warnings");
  });
});

describe("hostChips", () => {
  it("orders host checks and drops other groups", () => {
    const out = hostChips([c("host.kvm", "warn"), { ...c("network.port.80", "ok"), group: "network" }, c("host.os", "ok"), c("host.zzz", "ok")]);
    expect(out.map((x) => x.id)).toEqual(["host.os", "host.kvm", "host.zzz"]);
  });
  it("says what works here beside the processor, by a name that fits the chip", () => {
    expect(hostChips([c("host.parts", "warn"), c("host.memory", "ok"), c("host.arch", "warn")]).map(chipLabel)).toEqual(["Arch", "Works", "Memory"]);
  });
});

describe("impactOf", () => {
  it("names what a missing capability turns off, only when missing", () => {
    expect(impactOf(c("host.kvm", "ok"))).toBeUndefined();
    expect(impactOf(c("host.kvm", "warn"))?.disables).toMatch(/MicroVM/);
    expect(impactOf(c("host.firewall", "warn", { value: "ufw active" }))).toBeUndefined();
    expect(impactOf(c("host.firewall", "warn", { value: "no tools" }))?.instead).toMatch(/nftables/);
  });
});

describe("parseDomain", () => {
  it("accepts what people paste", () => {
    expect(parseDomain("")).toBeNull();
    expect(parseDomain("  Apps.Example.COM. ")).toEqual({ domain: "apps.example.com" });
    expect(parseDomain("https://apps.example.com/x?y")).toEqual({ domain: "apps.example.com" });
  });
  it("explains what's wrong", () => {
    const err = (s: string) => {
      const r = parseDomain(s);
      return r && "error" in r ? r.error : "";
    };
    expect(err("example")).toMatch(/top-level/);
    expect(err("1.2.3.4")).toMatch(/IP address/);
    expect(err("example.com:8080")).toMatch(/port/);
    expect(err("me@example.com")).toMatch(/email/);
    expect(err("a..b")).toMatch(/empty part/);
    expect(err("-a.com")).toMatch(/valid part/);
    expect(err("my.localhost")).toMatch(/localhost/);
  });
  it("reads server.public_url", () => {
    expect(domainOfUrl("https://apps.example.com")).toBe("apps.example.com");
    expect(domainOfUrl("http://localhost:7680")).toBeUndefined();
    expect(domainOfUrl("not a url")).toBeUndefined();
  });
});

describe("dnsPhase", () => {
  const base = { input: "example.com", settled: "example.com", fetching: false, hasResult: false, failed: false };
  it("walks idle → typing → checking → done", () => {
    expect(dnsPhase({ ...base, input: "" })).toBe("idle");
    expect(dnsPhase({ ...base, input: "nope" })).toBe("invalid");
    expect(dnsPhase({ ...base, settled: "example.co" })).toBe("typing");
    expect(dnsPhase({ ...base, fetching: true })).toBe("checking");
    expect(dnsPhase({ ...base, hasResult: true })).toBe("done");
    expect(dnsPhase({ ...base, failed: true })).toBe("error");
  });
});

describe("instanceYaml", () => {
  const at = new Date("2026-12-13T10:00:00Z");
  it("writes the chosen public URL", () => {
    const y = instanceYaml({ reach: "public", domain: "apps.example.com", dataDir: "/var/lib/kild" }, at);
    expect(y).toContain('server:\n  public_url: "https://apps.example.com"');
    expect(y).toContain("/var/lib/kild");
    expect(y).toContain("2026-12-13T10:00:00.000Z");
  });
  it("leaves it commented out without a domain", () => {
    expect(instanceYaml({ reach: "public" }, at)).toMatch(/\n {2}# public_url:/);
  });
});

describe("fileNameOf", () => {
  it("reads Content-Disposition", () => {
    expect(fileNameOf('attachment; filename="kild-diagnostics-1.txt"', "x")).toBe("kild-diagnostics-1.txt");
    expect(fileNameOf(null, "x.txt")).toBe("x.txt");
  });
});

describe("wizard state", () => {
  beforeEach(() => clearWizard());
  it("round-trips and rejects garbage", () => {
    expect(loadWizard()).toBeNull();
    saveWizard({ step: "summary", choices: { reach: "public", domain: "a.com" }, domainInput: "a.com" });
    expect(loadWizard()).toEqual({ step: "summary", choices: { reach: "public", domain: "a.com" }, domainInput: "a.com" });
    sessionStorage.setItem("kild.setup.wizard", JSON.stringify({ step: "token" }));
    expect(loadWizard()).toBeNull();
    sessionStorage.setItem("kild.setup.wizard", "{");
    expect(loadWizard()).toBeNull();
  });
});

describe("defaultPicks", () => {
  it("ticks what can run and isn't set up yet", () => {
    const picks = defaultPicks([
      { component: "c/container", available: true },
      { component: "n/caddy", available: false },
      { component: "g/github", available: true, existing: "cmp_1" },
    ]);
    expect([...picks]).toEqual(["c/container"]);
  });
  it("follows the server's recommendation: extras ticked, ones needing setup never", () => {
    const picks = defaultPicks([
      { component: "b/railpack", available: true, recommended: true },
      { component: "b/dockerfile", available: true, recommended: true },
      { component: "bc/s3", available: true, needsSetup: true, recommended: false },
      { component: "b/gh", available: true, recommended: false }, // component.setup.install_all off
    ]);
    expect([...picks]).toEqual(["b/railpack", "b/dockerfile"]);
  });
});

describe("the fix's command", () => {
  const copyItem = (ch: Check) => {
    const item = checkMenu(ch)[0];
    if (item?.kind !== "item") throw new Error("first entry isn't an item");
    return item;
  };
  it("copies only the command, never the prose", async () => {
    const writeText = vi.fn((text: string) => Promise.resolve(void text));
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const item = copyItem(c("host.firewall", "warn", { fix: "Allow the ingress ports through ufw.", command: "sudo ufw allow 80/tcp && sudo ufw allow 443/tcp" }));
    expect(item.label).toBe("Copy command");
    expect(item.disabled).toBeFalsy();
    item.onSelect();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith("sudo ufw allow 80/tcp && sudo ufw allow 443/tcp"));
  });
  it("is unavailable, with a reason, when the fix isn't a command", () => {
    expect(copyItem(c("network.dns", "fail", { fix: "At your DNS provider, add an A record." })).disabled).toBe("This fix isn't a command");
    expect(copyItem(c("host.cpu", "ok")).disabled).toBe("Nothing to fix");
  });
});
