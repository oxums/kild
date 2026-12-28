import { afterEach, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import type { PeerView } from "./api";
import { pk } from "./keys";
import { hrefThere, openThere } from "./open";

const card = (signIn?: PeerView["signIn"], url = "https://b.example") => ({ peer: { id: "peer_1", url }, signIn }) as PeerView;
afterEach(() => vi.unstubAllGlobals());

it("TestHrefThere: leads through the sign-in only where people use it", () => {
  const to = "https://b.example/environments/env_1?tab=logs";
  expect(hrefThere(to, [card("on")])).toBe("https://b.example/v1/peers/signin/start?to=%2Fenvironments%2Fenv_1%3Ftab%3Dlogs");
  expect(hrefThere("https://b.example", [card("on")])).toBe("https://b.example/v1/peers/signin/start?to=%2F");
  for (const s of [undefined, "offered", "left"] as const) expect(hrefThere(to, [card(s)])).toBe(to);
  // Another machine whose name only begins like that one's.
  expect(hrefThere("https://b.example.evil.example/x", [card("on")])).toBe("https://b.example.evil.example/x");
  expect(hrefThere(to)).toBe(to);
});

it("TestHrefThere: one that stopped using it since the page was drawn gets the plain address", () => {
  const open = vi.fn();
  vi.stubGlobal("open", open);
  queryClient.setQueryData(pk.list, { enabled: true, self: {}, items: [card("on")] });
  openThere("https://b.example/x");
  expect(open).toHaveBeenLastCalledWith("https://b.example/v1/peers/signin/start?to=%2Fx", "_blank", "noopener,noreferrer");
  queryClient.setQueryData(pk.list, { enabled: true, self: {}, items: [card("left")] });
  openThere("https://b.example/x");
  expect(open).toHaveBeenLastCalledWith("https://b.example/x", "_blank", "noopener,noreferrer");
});
