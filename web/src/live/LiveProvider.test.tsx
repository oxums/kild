import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import type { LiveClient } from "./client";
import { LiveProvider } from "./LiveProvider";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// A changed password renews the session of this browser (D435), and the socket that was opened with the old one ends.
it("a socket whose session is over signs nobody out who has a new one", async () => {
  let expired = () => {};
  const off = () => {};
  const only: Record<PropertyKey, unknown> = { onAuthExpired: (f: () => void) => ((expired = f), off), connected: true };
  const client = new Proxy(only, { get: (t, k) => t[k] ?? (() => off) }) as unknown as LiveClient;
  let answer: () => Promise<unknown> = async () => ({ user: { id: "u1" }, renewed: true });
  setApi({ session: () => answer() } as unknown as KildApi);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(qk.session, { user: { id: "u1" } });
  const root = createRoot(document.createElement("div"));
  await act(async () => root.render(<QueryClientProvider client={qc}><LiveProvider client={client}>{null}</LiveProvider></QueryClientProvider>));

  await act(async () => expired());
  expect(qc.getQueryData(qk.session)).toMatchObject({ renewed: true });
  answer = async () => null;
  await act(async () => expired());
  expect(qc.getQueryData(qk.session)).toBeNull();
  qc.setQueryData(qk.session, { user: { id: "u1" } });
  answer = () => Promise.reject(new Error("no answer"));
  await act(async () => expired());
  expect(qc.getQueryData(qk.session)).toBeNull();
  act(() => root.unmount());
});
