import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { namesOf } from "@/screens/component-disable";
import { loadResolved } from "@/settings/store";
import { startMock, stopMock } from "./index";
import { newRecoveryCode } from "./security";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.api_failure_rate", 0), set("ui.mock.component_crash_every", 0)]);
});
afterEach(() => {
  stopMock();
  vi.useRealTimers();
});

const run = async <T>(p: Promise<T>) => {
  await vi.advanceTimersByTimeAsync(1000);
  return p;
};
const fails = async (p: Promise<unknown>) => {
  const r = p.catch((e: unknown) => e);
  await vi.advanceTimersByTimeAsync(1000);
  return (await r) as ApiError;
};

describe("recovery key", () => {
  it("formats 32 bytes like core/secrets.RecoveryCode", () => {
    for (let i = 0; i < 50; i++) {
      const c = newRecoveryCode();
      expect(c).toMatch(/^([A-Z2-7]{4}-){12}[A-Z2-7]{4}$/);
      expect(c.at(-1)).toMatch(/[AQ]/); // 256 bits: the last character carries one bit
    }
  });

  it("is pending after setup until confirmed, then needs the password", async () => {
    history.replaceState(null, "", "/?mockState=setup"); // first run
    const { api } = startMock();
    history.replaceState(null, "", "/");
    const s = await run(api.setup({ token: "kild-setup-demo", name: "Ada", email: "ada@example.com", password: "hunter22" }));
    expect(s.recoveryKeyPending).toBe(true);
    const rk = await run(api.setupRecoveryKey());
    expect(rk.text).toContain(rk.code);
    await run(api.confirmRecoveryKeySaved());
    expect((await run(api.session()))?.recoveryKeyPending).toBe(false);
    expect((await fails(api.setupRecoveryKey())).code).toBe("recovery_key_saved");
    expect((await fails(api.revealRecoveryKey("wrong password"))).code).toBe("wrong_password");
    expect((await run(api.revealRecoveryKey("hunter22"))).code).toBe(rk.code);
    const rotated = await run(api.rotateMasterKey("hunter22"));
    expect(rotated.code).not.toBe(rk.code);
    expect(rotated.oldKeyId).toBe(rk.keyId);
  });
});

describe("component default hand-over", () => {
  it("needs a new default when the kind has others, and moves it", async () => {
    const { api } = startMock();
    expect((await fails(api.setComponentEnabled("cmp_docker", false))).code).toBe("default_needs_replacement");
    expect((await fails(api.setComponentEnabled("cmp_docker", false, { newDefault: "cmp_buildkit" }))).code).toBe("bad_new_default");
    await run(api.setComponentEnabled("cmp_docker", false, { newDefault: "cmp_podman" }));
    const list = await run(api.components());
    expect(list.find((c) => c.id === "cmp_podman")).toMatchObject({ isDefault: true, enabled: true });
    expect(list.find((c) => c.id === "cmp_docker")).toMatchObject({ isDefault: false, enabled: false });
  });

  it("refuses the only instance while resources use it", async () => {
    const { api } = startMock();
    const usage = await run(api.componentUsage("cmp_buildkit"));
    expect(usage.count).toBeGreaterThan(0);
    const err = await fails(api.setComponentEnabled("cmp_buildkit", false));
    expect(err.code).toBe("component_in_use");
  });

  it("names the first resources and counts the rest", () => {
    const r = (name: string) => ({ id: name, name });
    expect(namesOf({ count: 1, resources: [r("A")] }, 3)).toBe("“A”");
    expect(namesOf({ count: 2, resources: [r("A"), r("B")] }, 3)).toBe("“A” and “B”");
    expect(namesOf({ count: 7, resources: [r("A"), r("B"), r("C"), r("D")] }, 3)).toBe("“A”, “B”, “C” and 4 more");
  });
});
