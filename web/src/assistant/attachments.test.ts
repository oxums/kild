import { describe, expect, it } from "vitest";
import { blockedReason, filesOf, fitWithin, formatSize, kindOf, sendBlock, type Draft } from "./attachments";
import { itemsOf } from "./logic";

const draft = (p: Partial<Draft>): Draft => ({ key: "k", name: "a.png", size: 1, kind: "image", status: "ready", progress: 1, ...p });

describe("attachments", () => {
  it("guesses kinds from names", () => {
    expect(["shot.PNG", "r.pdf", "notes.md", "Dockerfile", "doc.docx"].map(kindOf)).toEqual(["image", "pdf", "text", "text", "text"]);
  });

  it("writes sizes short", () => {
    expect([812, 3482, 12 * 1024 * 1024, 1.5 * 1024 ** 3].map(formatSize)).toEqual(["812 B", "3.4 KB", "12 MB", "1.5 GB"]);
  });

  it("says when the model can't read a file, and what to do", () => {
    expect(blockedReason("image", ["text", "image"], "m")).toBe("");
    expect(blockedReason("image", [], "m")).toBe(""); // unknown: let the provider decide
    expect(blockedReason("text", ["text"], "m")).toBe("");
    expect(blockedReason("pdf", ["text", "image"], "gpt-x")).toMatch(/^gpt-x doesn't read PDFs\. Pick a model/);
  });

  it("holds the message while files upload or can't go", () => {
    expect(sendBlock([draft({})], ["text", "image"], "m")).toBe("");
    expect(sendBlock([draft({ status: "uploading" })], [], "m")).toMatch(/uploading/);
    expect(sendBlock([draft({ status: "error", error: "x" })], [], "m")).toMatch(/couldn't be attached/);
    expect(sendBlock([draft({})], ["text"], "m")).toMatch(/can't read/);
  });

  it("names pasted images", () => {
    const [f] = filesOf([new File(["x"], "", { type: "image/jpeg" })]);
    expect(f?.name).toMatch(/^pasted-\d{6}\.jpg$/);
  });

  it("scales images to fit, never up", () => {
    expect(fitWithin(4000, 3000, 2048)).toEqual({ w: 2048, h: 1536 });
    expect(fitWithin(800, 600, 2048)).toEqual({ w: 800, h: 600 });
  });

  it("keeps a sent message's files in the panel's items", () => {
    const at = "2026-12-18T00:00:00Z";
    const att = { id: "att_1", name: "a.png", kind: "image" as const, mediaType: "image/png", size: 3, createdAt: at };
    const items = itemsOf({ id: "c", title: "t", createdAt: at, updatedAt: at, items: [{ role: "user", text: "", attachments: [att] }] });
    expect(items[0]?.attachments).toEqual([att]);
  });
});
