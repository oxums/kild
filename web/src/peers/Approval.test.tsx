// The approval page when another Kild asks: what this browser checks before it offers Approve.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { setTokensApi, type TokensApi } from "@/tokens/api";
import { CliAuthorizePage } from "@/tokens/CliAuthorizePage";
import type { DeviceRequest } from "@/tokens/types";
import { setRemoteApi, type RemoteApi } from "./api";

const CODE = "482915-073642";
vi.mock("@/app/router", () => ({ cliAuthorizeRoute: { useSearch: () => ({ code: CODE }), fullPath: "/cli/authorize" } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: () => null }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const HOME = "https://home.example";
const request = (d: Partial<DeviceRequest> = {}): DeviceRequest => ({
  userCode: CODE, state: "pending", clientName: "Kild", hostname: "Home", os: "linux", arch: "amd64", version: "1.5.0", address: "203.0.113.7", network: "different_network",
  scopes: ["instance:read", "project:read"], lifetimeSeconds: 7_776_000, maxLifetimeSeconds: 31_536_000, tokenName: "Instances page of home.example",
  createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 600_000).toISOString(), peerOrigin: HOME, peerAddress: location.origin, ...d,
});

let el: HTMLDivElement;
let root: Root;
const started = vi.fn<RemoteApi["started"]>();
const approve = vi.fn(async () => request({ state: "approved" }));
const deny = vi.fn(async () => request({ state: "denied" }));
const text = () => document.body.textContent ?? "";
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === name);
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (d: DeviceRequest) => {
  setTokensApi({ deviceRequest: async () => d, approveDevice: approve, denyDevice: deny } as unknown as TokensApi);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CliAuthorizePage /></QueryClientProvider>));
  await settle();
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} unobserve() {} });
  queryClient.clear();
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", role: "admin", email: "a@example.com" } } as never);
  vi.clearAllMocks();
  started.mockReset();
  setRemoteApi({ started } as unknown as RemoteApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setTokensApi(null);
  setRemoteApi(null);
  vi.unstubAllGlobals();
});

it("asks the Kild a sign-in names, and offers Approve once that one says it started it", async () => {
  let answer: (yes: boolean) => void = () => {};
  started.mockReturnValue(new Promise((r) => (answer = r)));
  await draw(request());
  expect(started).toHaveBeenCalledWith(HOME, CODE);
  expect(button("Approve")?.disabled).toBe(true);
  answer(true);
  await settle();
  expect(button("Approve")?.disabled).toBe(false);
  await act(async () => button("Approve")!.click());
  expect(approve).toHaveBeenCalledWith(CODE, expect.objectContaining({ scopes: ["instance:read", "project:read"] }));
});

it("offers only Deny when that Kild did not start it", async () => {
  started.mockResolvedValue(false);
  await draw(request());
  expect(text()).toContain("That Kild did not start this");
  expect(button("Approve")).toBeUndefined();
  await act(async () => button("Deny")!.click());
  await settle();
  expect(deny).toHaveBeenCalledWith(CODE);
  expect(text()).toContain("Denied");
});

it("offers only Deny when it was started for another address, whatever that Kild says", async () => {
  started.mockResolvedValue(true);
  await draw(request({ peerAddress: "https://taken-over.example" }));
  expect(text()).toContain("This sign-in is for another address");
  expect(text()).toContain("https://taken-over.example");
  expect(button("Approve")).toBeUndefined();
  expect(started).not.toHaveBeenCalled();
});

it("leaves the comparison to the person when this browser cannot ask", async () => {
  started.mockRejectedValue(new ApiError(0, "This browser gets no answer from it"));
  await draw(request());
  expect(text()).toContain("shows this code");
  expect(button("Approve")?.disabled).toBe(false);
});

it("asks nobody about a CLI's sign-in", async () => {
  await draw(request({ peerOrigin: undefined, peerAddress: undefined, scopes: [] }));
  expect(started).not.toHaveBeenCalled();
  expect(button("Approve")?.disabled).toBe(false);
});
