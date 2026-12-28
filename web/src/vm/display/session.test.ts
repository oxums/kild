import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { DisplaySession, type DisplayState } from "./session";
import type { ScreenViewer, ViewerEnd } from "./viewer";

type On = { onPicture(): void; onEnd(e: ViewerEnd): void };
const flush = () => vi.advanceTimersByTimeAsync(0);
const closed = (reason: string): ViewerEnd => ({ why: "closed", code: 4000, reason });

function made(open: (how: { takeOver?: boolean; resume?: string }) => Promise<string>) {
  const states: DisplayState[] = [];
  const views: (On & { closed: number })[] = [];
  const s = new DisplaySession({
    open: vi.fn(open),
    viewer: async (_, on) => {
      const v = { ...on, closed: 0 };
      views.push(v);
      return { close: () => v.closed++ } as unknown as ScreenViewer;
    },
    retry: () => 1000,
    change: (x) => states.push(x),
  });
  return { s, states, views, phase: () => s.state.phase };
}

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

it("connects again by itself, as the same viewer, and says so", async () => {
  let n = 0;
  const hows: unknown[] = [];
  const t = made(async (how) => (hows.push(how), `dsp_${++n}`));
  void t.s.connect();
  expect(t.phase()).toBe("connecting");
  await flush();
  t.views[0]!.onPicture();
  expect(t.phase()).toBe("open");
  t.views[0]!.onEnd(closed("restarting"));
  expect(t.phase()).toBe("reconnecting");
  await vi.advanceTimersByTimeAsync(1000);
  expect(hows[1]).toEqual({ takeOver: undefined, resume: "dsp_1" });
  t.views[1]!.onPicture();
  expect(t.phase()).toBe("open");
  t.views[0]!.onEnd(closed("no_access")); // the old one has nothing to say any more
  expect(t.phase()).toBe("open");
});

it("takes the place of its own request when it is asked twice at once", async () => {
  let n = 0;
  const hows: { resume?: string }[] = [];
  const t = made(async (how) => {
    hows.push(how);
    await new Promise((r) => setTimeout(r, 500));
    return `dsp_${++n}`;
  });
  void t.s.connect(); // the machine started
  await flush();
  void t.s.connect(); // and its state came in once more
  await vi.advanceTimersByTimeAsync(2000);
  expect(hows.map((h) => h.resume)).toEqual([undefined, "dsp_1"]);
  expect(t.views).toHaveLength(1);
});

it("gives up on a screen that never shows anything, and says what to look at", async () => {
  for (const [reason, title] of [
    ["", "No picture arrives"],
    ["no_answer", "The screen does not answer"],
  ] as const) {
    const t = made(async () => "dsp_1");
    void t.s.connect();
    for (let i = 0; i < 6; i++) {
      await vi.advanceTimersByTimeAsync(20_000);
      t.views[i]!.onEnd(closed(reason));
    }
    expect(t.s.state).toMatchObject({ phase: "failed", problem: { title } });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(t.views).toHaveLength(6);
    void t.s.connect(); // Try again starts over
    await flush();
    t.views[6]!.onEnd(closed(reason));
    expect(t.phase()).toBe("connecting");
  }
});

it("does not take a screen from anybody unasked", async () => {
  const t = made(async (how) => {
    if (!how.takeOver) throw new ApiError(409, "Ada is using this screen", "One at a time.", "display_in_use");
    return "dsp_1";
  });
  void t.s.connect();
  await flush();
  expect(t.s.state).toEqual({ phase: "busy", problem: { title: "Ada is using this screen", text: "One at a time." } });
  await vi.advanceTimersByTimeAsync(60_000);
  expect(t.phase()).toBe("busy");
  void t.s.connect(true);
  await flush();
  t.views[0]!.onPicture();
  t.views[0]!.onEnd(closed("taken_over:Grace"));
  expect(t.s.state).toEqual({ phase: "moved", by: "Grace" });
  await vi.advanceTimersByTimeAsync(60_000);
  expect(t.views).toHaveLength(1);
});

it("waits out a restart, and then says what is wrong", async () => {
  let up = true;
  const t = made(async () => {
    if (!up) throw new ApiError(409, "The machine is off", "Start it.", "vm_off");
    return "dsp_1";
  });
  void t.s.connect();
  await flush();
  t.views[0]!.onPicture();
  up = false;
  t.views[0]!.onEnd(closed("closed"));
  await vi.advanceTimersByTimeAsync(5000);
  expect(t.phase()).toBe("reconnecting");
  await vi.advanceTimersByTimeAsync(60_000);
  expect(t.s.state).toMatchObject({ phase: "failed", problem: { title: "The machine is off" } });
});

it("goes on trying while the server is away, but not without rights", async () => {
  let status = 0;
  const t = made(async () => {
    throw new ApiError(status, "No", "why", status === 403 ? "forbidden" : undefined);
  });
  void t.s.connect();
  await vi.advanceTimersByTimeAsync(120_000);
  expect(t.phase()).toBe("connecting");
  status = 403;
  await vi.advanceTimersByTimeAsync(20_000);
  expect(t.phase()).toBe("failed");
});

it("lets go for good, also of what is still on its way", async () => {
  let give: (session: string) => void = () => {};
  const t = made(() => new Promise((f) => (give = f)));
  void t.s.connect();
  t.s.stop("away");
  give("dsp_1");
  await vi.advanceTimersByTimeAsync(60_000);
  expect(t.phase()).toBe("away");
  expect(t.views).toHaveLength(0);
});
