import { describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import type { CommitView, Entry, UploadView } from "./api";
import { backoffMs, hashAll, listKey, pool, reroot, resumable, retryable, runUpload, siteFiles, storageKey, withRetry, type LocalFile, type Progress, type UploadOptions } from "./upload";

// The "hash" of a test file is its text, so equal content shares a hash (jsdom's Blob can't be read back by Response).
const texts = new WeakMap<Blob, string>();
const file = (path: string, body: string): LocalFile => {
  const b = new Blob([body]);
  texts.set(b, body);
  return { path, file: b };
};
const digest = async (b: Blob) => `h:${texts.get(b)}`;

function memStorage() {
  const m = new Map<string, string>();
  return { m, getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v), removeItem: (k: string) => void m.delete(k) };
}

/** A fake server: it already has `has`, remembers uploads, and records every call. */
function fakeApi(has: string[] = []) {
  const known = new Set(has);
  const uploads = new Map<string, Entry[]>();
  const calls: string[] = [];
  let n = 0;
  const view = (id: string): UploadView => {
    const entries = uploads.get(id)!;
    const missing = [...new Set(entries.map((e) => e.hash))].filter((h) => !known.has(h));
    return { deploy: id, missing, missingBytes: 0, files: entries.length, bytes: 0, expiresAt: new Date(Date.now() + 3_600_000).toISOString() };
  };
  const api = {
    calls,
    known,
    uploads,
    start: vi.fn(async (_site: string, files: Entry[]) => {
      const id = `upl_${++n}`;
      uploads.set(id, files);
      calls.push(`start ${id}`);
      return view(id);
    }),
    upload: vi.fn(async (_site: string, id: string) => {
      calls.push(`upload ${id}`);
      if (!uploads.has(id)) throw new ApiError(404, "Upload not found", "expired", "no_upload");
      return view(id);
    }),
    put: vi.fn(async (hash: string, _id: string, body: Blob, o?: { onProgress?(n: number): void }) => {
      calls.push(`put ${hash}`);
      o?.onProgress?.(body.size);
      known.add(hash);
    }),
    commit: vi.fn(async (_site: string, id: string): Promise<CommitView> => {
      calls.push(`commit ${id}`);
      if (view(id).missing.length) throw new ApiError(409, "Files not sent", "send them", "missing_files");
      return { deployment: { id: "dep_1" } as CommitView["deployment"] };
    }),
  };
  return api;
}

const opts = (o: Partial<UploadOptions> = {}): UploadOptions => ({ concurrency: 3, hashConcurrency: 2, retries: 3, backoff: 10, backoffMax: 100, digest, sleep: async () => {}, ...o });

describe("hashAll", () => {
  it("hashes every file and returns them sorted by path, whatever order they finish in", async () => {
    const slow = async (b: Blob) => {
      const t = texts.get(b);
      await new Promise((r) => setTimeout(r, t === "a" ? 20 : 1));
      return `h:${t}`;
    };
    const seen: number[] = [];
    const out = await hashAll([file("z.css", "z"), file("a.html", "a"), file("m/x.js", "x")], { hashConcurrency: 3, digest: slow, onHashed: (n) => seen.push(n) });
    expect(out.map((h) => h.path)).toEqual(["a.html", "m/x.js", "z.css"]);
    expect(out.map((h) => h.hash)).toEqual(["h:a", "h:x", "h:z"]);
    expect(seen).toEqual([1, 2, 3]);
  });
});

describe("pool", () => {
  it("keeps at most n running and returns results in input order", async () => {
    let running = 0;
    let peak = 0;
    const out = await pool([5, 1, 3, 2, 4], 2, async (v) => {
      running++;
      peak = Math.max(peak, running);
      await new Promise((r) => setTimeout(r, v));
      running--;
      return v * 10;
    });
    expect(out).toEqual([50, 10, 30, 20, 40]);
    expect(peak).toBe(2);
  });

  it("stops at the first error", async () => {
    const ran: number[] = [];
    await expect(
      pool([1, 2, 3, 4], 1, async (v) => {
        ran.push(v);
        if (v === 2) throw new Error("boom");
        return v;
      }),
    ).rejects.toThrow("boom");
    expect(ran).toEqual([1, 2]);
  });
});

