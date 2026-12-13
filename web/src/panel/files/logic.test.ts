import { describe, expect, it } from "vitest";
import type { FileView } from "@/api/types";
import {
  cannotShare,
  cannotUnshare,
  cleanFilePath,
  cleanMode,
  decodeBytes,
  detachPlan,
  filePathError,
  keepInput,
  modeError,
  replaceInput,
  sharedNameError,
  sharedNameFor,
  sharedTip,
  sharePlan,
  undoDetachPlan,
  unmountedShared,
  unsharePlan,
} from "./logic";

const f = (id: string, over: Partial<FileView> = {}): FileView => ({ id, path: `/config/${id}.conf`, name: `${id}.conf`, source: "text", template: true, sealed: false, binary: false, mode: "0444", sizeBytes: 4, ...over });
const ctx = { taken: ["/etc/app.conf"], volumes: ["/data"], service: "web" };

describe("file path rules (as core/api prepareFiles)", () => {
  it("accepts absolute paths and cleans them", () => {
    expect(filePathError("/etc/nginx/nginx.conf", ctx)).toBeUndefined();
    expect(cleanFilePath(" /etc//nginx/./nginx.conf ")).toBe("/etc/nginx/nginx.conf");
  });
  it("explains each refusal", () => {
    expect(filePathError("", ctx)).toMatch(/Give the file a path/);
    expect(filePathError("etc/x", ctx)).toMatch(/Start the path with \//);
    expect(filePathError("/etc/../x", ctx)).toMatch(/“\.\.”/);
    expect(filePathError("/etc/nginx/", ctx)).toBe("Give the file's name too, e.g. /etc/nginx/nginx.conf");
    expect(filePathError("/", ctx)).toMatch(/name too/); // the server checks the trailing slash first, too
    expect(filePathError("/proc/self/x", ctx)).toMatch(/belongs to the runtime/);
    expect(filePathError("/dev", ctx)).toMatch(/belongs to the runtime/);
    expect(filePathError("/devices.conf", ctx)).toBeUndefined();
    expect(filePathError("/etc//app.conf", ctx)).toBe("web already mounts a file at /etc/app.conf");
    expect(filePathError("/data/seed.sql", ctx)).toMatch(/inside the volume mounted at \/data/);
    expect(filePathError("/database.yml", ctx)).toBeUndefined();
  });
});

describe("shared file names", () => {
  it("validates and derives unused names", () => {
    expect(sharedNameError("nginx.conf", [])).toBeUndefined();
    expect(sharedNameError(".hidden", [])).toMatch(/letters, digits/);
    expect(sharedNameError("a b", [])).toMatch(/letters, digits/);
    expect(sharedNameError("x", ["x"])).toMatch(/exists already/);
    expect(sharedNameFor("nginx.conf", ["nginx.conf", "nginx-2.conf"])).toBe("nginx-3.conf");
    expect(sharedNameFor(".env file", [])).toBe("env-file");
  });
});

describe("modes", () => {
  it("takes octal permission bits", () => {
    expect(modeError("0444")).toBeUndefined();
    expect(modeError("640")).toBeUndefined();
    expect(modeError("0999")).toMatch(/Octal/);
    expect(modeError("rw-r--r--")).toMatch(/Octal/);
    expect(cleanMode("640")).toBe("0640");
  });
});

describe("sending a file list back", () => {
  it("keeps existing files by id and source, never resending content", () => {
    expect(keepInput(f("a"))).toEqual({ id: "a", path: "/config/a.conf", mode: "0444", sealed: false, template: true });
    expect(keepInput(f("b", { source: "variable", variable: "CFG" }))).toEqual({ id: "b", path: "/config/b.conf", mode: "0444", variable: "CFG" });
    expect(keepInput(f("c", { source: "shared", shared: "ca.pem" }))).toEqual({ id: "c", path: "/config/c.conf", mode: "0444", shared: "ca.pem" });
    expect(keepInput(f("d", { source: "upload", binary: true, sealed: true }))).toEqual({ id: "d", path: "/config/d.conf", mode: "0444", sealed: true });
    expect(replaceInput([f("a"), f("b")], "a", null).map((x) => x.id)).toEqual(["b"]);
  });
});

describe("detach keeps the content as a shared file", () => {
  it("stages the shared file first, then the list without the file; undo reverses both", () => {
    const files = [f("a"), f("nginx", { template: false }), f("c")];
    const plan = detachPlan(files, files[1]!, { content: "listen 80;", encoding: "", size: 10 }, ["nginx.conf"]);
    expect(plan.name).toBe("nginx-2.conf");
    expect(plan.shared).toEqual({ "nginx-2.conf": { content: "listen 80;", encoding: "", sealed: false, template: false } });
    expect(plan.files.map((x) => x.id)).toEqual(["a", "c"]);

    const after = [files[0]!, files[2]!];
    const back = undoDetachPlan(after, 1, files[1]!, { content: "listen 80;", encoding: "", size: 10 }, plan.name);
    expect(back.files.map((x) => x.id ?? x.path)).toEqual(["a", "/config/nginx.conf", "c"]);
    expect(back.files[1]).toMatchObject({ content: "listen 80;", template: false });
    expect(back.shared).toEqual({ "nginx-2.conf": null });
  });
  it("keeps a secret sealed and bytes as base64", () => {
    const key = f("key", { sealed: true, binary: true, source: "upload" });
    const plan = detachPlan([key], key, { content: "AAEC", encoding: "base64", size: 3 }, []);
    expect(plan.shared["key.conf"]).toEqual({ content: "AAEC", encoding: "base64", sealed: true });
  });
});

describe("uploads", () => {
  it("keeps UTF-8 text as text and anything else as base64", () => {
    expect(decodeBytes(new TextEncoder().encode("héllo"))).toEqual({ content: "héllo", encoding: "", size: 6 });
    expect(decodeBytes(new Uint8Array([0, 1, 2]))).toEqual({ content: "AAEC", encoding: "base64", size: 3 });
    expect(decodeBytes(new Uint8Array([0xff, 0xfe]))).toMatchObject({ encoding: "base64" });
  });
});

describe("make shared / unshare (one row for own and shared files)", () => {
  it("shares text and uploads, never a variable or a secret", () => {
    expect(cannotShare(f("a"))).toBe(false);
    expect(cannotShare(f("b", { source: "upload", binary: true }))).toBe(false);
    expect(cannotShare(f("c", { source: "variable", variable: "CFG" }))).toMatch(/variable CFG/);
    expect(cannotShare(f("d", { sealed: true }))).toMatch(/Secret/);
  });
  it("stages a shared file under a free name, then mounts it in place", () => {
    const nginx = f("nginx", { template: false });
    const plan = sharePlan(nginx, { content: "listen 80;", encoding: "", size: 10 }, ["nginx.conf"]);
    expect(plan.name).toBe("nginx-2.conf");
    expect(plan.shared).toEqual({ "nginx-2.conf": { content: "listen 80;", encoding: "", sealed: false, template: false } });
    expect(plan.mount).toEqual({ shared: "nginx-2.conf" });
    expect(sharePlan(f("k", { source: "upload" }), { content: "AAEC", encoding: "base64", size: 3 }, []).shared["k.conf"]).toEqual({ content: "AAEC", encoding: "base64", sealed: false });
  });
  it("unshares into an own copy, refusing secrets and missing shared files", () => {
    expect(cannotUnshare(undefined)).toMatch(/gone/);
    expect(cannotUnshare({ sealed: true })).toMatch(/Secret/);
    expect(cannotUnshare({ sealed: false })).toBe(false);
    expect(unsharePlan({ template: true }, { content: "x", encoding: "", size: 1 })).toEqual({ content: "x", encoding: "", sealed: false, template: true });
    expect(unsharePlan({ template: true }, { content: "AA==", encoding: "base64", size: 1 })).toEqual({ content: "AA==", encoding: "base64", sealed: false });
  });
  it("offers only the shared files not mounted here, and names the other services", () => {
    const shared = [{ name: "ca.pem" }, { name: "nginx.conf" }];
    expect(unmountedShared(shared, [f("a"), f("b", { source: "shared", shared: "ca.pem" })])).toEqual([{ name: "nginx.conf" }]);
    expect(sharedTip("ca.pem", ["api", "worker"])).toBe("Shared file ca.pem · also mounted by api, worker");
    expect(sharedTip("ca.pem", [])).toBe("Shared file ca.pem · only mounted here");
  });
});
