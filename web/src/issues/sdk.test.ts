import { afterEach, describe, expect, it, vi } from "vitest";
import { parseDsn, postTest } from "./sdk";

const DSN = "https://4f1c@kild.example.com/1482003915";

describe("the test error", () => {
  afterEach(() => vi.unstubAllGlobals());
  it("sends no cookies, and says what is wrong when it cannot send", async () => {
    const fetch = vi.fn(async () => new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetch);
    await postTest(DSN, 5000);
    expect(fetch).toHaveBeenCalledWith(parseDsn(DSN).url, expect.objectContaining({ method: "POST", credentials: "omit" }));
    vi.stubGlobal("fetch", async () => Promise.reject(new TypeError("Failed to fetch")));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ message: "Your browser could not send to https://kild.example.com", code: "not_reached" });
    vi.stubGlobal("fetch", async () => Response.json({ title: "Wrong key", detail: "Copy it again.", code: "wrong_key" }, { status: 403 }));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ status: 403, message: "Wrong key", detail: "Copy it again.", code: "wrong_key" });
    vi.stubGlobal("fetch", async () => new Response("<html>", { status: 502 }));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ status: 502, detail: "It answered 502." });
  });
});