describe("retry and backoff", () => {
  it("doubles the wait each try up to the cap, and Retry-After wins when longer", () => {
    expect([1, 2, 3, 4, 5].map((a) => backoffMs(a, 500, 4000))).toEqual([500, 1000, 2000, 4000, 4000]);
    expect(backoffMs(1, 500, 4000, 7)).toBe(7000);
    expect(backoffMs(3, 500, 4000, 1)).toBe(2000);
  });

  it("retries the network, timeouts, 429 and 5xx, not client errors or a cancel", () => {
    for (const s of [0, 408, 429, 500, 503]) expect(retryable(new ApiError(s, "x"))).toBe(true);
    for (const s of [400, 401, 404, 409, 413]) expect(retryable(new ApiError(s, "x"))).toBe(false);
    expect(retryable(new DOMException("stop", "AbortError"))).toBe(false);
    expect(retryable(new TypeError("Failed to fetch"))).toBe(true);
  });

  it("withRetry waits with backoff between tries and gives up after `retries`", async () => {
    const waits: number[] = [];
    const fn = vi.fn(async () => {
      throw new ApiError(503, "busy");
    });
    await expect(withRetry(fn, { retries: 3, backoff: 100, backoffMax: 1000, sleep: async (ms) => void waits.push(ms) })).rejects.toThrow("busy");
    expect(fn).toHaveBeenCalledTimes(4);
    expect(waits).toEqual([100, 200, 400]);
  });

  it("withRetry returns once a retry works, and does not retry a 400", async () => {
    let n = 0;
    const ok = await withRetry(async () => (++n < 3 ? Promise.reject(new ApiError(0, "offline")) : "ok"), { retries: 5, backoff: 1, backoffMax: 1, sleep: async () => {} });
    expect([ok, n]).toEqual(["ok", 3]);
    const bad = vi.fn(async () => Promise.reject(new ApiError(400, "bad")));
    await expect(withRetry(bad, { retries: 5, backoff: 1, backoffMax: 1, sleep: async () => {} })).rejects.toThrow("bad");
    expect(bad).toHaveBeenCalledTimes(1);
  });
});

