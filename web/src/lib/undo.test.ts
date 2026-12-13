import { beforeEach, describe, expect, it, vi } from "vitest";
import { canRedo, canUndo, forgetUndo, peekUndo, pushUndo, redo, resetUndo, undo, type UndoEntry } from "./undo";

const entry = (label: string, over: Partial<UndoEntry> = {}): UndoEntry => ({ label, undo: vi.fn(), redo: vi.fn(), ...over });

describe("undo stack", () => {
  beforeEach(resetUndo);

  it("undoes newest first and redoes it", async () => {
    const a = entry("a");
    const b = entry("b");
    pushUndo(a);
    pushUndo(b);
    expect(await undo()).toBe(b);
    expect(b.undo).toHaveBeenCalledOnce();
    expect(peekUndo()).toBe(a);
    expect(await redo()).toBe(b);
    expect(b.redo).toHaveBeenCalledOnce();
    expect(peekUndo()).toBe(b);
  });

  it("drops the redo stack on a new action", async () => {
    pushUndo(entry("a"));
    await undo();
    expect(canRedo()).toBe(true);
    pushUndo(entry("b"));
    expect(canRedo()).toBe(false);
  });

  it("does not offer redo for entries without one", async () => {
    pushUndo(entry("a", { redo: undefined }));
    await undo();
    expect(canRedo()).toBe(false);
  });

  it("keeps a failed undo undoable", async () => {
    const a = entry("a", { undo: () => Promise.reject(new Error("nope")) });
    pushUndo(a);
    await expect(undo()).rejects.toThrow("nope");
    expect(peekUndo()).toBe(a);
    expect(canRedo()).toBe(false);
  });

  it("forgets entries and calls onUse", async () => {
    const onUse = vi.fn();
    const a = entry("a", { onUse });
    pushUndo(a);
    forgetUndo(a);
    expect(canUndo()).toBe(false);
    pushUndo(a);
    await undo();
    expect(onUse).toHaveBeenCalledOnce();
    expect(await undo()).toBeUndefined();
  });
});
