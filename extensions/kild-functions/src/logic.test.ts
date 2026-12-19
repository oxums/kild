import { expect, test } from "bun:test";
import { agentPrompt, ago, applySettings, contextLabel, lineStats, remember, childrenOf, deploySummary, diffFiles, fileBytes, fileOf, filesUnder, isDev, SETTINGS, settingsText, withSettings, kindOf, parseDiag, parseMessages, prepend, relPath, serial, tunnelHint } from "./logic";

const files = [
  { path: "index.ts", content: "a" },
  { path: "lib/util.ts", content: "b" },
  { path: "lib/deep/x.ts", content: "c" },
];

test("relPath", () => {
  expect(relPath("/")).toBe("");
  expect(relPath("/lib/util.ts")).toBe("lib/util.ts");
  expect(relPath("/lib/")).toBe("lib");
});

test("kindOf: files, implied and empty directories", () => {
  expect(kindOf(files, new Set(), "")).toBe("dir");
  expect(kindOf(files, new Set(), "index.ts")).toBe("file");
  expect(kindOf(files, new Set(), "lib")).toBe("dir");
  expect(kindOf(files, new Set(), "li")).toBeUndefined();
  expect(kindOf(files, new Set(["empty"]), "empty")).toBe("dir");
});

test("childrenOf lists direct children, directories first", () => {
  expect(childrenOf(files, new Set(["assets"]), "")).toEqual([
    ["assets", "dir"],
    ["lib", "dir"],
    ["index.ts", "file"],
  ]);
  expect(childrenOf(files, new Set(), "lib")).toEqual([
    ["deep", "dir"],
    ["util.ts", "file"],
  ]);
});

test("filesUnder", () => {
  expect(filesUnder(files, "lib")).toEqual(["lib/util.ts", "lib/deep/x.ts"]);
  expect(filesUnder(files, "li")).toEqual([]);
});

test("diffFiles and deploySummary", () => {
  const d = diffFiles(files, [{ path: "index.ts", content: "a2" }, { path: "lib/util.ts", content: "b" }, { path: "new.ts", content: "" }]);
  expect(d).toEqual({ created: ["new.ts"], changed: ["index.ts"], deleted: ["lib/deep/x.ts"], any: true });
  expect(deploySummary(d)).toBe("changed: index.ts\nadded: new.ts\nremoved: lib/deep/x.ts");
  expect(diffFiles(files, files).any).toBe(false);
  expect(deploySummary(diffFiles(files, files))).toMatch(/No file changes/);
});

test("isDev and prepend", () => {
  const inv = { id: "1", functionId: "f", trigger: "test", status: 200, durationMs: 1, at: "", detail: "development version" };
  expect(isDev(inv)).toBe(true);
  expect(isDev({ ...inv, detail: "" })).toBe(false);
  expect(prepend([{ ...inv, id: "2" }, inv], { ...inv, status: 500 }, 2).map((i) => [i.id, i.status])).toEqual([
    ["1", 500],
    ["2", 200],
  ]);
});

test("parseMessages", () => {
  expect(parseMessages("")).toEqual([]);
  expect(parseMessages('[{"a":1}, 2]')).toEqual([{ a: 1 }, 2]);
  expect(parseMessages('{"a":1}')).toEqual([{ a: 1 }]);
  expect(parseMessages("hello\n\nworld")).toEqual(["hello", "world"]);
});

test("ago", () => {
  const now = Date.parse("2026-01-01T00:10:00Z");
  expect(ago("2026-01-01T00:09:55Z", now)).toBe("5s ago");
  expect(ago("2026-01-01T00:05:00Z", now)).toBe("5m ago");
});

test("parseDiag", () => {
  expect(parseDiag("index.ts:3:5: Unexpected token")).toEqual({ path: "index.ts", line: 3, col: 5, text: "Unexpected token" });
  expect(parseDiag("lib/a.ts: cannot resolve ./b")).toEqual({ path: "lib/a.ts", line: undefined, col: undefined, text: "cannot resolve ./b" });
  expect(parseDiag("egress: blocked")).toEqual({ text: "egress: blocked" });
});

test("fileOf and fileBytes keep binary files exact", () => {
  expect(fileOf("a.ts", new TextEncoder().encode("hé"))).toEqual({ path: "a.ts", content: "hé" });
  const wasm = new Uint8Array([0, 0x61, 0x73, 0x6d, 1, 0, 0, 0]);
  const bin = fileOf("add.wasm", wasm);
  expect(bin).toEqual({ path: "add.wasm", content: "AGFzbQEAAAA=", encoding: "base64" });
  expect(fileBytes(bin)).toEqual(wasm);
  expect(fileOf("x.bin", new Uint8Array([0xff, 0xfe])).encoding).toBe("base64");
  expect(diffFiles([{ path: "a", content: "AA==" }], [{ path: "a", content: "AA==", encoding: "base64" }]).changed).toEqual(["a"]);
});

