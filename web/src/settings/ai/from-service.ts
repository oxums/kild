// "Use as Kild's assistant" (D381): a service that runs a model server becomes
// an AI provider. Its API URL names the service, kild://<env>/<service>:<port>/v1,
// and Kild's server finds and wakes it for each request (core/api/ai_service.go),
// so it needs no domain.
import { Sparkles } from "lucide-react";
import { actionItem, registerActions, type ActionCtx } from "@/actions/registry";
import { sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import type { Resource } from "@/api/types";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { openAiSettings } from "./add-request";
import { aiApi, aiKeys } from "./api";

// shortcut: known by image, with the image's own port; the URL can be changed in the dialog, any other server is added there by hand.
const SERVERS: [RegExp, number][] = [
  [/(^|\/)ollama\/ollama(?![\w/-])/, 11434],
  [/(^|\/)vllm\/vllm-openai(-\w+)?(?![\w/-])/, 8000],
  [/(^|\/)ggml-org\/llama\.cpp(?![\w/-])/, 8080],
];

/** The port a service answers on, if it is a model server. */
export function modelPort(r: Resource | undefined): number | undefined {
  const image = r?.kind === "service" ? r.source?.image : undefined;
  return image ? SERVERS.find(([re]) => re.test(image))?.[1] : undefined;
}

/** It can be a provider, and who looks may add one. For menus; a component asks useIsAdmin. */
const offered = (r: Resource | undefined) => !!modelPort(r) && queryClient.getQueryData(sessionQuery.queryKey)?.user.role !== "user";

export async function askService(envId: string, r: Resource) {
  const at = `kild://${envId}/${r.id}:`;
  const have = await queryClient.fetchQuery({ queryKey: aiKeys.providers({}), queryFn: () => aiApi.providers({}), staleTime: 0 }).catch(() => null);
  const p = have?.items.find((x) => x.baseUrl?.startsWith(at));
  if (p) toast({ title: `${r.name} is already the provider “${p.name}”`, description: "Choose what it answers in Settings, AI." });
  openAiSettings(
    p
      ? false
      : {
          component: "ai/openai",
          service: r.name,
          icon: r.icon ?? undefined,
          url: `${at}${modelPort(r)}/v1`,
          // What these servers speak. Their longest reply counts the thinking too, and has to fit in the context beside the question.
          config: { api: "chat-completions", maxTokensField: "max_tokens", maxTokens: 8192, reasoningEffort: false, promptCacheKey: false },
        },
  );
}

const one = (c: ActionCtx) => (c.envId && c.targets.length === 1 ? resourceOf(c.envId, c.targets[0]!) : undefined);

registerActions([
  {
    id: "service.assistant",
    title: (c) => (one(c) ? `Use “${one(c)!.name}” as Kild's assistant…` : "Use as Kild's assistant…"),
    group: "Service",
    icon: Sparkles,
    keywords: ["ai", "llm", "model", "provider", "ollama", "vllm", "llama.cpp", "chat"],
    when: (c) => offered(one(c)),
    run: (c) => askService(c.envId!, one(c)!),
  },
]);

/** For a service's menus; empty unless it runs a model server. */
export const assistantMenu = (envId: string, r: Resource | undefined): MenuEntry[] =>
  offered(r) ? [actionItem("service.assistant", { targets: [r!.id], envId }, "Use as Kild's assistant…")] : [];
