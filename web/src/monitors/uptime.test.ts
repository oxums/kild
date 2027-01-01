import { describe, expect, it } from "vitest";
import { blank, changeCheck } from "./logic";

describe("uptime checks", () => {
  const http = { ...blank("uptime"), name: "Shop", url: "https://shop.example.com/health" };

  it("keeps the host when switching type, and drops the old type's fields", () => {
    const tcp = changeCheck(http, "tcp");
    expect(tcp).toMatchObject({ checkType: "tcp", host: "shop.example.com", name: "Shop" });
    expect(tcp.url).toBeUndefined();
    expect(changeCheck(tcp, "cert")).toMatchObject({ checkType: "cert", host: "shop.example.com", port: 443 });
    expect(changeCheck(tcp, "dns")).toMatchObject({ record: "A" });
    const back = changeCheck(tcp, "http");
    expect(back).toMatchObject({ checkType: "http", url: "https://shop.example.com" });
    expect(back.host).toBeUndefined();
  });
});
