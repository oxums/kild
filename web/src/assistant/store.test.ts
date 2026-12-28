import { beforeEach, expect, it, vi } from "vitest";
import { answer, question } from "@/peers/signin/again";
import type { StreamLine } from "./api";

const calls = vi.hoisted(() => [] as { onLine(l: object): void; signal: AbortSignal; end(): void }[]);
vi.mock("./api", async (real) => ({
  ...(await real<object>()),
  assistantApi: { send: (_: unknown, onLine: (l: object) => void, signal: AbortSignal) => new Promise<void>((end) => calls.push({ onLine, signal, end })), get: vi.fn(async () => ({ id: "x", title: "stored", items: [] })) },
}));
import { getAssistant, loadConversation, newConversation, send, stop } from "./store";

const text = (t: string): StreamLine => ({ type: "text", text: t, at: "" });
beforeEach(() => void (calls.length = 0));

it("a new chat lets the answer go on, and opening the old chat shows it", async () => {
  void send("hi", {}, []);
  const focus = getAssistant().focus;
  calls[0]!.onLine({ type: "started", conversation: { id: "c1", title: "hi" } });
  calls[0]!.onLine(text("one "));
  newConversation();
  expect(calls[0]!.signal.aborted).toBe(false);
  expect(getAssistant()).toMatchObject({ items: [], streaming: false, conversationId: undefined, away: [{ id: "c1", title: "hi" }], focus: focus + 1 });
  calls[0]!.onLine(text("two"));
  expect(getAssistant().items).toEqual([]);

  await loadConversation("c1");
  expect(getAssistant()).toMatchObject({ streaming: true, away: [] });
  expect(getAssistant().items[1]?.text).toBe("one two");
  stop();
  expect(calls[0]!.signal.aborted).toBe(true);

  newConversation();
  void send("again", {}, []);
  calls[1]!.onLine({ type: "started", conversation: { id: "c2", title: "again" } });
  newConversation();
  calls[1]!.end();
  await vi.waitFor(() => expect(getAssistant().away).toEqual([]));
});

it("asks for the password when the server wanted it for a step", () => {
  newConversation();
  void send("run it", {}, []);
  const step = (result: string) => calls[0]!.onLine({ type: "tool_result", toolId: "t1", tool: "exec-sandbox", isError: true, result, at: "" });
  step("Failed with HTTP 403 (forbidden): Not allowed");
  expect(question.get()).toBe(0);
  step("Failed with HTTP 403 (confirm_password): Enter your password for this instance first");
  expect(question.get()).not.toBe(0);
  answer(false);
  stop();
});
