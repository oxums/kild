import { describe, expect, it } from "vitest";
import { mockIac } from "@/mock/iac";
import { draftLine } from "@/screens/DraftPresence";
import { parts } from "./ExportCodeDialog";
import { toolName } from "./ManagedNote";

describe("the export's text", () => {
  it("keeps every character and joins lines of a kind", () => {
    const text = "# a\n# b\nx = 1 # c\n\n  # d\ny";
    const got = parts(text);
    expect(got.map((p) => p.text).join("")).toBe(text);
    expect(got.map((p) => p.comment)).toEqual([true, false, true, false]);
  });
  it("is empty for nothing", () => expect(parts("").map((p) => p.text).join("")).toBe(""));
});

describe("what manages a resource", () => {
  it("is named as people write it", () => expect(["terraform", "pulumi", "acme"].map(toolName)).toEqual(["Terraform", "Pulumi", "acme"]));
  it("is not taken for a person who edits", () => {
    const author = { id: "usr_1", name: "Ann Lee", initials: "AL", color: "#fff" };
    expect(["usr_1", "iac:usr_1"].map((authorId) => draftLine({ authorId, author, count: 2 }))).toEqual(["Ann has 2 staged changes", "Ann's Terraform has 2 staged changes"]);
  });
  it("can be forgotten once", async () => {
    const api = mockIac();
    const id = (await api.managed("env_prod"))[0]!.id;
    await api.forget("env_prod", id);
    expect((await api.managed("env_prod")).some((m) => m.id === id)).toBe(false);
    await expect(api.forget("env_prod", id)).rejects.toMatchObject({ code: "not_found" });
    expect(await api.managed("env_sq")).toEqual([]);
  });
});
