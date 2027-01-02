// The terminal of a dev box, for who came through the main instance (D388): the
// server refuses it in the socket, the page asks for the password, and then the
// terminal opens by itself.
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { answer, question } from "@/peers/signin/again";
import type { SocketLike } from "@/shell-tab/protocol";
import { SandboxTerminal } from "./SandboxTerminal";

const sockets = vi.hoisted(() => [] as { onmessage: SocketLike["onmessage"]; close(): void; send(): void }[]);
vi.mock("@/shell-tab/api", () => ({ shellApi: { socket: async () => () => sockets[sockets.push({ onmessage: null, close: () => {}, send: () => {} }) - 1] } }));
vi.mock("@/shell-tab/terminal", () => ({ takeKeyboard() {}, openTerminal: async () => ({ cols: 80, rows: 24, write() {}, focus() {}, clear() {}, dispose() {}, selection: () => null }) }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

it("asks for the password when the server does, and opens then", async () => {
  const el = document.createElement("div");
  document.body.append(el);
  const root = createRoot(el);
  await act(async () => root.render(<SandboxTerminal id="sandbox_1" name="web main" />));
  const says = (m: object) => act(async () => sockets.at(-1)!.onmessage?.({ data: JSON.stringify(m) } as MessageEvent));
  const refused = { type: "error", errorCode: "confirm_password", title: "Enter your password for this instance first" };
  await says(refused);
  expect(question.get()).not.toBe(0);
  await act(async () => answer(false));
  expect(sockets).toHaveLength(1);
  expect(el.textContent).toContain("Enter your password for this instance first");
  await act(async () => [...el.querySelectorAll("button")].find((b) => b.textContent === "Try again")!.click());
  await says(refused);
  await act(async () => answer(true));
  expect(sockets).toHaveLength(3);
  await says({ type: "session", id: "sh_1", shell: "/bin/zsh", offset: 0 });
  expect(el.textContent).not.toContain("password");
  expect(question.get()).toBe(0);
  act(() => root.unmount());
  el.remove();
});