describe("runUpload", () => {
  it("sends only the files the server lacks, once per content, then commits", async () => {
    const api = fakeApi(["h:shared"]);
    const p: Progress[] = [];
    const files = [file("index.html", "<h1>"), file("a.css", "shared"), file("copy.html", "<h1>"), file("b.js", "js")];
    await runUpload(api, "st_1", files, opts({ onProgress: (x) => p.push(x) }));
    expect(api.put.mock.calls.map((c) => c[0]).sort()).toEqual(["h:<h1>", "h:js"]);
    expect(api.start.mock.calls[0]![1].map((e: Entry) => e.path)).toEqual(["a.css", "b.js", "copy.html", "index.html"]);
    expect(api.calls.at(-1)).toBe("commit upl_1");
    const sending = p.filter((x) => x.phase === "sending").at(-1)!;
    expect(sending).toMatchObject({ done: 2, total: 2, reused: 1, bytesTotal: 6, bytesSent: 6 });
    expect(p.at(-1)!.phase).toBe("done");
  });

  it("commits straight away when nothing is missing", async () => {
    const api = fakeApi(["h:a"]);
    await runUpload(api, "st_1", [file("index.html", "a")], opts());
    expect(api.put).not.toHaveBeenCalled();
    expect(api.commit).toHaveBeenCalledTimes(1);
  });

  it("retries a failed send and counts its bytes once", async () => {
    const api = fakeApi();
    let fails = 2;
    api.put.mockImplementation(async (hash: string, _id: string, body: Blob, o?: { onProgress?(n: number): void }) => {
      o?.onProgress?.(body.size);
      if (fails-- > 0) throw new ApiError(503, "busy");
      api.known.add(hash);
    });
    const waits: number[] = [];
    const p: Progress[] = [];
    await runUpload(api, "st_1", [file("index.html", "12345")], opts({ sleep: async (ms) => void waits.push(ms), onProgress: (x) => p.push(x) }));
    expect(api.put).toHaveBeenCalledTimes(3);
    expect(waits).toEqual([10, 20]);
    expect(Math.max(...p.map((x) => x.bytesSent))).toBe(5);
  });

  it("keeps the upload in storage while it runs and forgets it once committed", async () => {
    const api = fakeApi();
    const s = memStorage();
    let during: string | undefined;
    api.commit.mockImplementationOnce(async () => {
      during = s.m.get(storageKey("st_1"));
      return { deployment: { id: "dep_1" } as CommitView["deployment"] };
    });
    await runUpload(api, "st_1", [file("index.html", "a")], opts({ storage: s }));
    expect(JSON.parse(during!).deploy).toBe("upl_1");
    expect(s.m.has(storageKey("st_1"))).toBe(false);
  });

  it("resumes the saved upload of the same folder and sends only what is still missing", async () => {
    const api = fakeApi();
    const s = memStorage();
    const files = [file("index.html", "a"), file("b.js", "b")];
    api.commit.mockRejectedValueOnce(new ApiError(0, "offline"));
    await expect(runUpload(api, "st_1", files, opts({ storage: s, retries: 0 }))).rejects.toThrow("offline");
    expect(s.m.has(storageKey("st_1"))).toBe(true);
    api.put.mockClear();
    api.start.mockClear();
    await runUpload(api, "st_1", files, opts({ storage: s }));
    expect(api.start).not.toHaveBeenCalled();
    expect(api.upload).toHaveBeenCalledWith("st_1", "upl_1");
    expect(api.put).not.toHaveBeenCalled();
  });

  it("starts over when the saved upload is gone (404) or the folder changed", async () => {
    const api = fakeApi();
    const s = memStorage();
    const files = [file("index.html", "a")];
    const list = listKey([{ path: "index.html", hash: "h:a", size: 1 }]);
    s.setItem(storageKey("st_1"), JSON.stringify({ deploy: "upl_gone", list, expiresAt: new Date(Date.now() + 60_000).toISOString() }));
    await runUpload(api, "st_1", files, opts({ storage: s }));
    expect(api.calls.slice(0, 2)).toEqual(["upload upl_gone", "start upl_1"]);

    s.setItem(storageKey("st_1"), JSON.stringify({ deploy: "upl_1", list: "other", expiresAt: new Date(Date.now() + 60_000).toISOString() }));
    api.upload.mockClear();
    await runUpload(api, "st_1", files, opts({ storage: s }));
    expect(api.upload).not.toHaveBeenCalled();
  });

  it("sends again what a 409 missing_files names, then commits", async () => {
    const api = fakeApi();
    api.commit.mockImplementationOnce(async () => {
      api.known.delete("h:a");
      throw new ApiError(409, "Files not sent", "send them", "missing_files");
    });
    await runUpload(api, "st_1", [file("index.html", "a")], opts());
    expect(api.calls).toEqual(["start upl_1", "put h:a", "upload upl_1", "put h:a", "commit upl_1"]);
  });

  it("does not resend on other commit errors", async () => {
    const api = fakeApi();
    api.commit.mockRejectedValueOnce(new ApiError(413, "Over a limit"));
    await expect(runUpload(api, "st_1", [file("index.html", "a")], opts())).rejects.toThrow("Over a limit");
    expect(api.upload).not.toHaveBeenCalled();
  });
});

describe("resumable and listKey", () => {
  const e = [{ path: "a", hash: "1", size: 1 }];
  it("is stable for the same list and changes with any path, hash or size", () => {
    expect(listKey(e)).toBe(listKey([{ ...e[0]! }]));
    expect(listKey(e)).not.toBe(listKey([{ ...e[0]!, size: 2 }]));
    expect(listKey(e)).not.toBe(listKey([{ ...e[0]!, hash: "2" }]));
    expect(listKey(e).startsWith("1:")).toBe(true);
  });
  it("resumes only the same list before it expires", () => {
    const now = 1_000_000;
    const saved = { deploy: "upl_1", list: listKey(e), expiresAt: new Date(now + 1).toISOString() };
    expect(resumable(saved, listKey(e), now)).toBe("upl_1");
    expect(resumable(saved, "other", now)).toBeNull();
    expect(resumable({ ...saved, expiresAt: new Date(now).toISOString() }, listKey(e), now)).toBeNull();
    expect(resumable(null, listKey(e), now)).toBeNull();
  });
});

describe("siteFiles and reroot", () => {
  const pf = (path: string) => ({ path, file: new Blob(["x"]) });
  it("leaves out always-ignored directories but keeps files named like them", () => {
    const out = siteFiles([pf("index.html"), pf("node_modules/x/a.js"), pf("a/.git/HEAD"), pf("node_modules")], ["node_modules", ".git"]);
    expect(out.map((f) => f.path)).toEqual(["index.html", "node_modules"]);
  });
  it("takes a folder off the paths of the files under it", () => {
    expect(reroot([file("dist/index.html", ""), file("dist/a/b.js", ""), file("src/x.ts", ""), file("distx/y", "")], "dist").map((f) => f.path)).toEqual(["index.html", "a/b.js"]);
  });
});
