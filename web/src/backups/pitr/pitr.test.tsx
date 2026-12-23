import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { confirm } from "@/ui/confirm";
import { setBackupsApi, type BackupsApi } from "../api";
import { RestoreWizard } from "../RestoreWizard";
import type { Backup, Restore } from "../types";
import { setPitrApi, type PitrApi, type PitrStatus, type PitrTimeline } from "./api";
import { MomentPicker } from "./MomentPicker";
import { savePitr } from "./ops";
import { PitrChip } from "./PitrChip";
import { PitrSection } from "./PitrSection";
import { pk } from "./queries";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const subject = { envId: "e1", resourceId: "pg", name: "Postgres", kind: "database" as const, engine: "postgres" };
const status = (o: Partial<PitrStatus> = {}): PitrStatus => ({ resourceId: "pg", available: true, enabled: true, state: "protected", chainId: "a", coveredAt: "2026-12-01T00:00:00Z", earliest: "2026-01-01T00:00:00Z", problem: null, windowMs: 7 * 86_400_000, destinationId: "d1", destination: "local", keep: null, storedBytes: 0, estimate: null, warnings: [], nextBaseAt: null, ...o });
const timeline: PitrTimeline = { windows: [{ chainId: "a", from: "2026-01-01T00:00:00Z", to: "2026-12-01T00:00:00Z", live: true }], gaps: [], bases: [], marks: [], now: "2026-12-01T00:00:05Z" };

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.mocked(confirm).mockClear();
  queryClient.clear();
  setBackupsApi({ destinations: async () => [], restores: async () => [], backups: async () => ({ items: [], next: null }) } as unknown as BackupsApi);
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setBackupsApi(null);
  setPitrApi(null);
  vi.unstubAllGlobals();
});

const show = (node: ReactNode) => act(async () => root.render(<QueryClientProvider client={queryClient}>{node}</QueryClientProvider>));
const settled = () => act(async () => void (await new Promise((r) => setTimeout(r, 20))));
const button = (text: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.includes(text))!;
const typeInto = (v: string) =>
  act(async () => {
    const input = el.querySelector<HTMLInputElement>('input[type="datetime-local"]')!;
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });

describe("turning it on", () => {
  const ask = () => new ApiError(428, "This database has replication slots", "They would be dropped.", "confirmation_required");

  it("asks with the server's words and repeats with the confirmation", async () => {
    const put = vi.fn(async (_e: string, _r: string, body: { confirm?: string }) => {
      if (!body.confirm) throw ask();
      return status();
    });
    setPitrApi({ status: async () => status({ enabled: false, state: "off", earliest: null, coveredAt: null }), timeline: async () => timeline, put } as unknown as PitrApi);
    await show(<PitrSection subject={subject} />);
    await settled();
    expect(el.textContent).toContain("Not enough writes measured yet to estimate the cost.");
    expect(el.textContent).toContain("Protection starts now; earlier moments can't be restored.");
    await act(async () => el.querySelector<HTMLElement>('[role="switch"]')!.click());
    await settled();
    expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ title: "This database has replication slots", body: "They would be dropped." }));
    expect(put.mock.calls.map((c) => c[2])).toEqual([{ enabled: true }, { enabled: true, confirm: "yes" }]);
    expect(queryClient.getQueryData<PitrStatus>(pk.status("e1", "pg"))!.enabled).toBe(true);
  });

  it("does nothing when the answer is no, and passes on what is refused", async () => {
    const put = vi.fn(async () => {
      throw ask();
    });
    setPitrApi({ put } as unknown as PitrApi);
    vi.mocked(confirm).mockResolvedValueOnce(false);
    expect(await savePitr(subject, { enabled: true })).toBe(false);
    expect(put).toHaveBeenCalledTimes(1);
    setPitrApi({ put: async () => { throw new ApiError(422, "Not running", "", "not_running"); } } as unknown as PitrApi);
    await expect(savePitr(subject, { enabled: true })).rejects.toMatchObject({ status: 422 });
  });
});

it("says the problem in full, with the guide, while the archive is only behind", async () => {
  const problem = { code: "destination", what: "The archive can't be written", why: "Connection refused.", fix: "Test the destination." };
  setPitrApi({ status: async () => status({ state: "behind", problem }), timeline: async () => timeline } as unknown as PitrApi);
  await show(<PitrSection subject={subject} />);
  await settled();
  expect(el.textContent).toContain("Connection refused.");
  expect(el.querySelector('a[href*="point-in-time-recovery"]')?.getAttribute("href")).toContain("#troubleshooting");
});

it("explains a mark inside a gap instead of moving past what happened", async () => {
  const gap = { from: "2026-11-01T00:00:00Z", to: "2026-11-02T00:00:00Z", code: "slot_lost", reason: "The log was dropped." };
  const t: PitrTimeline = { ...timeline, windows: [{ ...timeline.windows[0]!, to: gap.from, live: false }, { chainId: "a", from: gap.to, to: "2026-12-01T00:00:00Z", live: true }], gaps: [gap], marks: [{ at: "2026-11-01T23:00:00Z", kind: "write", text: "Changed data", detail: "" }] };
  vi.useFakeTimers({ now: Date.parse("2026-11-03T00:00:00Z"), toFake: ["Date"] });
  await show(<MomentPicker subject={subject} status={status({ coveredAt: "2026-11-03T00:00:00Z" })} timeline={t} onRestore={() => {}} tz="UTC" />);
  await act(async () => el.querySelector<HTMLElement>('[aria-label^="Just before"]')!.click());
  expect(el.textContent).toContain("The log was dropped.");
  expect(button("Restore to this moment").disabled).toBe(true);
  vi.useRealTimers();
});

