// The publishers at a scope, shared by Settings › Networking › Publishing, the
// domains widget, the canvas cards and a sandbox's Ports tab (one cached
// query per scope).
import { useQuery } from "@tanstack/react-query";
import { useSetting } from "@/settings/store";
import { publishingApi, publishingKeys, type PublishChain, type PublisherView } from "./api";

export function usePublishing(chain: PublishChain, enabled = true) {
  return useQuery({ queryKey: publishingKeys.view(chain), queryFn: () => publishingApi.get(chain), staleTime: 30_000, retry: false, enabled });
}

export interface Publishers {
  /** Loaded from the server; false while it loads or when it failed (then only the router's setting is known). */
  loaded: boolean;
  /** The server answered, or failed to: what depends on the publishers (a custom domain's wildcard cover) can decide now. */
  settled: boolean;
  publishers: PublisherView[];
  /** net.publish.via in effect. */
  via: string;
  sandboxVia: string;
  /** The default publisher's base: where Generate makes names; ui.forms.domains.base until the server answered. */
  base: string;
}

/** The publishers and the default base, falling back to ui.forms.domains.base (the router) before the server answers. */
export function usePublishers(chain: PublishChain, enabled = true): Publishers {
  const fallback = useSetting("ui.forms.domains.base");
  const q = usePublishing(chain, enabled);
  const v = q.data;
  if (!v) return { loaded: false, settled: !q.isPending, publishers: [], via: "router", sandboxVia: "router", base: fallback };
  const publishers = v.publishers ?? [];
  return { loaded: true, settled: true, publishers, via: v.via, sandboxVia: v.sandboxVia || v.via, base: publishers.find((p) => p.via === v.via)?.base ?? fallback };
}
