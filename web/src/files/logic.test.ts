import { describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { saveText, uploadChunked, type PutChunk } from "./logic";
import { mockFiles, resetMockFiles } from "./mock";
import type { FileEntry } from "./types";

const fe = (name: string, o: Partial<FileEntry> = {}): FileEntry => ({ name, path: `/${name}`, size: 0, mode: 0o644, modeText: "-rw-r--r--", modifiedMs: 0, uid: 0, gid: 0, isDir: false, isLink: false, special: false, persistent: false, ...o });

describe("chunked upload", () => {
  const file = new Blob(["0123456789"]);
  const server = () => {
    let held = "";
    const calls: number[] = [];
    const put: PutChunk = async (body, o) => {
      calls.push(o.offset);
      if (o.offset !== held.length) throw Object.assign(new ApiError(409, "Resume", "", "offset_mismatch"), { uploadOffset: held.length });
      held = (o.offset ? held : "") + (await body.text());
      return fe("f", { size: held.length });
    };
    return { put, calls, held: () => held, setHeld: (s: string) => (held = s) };
  };

  it("sends every chunk in order", async () => {
    const s = server();
    const offsets: number[] = [];
    const e = await uploadChunked(s.put, file, { chunk: 4, overwrite: false, onOffset: (n) => offsets.push(n) });
    expect(s.calls).toEqual([0, 4, 8]);
    expect(offsets).toEqual([4, 8, 10]);
    expect(s.held()).toBe("0123456789");
    expect(e.size).toBe(10);
  });

  it("resumes from where the server is (Upload-Offset)", async () => {
    const s = server();
    s.setHeld("012345");
    // The client thinks it got to 4; the server has 6 bytes: carry on from 6.
    await uploadChunked(s.put, file, { chunk: 4, overwrite: false, start: 4 });
    expect(s.calls).toEqual([4, 6]);
    expect(s.held()).toBe("0123456789");
  });

  it("gives up on other errors and endless mismatches", async () => {
    await expect(uploadChunked(async () => Promise.reject(new ApiError(413, "Too large")), file, { chunk: 4, overwrite: false })).rejects.toThrow("Too large");
    const always = vi.fn(async () => Promise.reject(Object.assign(new ApiError(409, "Resume"), { uploadOffset: 0 })));
    await expect(uploadChunked(always, file, { chunk: 4, overwrite: false, maxResumes: 2 })).rejects.toThrow("Resume");
    expect(always).toHaveBeenCalledTimes(3);
  });
});

describe("save with conflict check (against the mock backend)", () => {
  it("saves, then reports a conflict when someone else wrote in between, and force overwrites", async () => {
    resetMockFiles();
    const api = mockFiles();
    const id = "res_web";
    const put = (body: Blob, o: { expectModifiedMs?: number; overwrite?: boolean }) => api.put(id, "/app/server.js", body, o);
    const first = await api.readText(id, "/app/server.js");
    const saved = await saveText(put, "mine 1", first.modifiedMs);
    expect(saved.kind).toBe("saved");
    // Someone else writes it.
    await api.put(id, "/app/server.js", new Blob(["theirs"]), { overwrite: true });
    const stale = saved.kind === "saved" ? saved.entry.modifiedMs : 0;
    const r = await saveText(put, "mine 2", stale);
    expect(r.kind).toBe("conflict");
    expect((await api.readText(id, "/app/server.js")).text).toBe("theirs");
    expect((await saveText(put, "mine 2", stale, true)).kind).toBe("saved");
    expect((await api.readText(id, "/app/server.js")).text).toBe("mine 2");
  });
});
