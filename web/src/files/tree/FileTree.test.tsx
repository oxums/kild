import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterAll, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { oldData } from "@/app/old-data";
import { FileTree, type TreeHandle, type TreeItem } from "./FileTree";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const item = (path: string): TreeItem<number> => ({ path, name: path.replace(/\/$/, "").split("/").pop()!, isDir: path.endsWith("/"), data: path.length });
const tick = () => act(() => new Promise((r) => setTimeout(r, 20)));
/** Ticks until `ok` holds (React.lazy, the loader and the tree all settle asynchronously). */
async function until(ok: () => boolean, ms = 4000) {
  for (const end = Date.now() + ms; !ok() && Date.now() < end; ) await tick();
  expect(ok()).toBe(true);
}
// The tree code loads lazily (its own chunk): wait for it once.
const ready = import("./TreeView");
// The tree renders with preact, whose hooks keep a 35 ms timer that needs cancelAnimationFrame: let it fire before jsdom goes.
afterAll(() => new Promise((r) => setTimeout(r, 50)));

describe("FileTree (mounted in jsdom)", { timeout: 20_000 }, () => {
  it("loads the root, re-projects on view change and reloads folders", async () => {
    const tree: Record<string, string[]> = { "": ["b.txt", "src/", ".env"], "src/": ["src/x.ts"] };
    const load = vi.fn(async (dir: string) => (tree[dir] ?? []).map(item));
    const seen: string[][] = [];
    const handle: { current: TreeHandle | null } = { current: null };
    const el = document.createElement("div");
    document.body.append(el);
    await ready;
    const root = createRoot(el);
    const render = (hidden: boolean) =>
      root.render(<FileTree<number> load={load} view={hidden} include={(i) => hidden || !i.name.startsWith(".")} handleRef={handle} onVisibleChange={(v) => seen.push(v.map((i) => i.path))} style={{ height: 300 }} />);
    await act(async () => render(false));
    await until(() => seen.length > 0);
    expect(load).toHaveBeenCalledWith("", expect.any(AbortSignal));
    expect(seen.at(-1)).toEqual(["src/", "b.txt"]);
    await act(async () => render(true));
    expect(seen.at(-1)).toEqual(["src/", ".env", "b.txt"]);
    tree[""] = ["src/", "c.txt"];
    await act(async () => void (await handle.current!.reload()));
    expect(seen.at(-1)).toEqual(["src/", "c.txt"]);
    act(() => root.unmount());
  });

  it("shows the caller's error view when the root fails, and retries", async () => {
    let fail = true;
    const load = vi.fn(async () => {
      if (fail) throw new Error("nope");
      return [item("a.txt")];
    });
    let retry = () => {};
    const el = document.createElement("div");
    await ready;
    const root = createRoot(el);
    await act(async () =>
      root.render(
        <FileTree<number>
          load={load}
          renderError={(e, r) => {
            retry = r;
            return <span>{(e as Error).message}</span>;
          }}
        />,
      ),
    );
    await until(() => !!el.textContent?.includes("nope"));
    fail = false;
    await act(async () => retry());
    await until(() => load.mock.calls.length === 2 && !el.textContent?.includes("nope"));
    expect(el.textContent).not.toContain("nope");
    act(() => root.unmount());
  });

  it("keeps the files when they cannot be read again, and not without the right to see them", async () => {
    let answer = async () => [item("a.txt")];
    const seen: string[][] = [];
    const handle: { current: TreeHandle | null } = { current: null };
    const el = document.createElement("div");
    await ready;
    const root = createRoot(el);
    await act(async () => root.render(<FileTree<number> load={() => answer()} handleRef={handle} onVisibleChange={(v) => seen.push(v.map((i) => i.path))} renderError={(e) => <span>{(e as Error).message}</span>} />));
    await until(() => seen.length > 0);
    answer = () => Promise.reject(new ApiError(503, "busy"));
    await act(async () => void (await handle.current!.reload()));
    expect(el.textContent).not.toContain("busy");
    expect(oldData.get()?.error).toMatchObject({ status: 503 });
    answer = async () => [item("b.txt")];
    await act(async () => void (await oldData.retry()));
    expect(seen.at(-1)).toEqual(["b.txt"]);
    expect(oldData.get()).toBeNull();

    answer = () => Promise.reject(new ApiError(503, "busy"));
    await act(async () => void (await handle.current!.reload()));
    answer = () => Promise.reject(new ApiError(403, "not yours"));
    await act(async () => void (await handle.current!.reload()));
    expect(el.textContent).toContain("not yours");
    expect(oldData.get()).toBeNull();
    act(() => root.unmount());
  });

  it("takes the files of one folder away with the right to see them, and leaves the rest", async () => {
    let denied = false;
    const load = vi.fn(async (dir: string) => {
      if (dir && denied) throw new ApiError(403, "not yours");
      return [item(dir ? "src/x.ts" : "src/"), ...(dir ? [] : [item("a.txt")])];
    });
    const seen: string[][] = [];
    const handle: { current: TreeHandle | null } = { current: null };
    const el = document.createElement("div");
    await ready;
    const root = createRoot(el);
    await act(async () => root.render(<FileTree<number> load={load} handleRef={handle} onVisibleChange={(v) => seen.push(v.map((i) => i.path))} />));
    await until(() => seen.length > 0);
    await act(async () => void (await handle.current!.reload("src/")));
    expect(seen.at(-1)).toContain("src/x.ts");
    denied = true;
    await act(async () => void (await handle.current!.reload()));
    expect(seen.at(-1)).toEqual(["src/", "a.txt"]);
    act(() => root.unmount());
  });
});
