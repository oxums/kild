import { describe, expect, it } from "vitest";
import { sshVariants } from "@/shell-tab/ssh";
import { append, emptySeries, fromApi, metricsView, share, windowed, type SbSample } from "./metrics";

const at = (t: number, v = 1): SbSample => ({ t, cpu: v, mem: v, rx: v, tx: v, ioRead: v, ioWrite: v, pids: v });

describe("sandbox metrics", () => {
  it("reads the API's nullable columns, padding short ones", () => {
    const s = fromApi({ t: [1, 2], cpu: [0.5], mem: null, rx: [1, 2], tx: [3, 4], ioRead: [5, 6], ioWrite: [7, 8], pids: [9, 10] });
    expect(s.cpu).toEqual([0.5, 0]);
    expect(s.mem).toEqual([0, 0]);
    expect(fromApi({ t: null }).t).toEqual([]);
  });

  it("appends only newer samples", () => {
    const s = append(append(emptySeries(), at(10)), at(20, 2));
    expect(s.t).toEqual([10, 20]);
    expect(append(s, at(20, 9))).toBe(s);
    expect(append(s, at(5))).toBe(s);
  });

  it("joins history and tail within the range", () => {
    const base = fromApi({ t: [0, 1000, 2000], cpu: [1, 2, 3], mem: [1, 2, 3], rx: [0, 0, 0], tx: [0, 0, 0], ioRead: [0, 0, 0], ioWrite: [0, 0, 0], pids: [1, 1, 1] });
    const tail = append(append(emptySeries(), at(1500)), at(3000, 4)); // 1500 is older than the history's end: dropped
    const w = windowed(base, tail, 1500);
    expect(w.t).toEqual([2000, 3000]);
    expect(w.cpu).toEqual([3, 4]);
  });

  it("explains every state", () => {
    expect(metricsView({ state: "running", message: "" }).kind).toBe("live");
    expect(metricsView({ state: "creating", message: "" }).kind).toBe("booting");
    expect(metricsView({ state: "paused", message: "" }).kind).toBe("paused");
    expect(metricsView({ state: "resuming", message: "" }).kind).toBe("busy");
    expect(metricsView({ state: "failed", message: "pull access denied" })).toMatchObject({ kind: "gone", text: "pull access denied" });
  });

  it("clamps the memory share", () => {
    expect(share(512, 1024)).toBe(0.5);
    expect(share(2048, 1024)).toBe(1);
    expect(share(1, 0)).toBe(0);
  });
});

describe("ssh variants", () => {
  it("builds a sandbox's commands and config entry", () => {
    const v = sshVariants({ command: "ssh sandbox_ab12@kild.example -p 2222", user: "sandbox_ab12", host: "", port: 2222 }, "")!;
    expect(v.scp).toBe("scp -P 2222 ./file.txt sandbox_ab12@kild.example:");
    expect(v.alias).toBe("kild-sandbox_ab12");
    expect(v.config).toBe("Host kild-sandbox_ab12\n  HostName kild.example\n  Port 2222\n  User sandbox_ab12");
  });

  it("leaves the port out on 22", () => {
    const v = sshVariants({ command: "ssh web.prod.shop@kild.example", user: "web.prod.shop", host: "", port: 22 })!;
    expect(v.config).toBe("Host kild-web-prod-shop\n  HostName kild.example\n  User web.prod.shop");
    expect(v.scp).toBe("scp ./file.txt web.prod.shop@kild.example:/app/");
  });
});
