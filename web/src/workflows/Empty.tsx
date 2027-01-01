// Before the first workflow: what it is in the fewest words, the code that makes
// one, and the one button that starts it.
import { useQueries } from "@tanstack/react-query";
import { Box, ChevronDown, Download, FunctionSquare, LayoutTemplate, Workflow as FlowIcon } from "lucide-react";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import type { Environment } from "@/api/types";
import { router } from "@/app/router";
import { saveBlob } from "@/functions/BinaryFile";
import { CopyButton } from "@/panel/CopyButton";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import type { FlowUi } from "./menus";
import * as ops from "./ops";
import { GuideLink } from "./parts";
import type { WorkflowApp } from "./types";

export const SNIPPET = `import { serve, workflow } from "./kild-workflows";

export const signup = workflow("signup", { on: { event: "user.created" } },
  async ({ event, step }) => {
    const user = await step.run("save", () => db.users.add(event.data));
    await step.run("welcome", () => mail(user, "Hello"));
    await step.sleep("a day", "1d");
    await step.run("tips", () => mail(user, "Tips"));
  });

export const workflows = serve([signup]); // for POST /.kild/workflows`;

/** The SDK is one file that goes into the app, and not on npm: this is the one of the running Kild. */
async function saveSdk() {
  try {
    const { default: code } = await import("../../../sdk/workflows/ts/src/index.ts?raw");
    saveBlob(new Blob([code], { type: "text/plain" }), "kild-workflows.ts");
  } catch (e) {
    toast({ title: "Couldn't load kild-workflows.ts", description: `${errText(e)}. Reload the page and try again.`, tone: "danger" });
  }
}

/** What can have workflows: whatever runs code of somebody's own. */
const RUNS = new Set(["service", "function"]);

function TurnOn({ ui, envs }: { ui: FlowUi; envs: readonly Environment[] }) {
  // Asked for as the pointer or the focus comes near: most visits never open it.
  const [near, setNear] = useState(false);
  const come = () => setNear(true);
  const mine = envs.filter((e) => !ui.no(e.id));
  const views = useQueries({ queries: mine.map((e) => ({ ...envQuery(e.id), staleTime: 30_000, enabled: near })) });
  const list: MenuEntry[] = views.flatMap((v, k) => {
    const env = mine[k]!;
    const of = (v.data?.resources ?? []).filter((r) => RUNS.has(r.kind) && !r.config?.workflows);
    return of.length ? [{ kind: "label" as const, label: env.name }, ...of.map((r) => ({ kind: "item" as const, label: r.name, icon: r.kind === "function" ? FunctionSquare : Box, onSelect: () => void ops.turnOnFor(ui.projectId, env.id, r.id) }))] : [];
  });
  const failed = views.find((v) => v.isError)?.error;
  const said = failed ? `Couldn't list all services: ${errText(failed)}` : views.some((v) => v.isPending) ? "Loading…" : list.length ? "" : "Add a service first";
  if (envs.length && !mine.length)
    return (
      <Tip content={ui.no(envs[0]!.id)}>
        <span className="inline-flex">
          <Button size="sm" variant="primary" iconRight={ChevronDown} disabled>
            Turn on for a service
          </Button>
        </span>
      </Tip>
    );
  return (
    <DropdownMenu
      align="center"
      trigger={
        <Button size="sm" variant="primary" iconRight={ChevronDown} onPointerEnter={come} onFocus={come} onPointerDown={come} onClick={come}>
          Turn on for a service
        </Button>
      }
      entries={said ? [...list, { kind: "label", label: said }] : list}
    />
  );
}

export function EmptyFlows({ ui, envs, apps }: { ui: FlowUi; envs: readonly Environment[]; apps: WorkflowApp[] }) {
  // On, but not asked yet, or it has none: what stands below says which, and why.
  const on = apps.length > 0;
  return (
    <div className="flex min-h-0 flex-1 flex-col items-center overflow-y-auto">
      <EmptyState
        icon={FlowIcon}
        title={on ? "No workflows yet" : "Code that survives"}
        body={
          <>
            {on ? "They appear here once a version that has some is deployed. " : "Each step's result is kept. After a crash, a deploy or a week of sleep a run goes on where it was. "}
            <GuideLink />
          </>
        }
        action={
          <div className="flex flex-wrap items-center justify-center gap-2">
            {!on && <TurnOn ui={ui} envs={envs} />}
            <Button size="sm" icon={LayoutTemplate} onClick={() => void router.navigate({ to: "/templates/$id", params: { id: "workflows" }, search: {} })}>
              Start from the template
            </Button>
          </div>
        }
      />
      <div className="relative mb-4 w-full max-w-xl px-2">
        {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1) */}
        <pre tabIndex={0} className="k-ring overflow-x-auto rounded-md bg-canvas p-3 pr-10 font-mono text-2xs leading-5 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] outline-none select-text [scrollbar-width:thin]">
          {SNIPPET}
        </pre>
        <CopyButton text={SNIPPET} what="the code" className="absolute top-2 right-4 bg-canvas" />
        <Tip content="The SDK, one file without dependencies. Put it beside your code.">
          <Button size="xs" variant="ghost" icon={Download} className="mt-1.5 font-mono" onClick={() => void saveSdk()}>
            kild-workflows.ts
          </Button>
        </Tip>
      </div>
    </div>
  );
}
