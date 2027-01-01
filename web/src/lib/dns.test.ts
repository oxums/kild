import { describe, expect, it } from "vitest";
import { slugLabel } from "./dns";

describe("label helpers", () => {
  it("slugs names like core/domain.HostnameFor", () => {
    expect(slugLabel("Web app")).toBe("web-app");
    expect(slugLabel("2fa")).toBe("svc2fa");
    expect(slugLabel("!!!")).toBe("svc");
  });
});
