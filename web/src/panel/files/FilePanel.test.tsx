// The file editor and its text, which comes on its own (D455): never an old
// text to edit and save over a newer one, and never an empty editor for a text
// that could not be loaded.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import type { FileView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { Editor } from "./FilePanel";
import { textDigest } from "./logic";

vi.mock("@/panel/vars/catalog", () => ({ useVarCatalog: () => ({ data: undefined }) }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as never;

let root: Root;
let stored = "one";
const load = vi.fn(async () => new Response(stored));
const file = (text: string): FileView => ({ id: "file_1", path: "/etc/a.conf", name: "a.conf", source: "text", template: false, sealed: false, binary: false, mode: "0444", sizeBytes: text.length, digest: textDigest(text) });
const save = vi.fn(async (_text: string, _sealed: boolean): Promise<string | undefined> => undefined);
const show = async (f: FileView) => {
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <Editor envId="env_1" ownerId="svc_1" file={f} replace={false} sealed={false} editorRef={() => {}} onSave={save} onCancel={() => {}} />
      </QueryClientProvider>,
    ),
  );
  await act(async () => void (await new Promise((r) => setTimeout(r, 5))));
};
const area = () => document.querySelector("textarea");
const button = (text: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.includes(text))!;
const type = (v: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(area(), v);
    area()!.dispatchEvent(new Event("input", { bubbles: true }));
  });

beforeEach(() => {
  queryClient.clear();
  queryClient.setDefaultOptions({ queries: { retry: false } });
  load.mockClear();
  save.mockClear();
  stored = "one";
  setApi({ fileContent: load } as unknown as KildApi);
  root = createRoot(document.body.appendChild(document.createElement("div")));
});
afterEach(async () => {
  await act(async () => root.unmount());
  document.body.replaceChildren();
});

it("shows the newer text when the file changed elsewhere", async () => {
  await show(file("one"));
  expect(area()!.value).toBe("one");
  stored = "two";
  await show(file("two"));
  expect(area()!.value).toBe("two");
});

it("keeps what is typed when the file changes elsewhere", async () => {
  await show(file("one"));
  await type("one and mine");
  stored = "two";
  await show(file("two"));
  expect(area()!.value).toBe("one and mine");
});

it("offers Try again, not an empty editor, when the text cannot be loaded", async () => {
  load.mockRejectedValueOnce(new ApiError(502, "Bad gateway"));
  await show(file("one"));
  expect(area()).toBeNull();
  expect(document.querySelector('[role="alert"]')!.textContent).toContain("Couldn't load the content");
  await act(async () => button("Try again").click());
  await show(file("one"));
  expect(area()!.value).toBe("one");
});

it("never shows the old text after a save", async () => {
  await show(file("one"));
  await type("mine");
  load.mockImplementationOnce(() => new Promise(() => {})); // the answer takes its time
  await act(async () => button("Save").click());
  expect(save).toHaveBeenCalledWith("mine", false);
  await show(file("mine"));
  expect(area()!.value).toBe("mine");
});

it("keeps a byte order mark", async () => {
  stored = "\uFEFFone";
  await show(file(stored));
  expect(area()!.value).toBe("\uFEFFone");
});
