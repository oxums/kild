// GPUs in the command palette. Only where a machine has one: without any, the
// palette does not mention them.
import { Gpu } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import type { GpuMachine } from "./api";
import { gk } from "./queries";

const known = () => [false, true].flatMap((h) => queryClient.getQueryData<GpuMachine[]>(gk.listOf(h)) ?? []).filter((m) => m.gpus.length > 0);

registerActions([
  {
    id: "nav.gpus",
    title: "Show GPUs",
    group: "Navigate",
    icon: Gpu,
    keywords: ["graphics card", "nvidia", "amd", "intel", "cuda", "rocm", "vram", "free"],
    when: () => known().length > 0,
    run: () => {
      const all = known();
      void router.navigate({ to: "/settings/nodes", search: new Set(all.map((m) => m.node)).size === 1 ? { node: all[0]!.node } : {} });
    },
  },
]);
