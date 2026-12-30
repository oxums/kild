import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { confirm } from "@/ui/confirm";
import { setTemplateHubApi, type TemplateHubApi } from "../api";
import { addedText, addFiles, idOfFile, readTemplate } from "./files";
import type { PrivateTemplate, SavePrivateInput } from "./types";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn() }));
const ask = vi.mocked(confirm);
const ws = { id: "w1", name: "Acme", canEdit: true, maxBytes: 100 };
const file = (name: string, ...parts: BlobPart[]) => new File(parts, name);
const saves: SavePrivateInput[] = [];

beforeEach(() => {
  saves.length = 0;
  ask.mockReset();
  const there = new Map<string, string>([["shop", "Shop"]]);
  setTemplateHubApi({
    privateList: async () => ({ templates: [...there.keys()].map((id) => ({ id })), max: 9 }),
    privateSave: async (_: string, i: SavePrivateInput) => {
      saves.push(i);
      if (i.source.startsWith("bad")) throw new ApiError(422, "That template doesn't load", "it has no services", "template_invalid");
      const id = i.slug ?? i.source.trim();
      if (there.has(id) && i.onTaken === "refuse") throw new ApiError(409, `“${there.get(id)}” is there already`, "…", "template_exists");
      there.set(id, id);
      return { id, title: id, workspaceId: "w1", category: "", services: [] } as PrivateTemplate;
    },
  } as unknown as TemplateHubApi);
});
afterEach(() => setTemplateHubApi(null));

it("says what is wrong with a file before it is sent", async () => {
  const why = async (f: File) => ((await readTemplate(f, 100)) as { problem?: string }).problem;
  expect(await why(file("a.yaml", "x".repeat(101)))).toContain("templates.private.max_bytes");
  expect(await why(file("a.yaml", " \n"))).toContain("empty");
  expect(await why(file("a.yaml", new Uint8Array([0xff, 0xfe, 0x73, 0])))).toContain("UTF-8");
  expect(await why(file("a.png", "a\0b"))).toContain("isn't a text file");
  expect(await why(file("template.toml", "[config]"))).toContain("docker-compose.yml");
  const gone = file("folder", "x");
  gone.arrayBuffer = () => Promise.reject(new DOMException("gone", "NotFoundError"));
  expect(await why(gone)).toContain("folder");
});

it("reads UTF-8 with a byte order mark", async () => {
  expect(await readTemplate(file("a.yaml", new Uint8Array([0xef, 0xbb, 0xbf, 0x61])), 100)).toEqual({ text: "a" });
});

it("knows a downloaded file by its name", () => {
  const ids = new Set(["storefront-2"]);
  expect(idOfFile("storefront-2.yaml", ids)).toBe("storefront-2");
  expect(idOfFile("storefront-2 (1).yml", ids)).toBe("storefront-2");
  expect(idOfFile("docker-compose.yml", ids)).toBeUndefined();
});

it("gives each file its own result, and one that fails stops no other", async () => {
  const r = await addFiles([file("bad.yaml", "bad"), file("ok.yaml", "ok")], ws);
  expect(r[0]).toEqual({ name: "bad.yaml", problem: "That template doesn't load: it has no services" });
  expect(r[1]).toMatchObject({ name: "ok.yaml", replaced: false });
  expect(ask).not.toHaveBeenCalled();
});

it("replaces only after a yes", async () => {
  ask.mockResolvedValueOnce(false).mockResolvedValueOnce(true);
  const [no] = await addFiles([file("shop.yaml", "x")], ws);
  expect(no).toMatchObject({ kept: true });
  expect(saves.map((s) => s.onTaken)).toEqual(["refuse"]);
  const [yes] = await addFiles([file("shop.yaml", "x")], ws);
  expect(yes).toMatchObject({ replaced: true });
  expect(saves.at(-1)).toMatchObject({ slug: "shop", onTaken: "replace" });
  expect(ask.mock.calls[0]![0]).toMatchObject({ title: "“Shop” is there already. Replace it?", danger: true });
  expect(ask.mock.calls[0]![0].body).toContain("the template shop ");
});

it("adds nothing when it can't tell what is there", async () => {
  setTemplateHubApi({ privateList: () => Promise.reject(new ApiError(0, "Can't reach the Kild server")) } as unknown as TemplateHubApi);
  expect(await addFiles([file("a.yaml", "x")], ws)).toEqual([{ name: "a.yaml", problem: "Can't reach the Kild server" }]);
  expect(saves).toEqual([]);
});

it("asks about the second of two files with one id", async () => {
  ask.mockResolvedValue(true);
  const r = await addFiles([file("a.yaml", "one"), file("b.yaml", "one")], ws);
  expect(r).toMatchObject([{ replaced: false }, { replaced: true }]);
  expect(addedText(r)).toBe("Added 1, replaced 1");
  expect(addedText(r.slice(0, 1))).toBe("Added “one”");
  expect(addedText([{ name: "x", problem: "y" }])).toBe("");
});
