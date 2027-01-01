import { describe, expect, it } from "vitest";
import type { AccessDefaultScope, AccessPolicy, ProjectDflt } from "@/gen/api/types.gen";
import {
  changeEffect,
  PUBLIC,
  setAllow,
  setMethod
} from "./logic";

describe("policy edits", () => {
  const prot: AccessPolicy = { ...PUBLIC, protected: true };
  it("keeps an allow list when the method is switched on again", () => {
    const p = setAllow(setMethod(prot, "email", true), "email", ["@acme.com"]);
    expect(setMethod(p, "email", true).methods.email?.allow).toEqual(["@acme.com"]);
    expect(setAllow(p, "email", []).methods.email?.allow).toBeUndefined();
  });
});

describe("defaults", () => {
  const pw: AccessPolicy = { protected: true, methods: { password: true } };
  const scope = (kind: AccessDefaultScope["kind"], id: string, d: ProjectDflt | null = null, more: Partial<AccessDefaultScope> = {}): AccessDefaultScope => ({
    kind,
    id,
    name: id || "This instance",
    set: !!d,
    previewsOnly: !!d?.previewsOnly,
    default: d ?? undefined,
    canManage: true,
    ...more,
  });
  const on: ProjectDflt = { policy: pw, previewsOnly: false };
  const prev: ProjectDflt = { policy: pw, previewsOnly: true };
  const open: ProjectDflt = { policy: PUBLIC, previewsOnly: false };
  const inst = (d?: ProjectDflt | null) => scope("instance", "", d);
  const ws = (d?: ProjectDflt | null) => scope("workspace", "acme", d);

  it("asks before a change that opens or protects what is below, as the server does", () => {
    const effect = (i: ProjectDflt | null, before: ProjectDflt | null, after: ProjectDflt | null) => changeEffect(ws(before), after, [inst(i), ws(before)]);
    expect(effect(null, null, on)).toBe("protects");
    expect(effect(null, null, prev)).toBeNull();
    expect(effect(null, on, on)).toBeNull();
    expect(effect(null, on, prev)).toBe("opens"); // production
    expect(effect(null, on, null)).toBe("opens");
    expect(effect(null, prev, null)).toBe("opens"); // previews
    expect(effect(on, on, null)).toBeNull(); // the instance still protects it
    expect(effect(on, null, open)).toBe("opens"); // public under a protected instance
    expect(effect(on, open, null)).toBe("protects");
    // Set above by someone else, unseen: whatever it may change asks.
    const hidden = { ...inst(on), default: undefined, canManage: false };
    expect(changeEffect(ws(), open, [hidden, ws()])).toBe("opens");
    expect(changeEffect(ws(), on, [hidden, ws()])).toBe("protects");
    expect(changeEffect(inst(), on, [inst()])).toBe("protects");
  });
});
