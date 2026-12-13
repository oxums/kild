import { describe, expect, it } from "vitest";
import type { JsonSchema, StagedChange } from "@/api/types";
import { changeDocs, fieldDoc, lineDiff, MASK, rawValue, resourceDoc, type DocOptions } from "./diff";

const o: DocOptions = { reveal: false, human: true };

const schema: JsonSchema = {
  type: "object",
  "x-ui": { groups: { Resources: { order: 2 }, Health: { order: 1 } } },
  properties: {
    replicas: { type: "integer", "x-ui": { group: "Resources", order: 2 } },
    memoryLimit: { type: "integer", "x-ui": { group: "Resources", order: 1, widget: "bytes" } },
    healthcheckPath: { type: "string", "x-ui": { group: "Health" } },
    startCommand: { type: "string" },
    timeout: { type: "integer", "x-ui": { widget: "duration" } },
    cpu: { type: "number", "x-ui": { unit: "cores" } },
    token: { type: "string", "x-secret": true },
    limits: { type: "object", properties: { b: { type: "integer", "x-ui": { order: 1 } }, a: { type: "integer", "x-ui": { order: 2 } } } },
  },
};

const minio = {
  name: "minio",
  kind: "service" as const,
  source: { image: "minio/minio:latest" },
  internalHost: "minio.internal",
  configSchema: schema,
  config: { replicas: 1, memoryLimit: 1073741824, healthcheckPath: "/health", startCommand: "", simulateCrash: false },
};

const change = (c: Partial<StagedChange>): StagedChange => ({ id: "x", resourceId: "r", resourceName: "minio", op: "update", path: "", summary: "", ...c });

describe("resourceDoc", () => {
  it("puts one field per line, identity first, config in schema group/order with group comments", () => {
    expect(resourceDoc(minio, o)).toBe(
      [
        "name: minio",
        "kind: service",
        "image: minio/minio:latest",
        "hostname: minio.internal",
        "config:",
        "  startCommand: \"\"",
        "  # Health",
        "  healthcheckPath: /health",
        "  # Resources",
        "  memoryLimit: 1gb",
        "  replicas: 1",
        "  simulateCrash: false",
      ].join("\n"),
    );
  });

  it("keeps raw numbers when human units are off", () => {
    expect(resourceDoc(minio, { ...o, human: false })).toContain("memoryLimit: 1073741824");
  });

  it("masks variables unless revealed, sealed ones always", () => {
    const r = { name: "a", variables: { B: "2", A: { value: "1", sealed: false }, S: { sealed: true } } };
    expect(resourceDoc(r, o)).toBe(`name: a\nvariables:\n  A: ${MASK}\n  B: ${MASK}\n  S: ${MASK}`);
    expect(resourceDoc(r, { ...o, reveal: true })).toBe(`name: a\nvariables:\n  A: "1"\n  B: "2"\n  S: ${MASK}`);
  });

  it("names references", () => {
    expect(resourceDoc({ name: "a", references: ["r1", "r2"] }, { ...o, nameOf: (id) => (id === "r1" ? "db" : undefined) })).toBe("name: a\nreferences:\n  - db\n  - r2");
  });
});

describe("fieldDoc", () => {
  it("formats units from the schema", () => {
    expect(fieldDoc("config.timeout", 90_000, schema, o)).toBe("timeout: 1m30s");
    expect(fieldDoc("config.cpu", 0.5, schema, o)).toBe("cpu: 0.5 cores");
    expect(fieldDoc("config.memoryLimit", 512 * 2 ** 20, schema, o)).toBe("memoryLimit: 512mb");
  });

  it("indents nested objects in schema order and lists", () => {
    expect(fieldDoc("config.limits", { a: 1, b: 2 }, schema, o)).toBe("limits:\n  b: 2\n  a: 1");
    expect(fieldDoc("source", { image: "x", repo: "y" }, undefined, o)).toBe("source:\n  image: x\n  repo: y");
    expect(fieldDoc("config.list", [{ a: 1, b: 2 }, "z"], schema, o)).toBe("list:\n  - a: 1\n    b: 2\n  - z");
  });

  it("quotes strings that would read back as something else, and blocks multi-line ones", () => {
    expect(fieldDoc("name", "true", undefined, o)).toBe('name: "true"');
    expect(fieldDoc("name", "a: b", undefined, o)).toBe('name: "a: b"');
    expect(fieldDoc("config.startCommand", "a\nb\n", schema, o)).toBe("startCommand: |\n  a\n  b");
  });

  it("masks x-secret config", () => {
    expect(fieldDoc("config.token", "abc", schema, o)).toBe(`token: ${MASK}`);
    expect(fieldDoc("config.token", "abc", schema, { ...o, reveal: true })).toBe("token: abc");
  });

  it("is empty for an unset side", () => {
    expect(fieldDoc("variables.X", undefined, undefined, o)).toBe("");
  });
});

describe("changeDocs", () => {
  it("create has no old file, delete no new one", () => {
    expect(changeDocs(change({ op: "create", after: minio }), undefined, o)).toEqual({ before: null, after: resourceDoc(minio, o) });
    expect(changeDocs(change({ op: "delete", before: minio }), undefined, o)).toEqual({ before: resourceDoc(minio, o), after: null });
  });

  it("update shows just the field", () => {
    expect(changeDocs(change({ path: "config.memoryLimit", before: 1073741824, after: 2147483648 }), schema, o)).toEqual({
      before: "memoryLimit: 1gb",
      after: "memoryLimit: 2gb",
    });
  });

  it("a hidden variable update still reads as a change", () => {
    const d = changeDocs(change({ path: "variables.LOG", before: "info", after: "debug" }), undefined, o);
    expect(d.before).not.toBe(d.after);
    expect(d.before).toContain(MASK);
    expect(changeDocs(change({ path: "variables.LOG", before: "info", after: "debug" }), undefined, { ...o, reveal: true })).toEqual({
      before: "LOG: info",
      after: "LOG: debug",
    });
    expect(changeDocs(change({ path: "variables.LOG", after: "debug" }), undefined, o)).toEqual({ before: "", after: `LOG: ${MASK}` });
  });
});

describe("rawValue", () => {
  it("copies strings as-is and the rest as JSON", () => {
    expect(rawValue(change({ after: "debug" }))).toBe("debug");
    expect(rawValue(change({ after: 2 }))).toBe("2");
    expect(rawValue(change({ op: "delete", before: { a: 1 } }))).toBe('{\n  "a": 1\n}');
    expect(rawValue(change({ after: { value: "kild:sealed:v1:abc", sealed: true } }))).toBe("");
    expect(fieldDoc("variables.S", { value: "kild:sealed:v1:abc", sealed: true }, undefined, { reveal: true, human: false })).not.toContain("kild:sealed");
  });
});

describe("lineDiff", () => {
  it("keeps shared ends as context", () => {
    expect(lineDiff("a\nb\nc", "a\nx\nc")).toEqual([
      { type: "context", text: "a" },
      { type: "removed", text: "b" },
      { type: "added", text: "x" },
      { type: "context", text: "c" },
    ]);
    expect(lineDiff(null, "a\nb").map((r) => r.type)).toEqual(["added", "added"]);
    expect(lineDiff("a", null).map((r) => r.type)).toEqual(["removed"]);
  });
});
