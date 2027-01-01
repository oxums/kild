import { describe, expect, it } from "vitest";
import { cutOff } from "./logic";
import type { ConnectPeerView } from "./types";

const NOW = Date.parse("2026-12-21T12:00:00Z");
const at = (ms: number) => new Date(NOW + ms).toISOString();

const dev = (over: Partial<ConnectPeerView>): ConnectPeerView => ({
  id: "cp_1",
  projectId: "prj_1",
  environmentId: "env_1",
  userId: "usr_1",
  device: "ana-mbp",
  mode: "ports",
  createdAt: at(-3_600_000),
  expiresAt: at(3_600_000),
  rxBytes: 0,
  txBytes: 0,
  mine: false,
  ...over,
});

describe("cutOff", () => {
  const list = [dev({ id: "a", mode: "ports" }), dev({ id: "b", mode: "tunnel" })];
  it("narrowing the modes cuts the other mode's devices", () => {
    expect(cutOff(list, true, "tunnel").map((d) => d.id)).toEqual(["a"]);
    expect(cutOff(list, true, "ports").map((d) => d.id)).toEqual(["b"]);
    expect(cutOff(list, true, "both")).toEqual([]);
    expect(cutOff([...list, dev({ id: "c", mode: "http" })], true, "ports+http").map((d) => d.id)).toEqual(["b"]);
  });
});