it("says that a replication slot is left, also while it is off", async () => {
  setPitrApi({ status: async () => status({ enabled: false, state: "off", warnings: ["Its slot is still in the database."] }), timeline: async () => timeline } as unknown as PitrApi);
  await show(<PitrSection subject={subject} />);
  await settled();
  expect(el.textContent).toContain("Its slot is still in the database.");
});

it("shows a chip while it is on, none while it is off", async () => {
  await show(<PitrChip status={status({ state: "behind" })} />);
  expect(el.querySelector("[data-tone]")?.getAttribute("data-tone")).toBe("warn");
  await show(<PitrChip status={status({ enabled: false, state: "off" })} />);
  await settled();
  expect(el.querySelector("[data-tone]")).toBeNull();
});

describe("typing a moment", () => {
  const onRestore = vi.fn();
  beforeEach(async () => {
    onRestore.mockClear();
    await show(<MomentPicker subject={subject} status={status()} timeline={timeline} onRestore={onRestore} tz="Europe/Rome" />);
  });
  const restore = () => button("Restore to this moment");

  it("one that happened twice waits for which", async () => {
    expect(restore().disabled).toBe(true);
    await typeInto("2026-10-25T02:30:15");
    expect(el.textContent).toContain("02:30:15 happened twice");
    expect(restore().disabled).toBe(true);
    await act(async () => button("+01:00 · 01:30:15 UTC").click());
    await act(async () => restore().click());
    expect(onRestore).toHaveBeenCalledWith({ targetTime: "2026-10-25T02:30:15+01:00" });
  });

  it("one that was skipped offers both edges", async () => {
    await typeInto("2026-03-29T02:30:00");
    expect(el.textContent).toContain("skipped that time");
    expect(restore().disabled).toBe(true);
    await act(async () => button("03:00:00").click());
    await act(async () => restore().click());
    expect(onRestore).toHaveBeenCalledWith({ targetTime: "2026-03-29T03:00:00+02:00" });
  });

  it("one before the archive says so and offers its start", async () => {
    await typeInto("2025-06-01T10:00:00");
    expect(el.textContent).toContain("older than the archive");
    expect(restore().disabled).toBe(true);
    expect(button("01:00:00")).toBeTruthy();
  });

  it("the slider takes the arrow keys and Enter", async () => {
    await typeInto("2026-06-01T10:00:00");
    const slider = el.querySelector<HTMLElement>('input[type="range"]')!;
    const key = (k: string, shiftKey = false) => act(async () => void slider.dispatchEvent(new KeyboardEvent("keydown", { key: k, shiftKey, bubbles: true, cancelable: true })));
    await key("ArrowRight");
    await key("ArrowLeft", true);
    expect(slider.getAttribute("aria-valuetext")).toContain("09:59:01 +02:00");
    await key("Enter");
    expect(onRestore).toHaveBeenCalledWith({ targetTime: "2026-06-01T09:59:01+02:00" });
  });
});

describe("the wizard", () => {
  const b = (o: Partial<Backup>) => ({ id: "b1", environmentId: "e1", resourceId: "pg", resourceName: "Postgres", method: "dump", engine: "postgres", state: "succeeded", trigger: "manual", note: "", sizeBytes: 1, storedBytes: 1, tiers: [], pinned: false, error: null, restoreTest: null, createdAt: "2026-11-01T10:00:00Z", ...o }) as Backup;
  const resource = { id: "pg", name: "Postgres", kind: "database", icon: "postgres", source: { image: "postgres:17" } };

  it("doesn't offer base backups as dumps", async () => {
    setPitrApi({ status: async () => status({ enabled: false, state: "off", earliest: null }) } as unknown as PitrApi);
    setBackupsApi({ restores: async () => [], backups: async () => ({ items: [b({ note: "a dump" }), b({ id: "b2", method: "base", note: "a base" })], next: null }) } as unknown as BackupsApi);
    await show(<RestoreWizard envId="e1" subject={subject} open onClose={() => {}} />);
    await settled();
    expect(document.body.textContent).toContain("a dump");
    expect(document.body.textContent).not.toContain("a base");
  });

  it("sends a moment without a backup, and shows the copy once it is ready", async () => {
    const { qk } = await import("@/api/queries");
    queryClient.setQueryData(qk.env("e1"), { environment: { id: "e1" }, resources: [resource] });
    queryClient.setQueryData(qk.projects, { projects: [{ id: "p1", name: "Shop" }], environments: [{ id: "e1", projectId: "p1", name: "staging" }] });
    const targetTime = "2026-06-01T10:00:00+02:00";
    const createRestore = vi.fn(async () => ({ id: "rst_1", purpose: "restore", backupId: "b2", sourceEnvironmentId: "e1", sourceResourceId: "pg", targetEnvironmentId: "e1", targetResourceId: "pg", targetResourceName: "Postgres", state: "ready", steps: [], stagedVolumeId: "v", preRestoreBackupId: "", changesetId: "", error: null, resumable: false, targetTime, createdAt: "", updatedAt: "" }) as unknown as Restore);
    setBackupsApi({ createRestore, restores: async () => [await createRestore()] } as unknown as BackupsApi);
    await show(<RestoreWizard envId="e1" subject={subject} moment={{ targetTime }} open onClose={() => {}} />);
    await settled();
    await act(async () => button("Restore a copy to look at").click());
    await settled();
    expect(createRestore).toHaveBeenCalledWith({ targetTime, sourceEnvironmentId: "e1", sourceResourceId: "pg", targetEnvironmentId: "e1", targetResourceId: "pg" });
    expect(document.body.textContent).toContain("The copy is stopped"); // no previewUntil
    expect(button("Start again")).toBeTruthy();
    expect(button("Discard…")).toBeTruthy();
    expect(button("Swap in").disabled).toBe(true);
  });
});
