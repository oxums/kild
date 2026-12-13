import { describe, expect, it } from "vitest";
import type { ComponentInstance } from "@/api/types";
import { recommendHeir } from "./component-disable";

const inst = (id: string, enabled: boolean, state: string) => ({ id, name: id, enabled, state }) as unknown as ComponentInstance;

describe("recommendHeir", () => {
  it("prefers a running instance, else the first enabled one", () => {
    expect(recommendHeir([inst("a", true, "stopped"), inst("b", true, "serving")]).id).toBe("b");
    expect(recommendHeir([inst("a", false, "stopped"), inst("b", true, "stopped")])).toMatchObject({ id: "b", why: expect.stringContaining("starts as soon") });
    expect(recommendHeir([inst("a", false, "stopped")]).id).toBe("a");
  });
});
