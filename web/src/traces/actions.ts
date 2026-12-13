// Trace actions for the palette and the service menu. Registered from
// shell/actions.ts.
import { Braces, Waypoints } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { toast } from "@/ui/toast";
import { telemetry } from "./api";
import { errText } from "./http";

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");
const needService = (c: ActionCtx) => (!c.projectId ? "Open a project first" : c.targets.length !== 1 ? "Pick one service" : false);

/** The OTEL_* variables as a .env block. */
export function otelBlock(env: Record<string, string>): string {
  return Object.entries(env)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${/[\s#"']/.test(v) ? JSON.stringify(v) : v}`)
    .join("\n");
}

registerActions([
  {
    id: "nav.traces",
    title: "Traces",
    group: "Navigate",
    icon: Waypoints,
    keywords: ["tracing", "spans", "waterfall", "opentelemetry", "otel", "latency", "requests"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/traces", params: { projectId: c.projectId! }, search: { env: c.envId } }),
  },
  {
    id: "service.traces",
    title: "Traces",
    group: "Service",
    icon: Waypoints,
    keywords: ["spans", "waterfall", "latency"],
    disabled: needService,
    run: (c) => void router.navigate({ to: "/p/$projectId/traces", params: { projectId: c.projectId! }, search: { env: c.envId, service: c.targets[0] } }),
  },
  {
    id: "service.copyOtel",
    title: "Copy OTEL variables",
    group: "Service",
    icon: Braces,
    keywords: ["opentelemetry", "otlp", "exporter", "endpoint", "env", "local"],
    disabled: needService,
    run: async (c) => {
      try {
        const o = await telemetry.otlp(c.targets[0]!);
        if (!o.enabled) {
          toast({ tone: "danger", title: "The telemetry receiver is off", description: "Kild isn't accepting OTLP right now. Turn it on in Settings (telemetry.otlp.enabled), then copy again." });
          return;
        }
        await navigator.clipboard.writeText(otelBlock(o.env));
        toast({ tone: "success", title: "Copied the OTEL variables", description: `Paste them into your shell or .env to send telemetry as this service from your machine, to ${o.endpoint}. Same as \`kild otel <service>\`.` });
      } catch (err) {
        toast({ tone: "danger", title: "Couldn't copy the OTEL variables", description: errText(err) });
      }
    },
  },
]);
