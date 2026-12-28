// The accounts that people made themselves on their way in through the main
// instance (D388): nobody checked their addresses, an admin does.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import type { UserFilter } from "@/app/router";
import { ConfirmHost } from "@/ui/confirm";
import { setTeamApi, type TeamApi, type TeamUser } from "./api";
import { addressChecked } from "./ops";
import { UsersTab } from "./UsersTab";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const user = (id: string, p: Partial<TeamUser> = {}): TeamUser => ({ id, name: id, email: `${id}@example.com`, role: "user", disabled: false, hasPassword: true, createdAt: "2026-12-01T00:00:00Z", ...p });
let el: HTMLDivElement;
let root: Root;
let users: TeamUser[];
const updateUser = vi.fn<TeamApi["updateUser"]>();
const onShow = vi.fn<(f: UserFilter | undefined) => void>();
const text = () => document.body.textContent ?? "";
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (show?: UserFilter) => {
  act(() => root.unmount());
  queryClient.clear();
  root = createRoot(el);
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <UsersTab show={show} onShow={onShow} />
        <ConfirmHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  users = [user("ada", { role: "owner" }), user("eve", { addressUnchecked: true })];
  updateUser.mockReset().mockImplementation(async (id) => (users = users.map((u) => (u.id === id ? { ...u, addressUnchecked: undefined } : u))).find((u) => u.id === id)!);
  setApi({ session: async () => ({ user: { id: "ada", role: "owner" } }), settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setTeamApi({ users: async () => users, updateUser, leftovers: async () => [], ssoOptions: async () => ({ providers: [], ssoOnly: false }) } as unknown as TeamApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setTeamApi(null);
  vi.unstubAllGlobals();
});

it("the filter for them is there only while there are any", async () => {
  await draw();
  expect(text()).toContain("Unchecked 1");
  expect(text()).toContain("Address not checked");
  users = [users[0]!];
  await draw();
  expect(text()).not.toContain("Unchecked");
  await draw("unchecked"); // a link to them, after the last one was checked
  expect(text()).toContain("Unchecked 0");
  expect(text()).toContain("No account waits for a check.");
});

it("an admin says that it was them, after a question that says what is at stake", async () => {
  await draw("unchecked");
  expect(text()).not.toContain("ada@example.com");
  await act(async () => void addressChecked(users[1]!));
  await settle();
  expect(text()).toContain("Did eve@example.com make this account?");
  expect(text()).toContain("If somebody else made it, delete it: they know its password.");
  expect(updateUser).not.toHaveBeenCalled();
  await act(async () => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Yes, they did")!.click());
  await settle();
  expect(updateUser).toHaveBeenCalledWith("eve", { addressChecked: true });
  expect(text()).toContain("No account waits for a check.");
});
