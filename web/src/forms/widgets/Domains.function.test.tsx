// The domains widget for a function (no port, "→ Function f/deno") and the
// local-CA trust hint (D125): it shows only when the HTTPS probe fails, and
// takes no room otherwise.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PublicDomain } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setPublishingApi, type PublishingApi } from "@/publishing/api";
import { Domains } from "./Domains";
import { setLocalCaApi, type LocalCa } from "./local-ca";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const ca: LocalCa = { available: true, certificateUrl: "/v1/ingress/local-ca.crt", internalSuffixes: [".localhost"], allInternal: false, plainHttpSuffixes: [".localhost"], sha256: "AA:BB" };

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  setLocalCaApi({ get: async () => ca });
  // The publishers (D126) come from their own backend, so the stubbed fetch only sees the trust probe.
  setPublishingApi({ get: () => Promise.reject(new Error("not in this test")) } as unknown as PublishingApi);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setLocalCaApi(null);
  setPublishingApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
});

const show = async (value: PublicDomain[], props: Partial<Parameters<typeof Domains>[0]> = {}) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Domains value={value} onChange={() => {}} serviceName="hello" {...props} /></QueryClientProvider>));
  // let the CA query and the probe settle
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const buttons = () => [...el.querySelectorAll("button")].map((b) => b.textContent?.trim());

describe("a function's domains", () => {
  it("say Function and the runner, never PORT", async () => {
    vi.stubGlobal("fetch", async () => new Response(null));
    await show([{ kind: "generated", host: "hello-ab12.example.com" }], { target: "function", runner: "f/deno", isolate: true });
    expect(el.textContent).toContain("Function");
    expect(el.textContent).toContain("f/deno");
    expect(el.textContent).not.toContain("PORT");
    expect(el.textContent).toContain("Adding a domain publishes this function");
  });
  it("hide TCP and UDP for an isolate, keep them for a process function", async () => {
    vi.stubGlobal("fetch", async () => new Response(null));
    await show([], { target: "function", isolate: true });
    expect(buttons()).not.toContain("TCP proxy");
    expect(buttons()).not.toContain("UDP port");
    await show([], { target: "function", isolate: false });
    expect(buttons()).toContain("TCP proxy");
  });
  it("still shows PORT for a service", async () => {
    vi.stubGlobal("fetch", async () => new Response(null));
    await show([{ kind: "generated", host: "hello-ab12.example.com" }], { servicePort: 8080 });
    expect(el.textContent).toContain("PORT");
    expect(el.textContent).not.toContain("Function");
  });
});

describe("the trust hint", () => {
  it("appears when the HTTPS probe fails", async () => {
    const probe = vi.fn(async () => Promise.reject(new TypeError("Failed to fetch")));
    vi.stubGlobal("fetch", probe);
    await show([{ kind: "generated", host: "hello-ab12.kild.localhost" }]);
    expect(probe).toHaveBeenCalledWith("https://hello-ab12.kild.localhost/", expect.objectContaining({ mode: "no-cors", method: "HEAD" }));
    expect(el.textContent).toContain("Not trusted yet");
  });
  it("takes no room when the certificate is trusted, or the host isn't local-CA", async () => {
    const probe = vi.fn(async () => new Response(null));
    vi.stubGlobal("fetch", probe);
    await show([{ kind: "generated", host: "hello-ab12.kild.localhost" }, { kind: "generated", host: "hello-cd34.example.com" }]);
    expect(probe).toHaveBeenCalledTimes(1); // example.com isn't probed
    expect(el.textContent).not.toContain("Not trusted yet");
    // the meta line (fixed h-5) holds only the target: no empty chip wrapper
    for (const line of el.querySelectorAll(".h-5")) expect(line.querySelector("[aria-expanded]")).toBeNull();
  });
});