test(".kild/function.json round-trips triggers and limits and refuses what it cannot hold", () => {
  const spec = { entry: "index.ts", files: [{ path: "index.ts", content: "x" }], schedules: [{ cron: "@hourly" }], limits: { timeoutMs: 500 } };
  const text = settingsText(spec, "https://k/schema.json");
  expect(JSON.parse(text).$schema).toBe("https://k/schema.json");
  const edited = JSON.parse(text);
  edited.queues = [{ queue: "jobs" }];
  delete edited.limits;
  const out = applySettings(spec, JSON.stringify(edited));
  expect(out.queues).toEqual([{ queue: "jobs" }]);
  expect(out.limits).toBeUndefined();
  expect(out.files).toEqual(spec.files); // code untouched
  expect(() => applySettings(spec, "{ nope")).toThrow(/not valid JSON/);
  expect(() => applySettings(spec, '{"files": []}')).toThrow(/does not know/);
  expect(() => applySettings(spec, '{"schedules": {}}')).toThrow(/must be a list/);
  expect(applySettings(spec, '{"telemetry": {"sampleRatio": 0.5}}').telemetry).toEqual({ sampleRatio: 0.5 });
  expect(() => applySettings(spec, '{"telemetry": []}')).toThrow();
  expect(withSettings(spec).map((f) => f.path)).toEqual(["index.ts", SETTINGS]);
  expect(diffFiles(withSettings(spec), withSettings(out)).changed).toEqual([SETTINGS]);
});

// The owner's bug: two saves from one tab raced on baseVersion and the second "changed elsewhere (by vscode)".
test("serial: back-to-back saves from one tab each send the version before them", async () => {
  let server = 1; // a fake working copy: refuses a stale baseVersion like the API
  const put = async (base: number) => {
    await new Promise((r) => setTimeout(r, Math.random() * 5));
    if (base !== server) throw new Error(`409 workcopy_changed (base ${base}, now ${server})`);
    return ++server;
  };
  let mine = server;
  const save = () => put(mine).then((v) => (mine = v));
  const racing = await Promise.allSettled([save(), save(), save()]);
  expect(racing.some((r) => r.status === "rejected")).toBe(true); // what happened before

  server = mine = 1;
  const queue = serial();
  const ordered = await Promise.allSettled([1, 2, 3].map(() => queue(save)));
  expect(ordered.every((r) => r.status === "fulfilled")).toBe(true);
  expect(server).toBe(4);
});

test("serial: a failed job does not block the next", async () => {
  const queue = serial();
  await expect(queue(() => Promise.reject(new Error("no")))).rejects.toThrow("no");
  expect(await queue(async () => 7)).toBe(7);
});

test("tunnelHint", () => {
  expect(tunnelHint("http://10.0.0.5:7780")).toEqual({ command: "ssh -L 7780:localhost:7780 you@10.0.0.5", open: "http://localhost:7780" });
  expect(tunnelHint("http://kild.lan")).toEqual({ command: "ssh -L 8080:localhost:<Kild's port> you@kild.lan", open: "http://localhost:8080" });
  expect(tunnelHint("http://kild.lan:81").command).toBe("ssh -L 8080:localhost:81 you@kild.lan");
});

test("contextLabel", () => {
  expect(contextLabel({ path: "a.ts" })).toBe("a.ts");
  expect(contextLabel({ path: "a.ts", start: 4, end: 4 })).toBe("a.ts:4");
  expect(contextLabel({ path: "lib/a.ts", start: 4, end: 9 })).toBe("lib/a.ts:4-9");
});

test("agentPrompt: selections follow the request; several files are named", () => {
  expect(agentPrompt("  fix it ", [])).toBe("fix it");
  expect(agentPrompt("fix it", [{ path: "a.ts" }])).toBe("fix it"); // one file goes as the file field
  expect(agentPrompt("fix", [{ path: "a.ts", start: 2, end: 3, text: "x\ny" }])).toBe("fix\n\nThe lines I selected (a.ts:2-3):\nx\ny");
  expect(agentPrompt("fix", [{ path: "a.ts" }, { path: "b.ts" }])).toBe("fix\n\nThe files I mean: a.ts, b.ts.");
});

test("lineStats", () => {
  expect(lineStats("a\nb\nc", "a\nb\nc")).toEqual({ added: 0, removed: 0 });
  expect(lineStats("a\nb\nc", "a\nB\nc")).toEqual({ added: 1, removed: 1 });
  expect(lineStats("a\nc", "a\nb\nc")).toEqual({ added: 1, removed: 0 });
  expect(lineStats(undefined, "x\ny")).toEqual({ added: 2, removed: 0 }); // a new file
  expect(lineStats("x\ny\nz", undefined)).toEqual({ added: 0, removed: 3 }); // a deleted one
  expect(lineStats("", "")).toEqual({ added: 0, removed: 0 });
  expect(lineStats("}\n}\n", "}\nreturn\n}\n")).toEqual({ added: 1, removed: 0 }); // repeated lines are counted, not merged
});

test("remember: newest first, no duplicates, capped", () => {
  const c = (id: string) => ({ id, title: id, at: 0, items: [] });
  expect(remember([c("a"), c("b")], c("b"), 5).map((x) => x.id)).toEqual(["b", "a"]);
  expect(remember([c("a"), c("b")], c("c"), 2).map((x) => x.id)).toEqual(["c", "a"]);
  expect(remember([c("a")], c("c"), 0)).toEqual([]);
});
