// Lazy route components that pass URL params to screens taking props.
// Each is the route's own component, so the router's Suspense handles loading.
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { componentRoute, metricsRoute, sandboxesRoute, sandboxTerminalRoute, serviceTerminalRoute, setupRoute } from "@/app/router";
import { ComponentPage } from "@/screens/ComponentPage";
import { MetricsPage } from "@/screens/MetricsPage";
import { SandboxesPage } from "@/sandboxes/SandboxesPage";
import { SandboxTerminalPage } from "@/sandboxes/TerminalPage";
import { SetupScreen } from "@/screens/Setup";
import { ServiceTerminalPage } from "@/termshare/ServiceTerminalPage";

export function SetupRoute() {
  return <SetupScreen token={setupRoute.useSearch().token} />;
}

export function MetricsRoute() {
  const { projectId, envId } = metricsRoute.useParams();
  // the top switcher reads the view from the app context
  useEffect(() => setAppContext({ projectId, envId, selection: [], view: "metrics" }), [projectId, envId]);
  const search = metricsRoute.useSearch();
  const navigate = metricsRoute.useNavigate();
  return (
    <MetricsPage
      projectId={projectId}
      envId={envId}
      tab={search.section}
      focus={search.svc}
      // taken out of the address once shown, so the same chip works again
      onFocused={() => void navigate({ search: (s) => ({ ...s, svc: undefined }), replace: true, resetScroll: false })}
      explorer={{ q: search.q, range: search.range, viz: search.viz, from: search.from, to: search.to }}
      onExplorer={(patch) => void navigate({ search: (s) => ({ ...s, ...patch }), replace: true })}
    />
  );
}

export function SandboxesRoute() {
  const { projectId, envId } = sandboxesRoute.useParams();
  const { sb, pane, new: start, node } = sandboxesRoute.useSearch();
  const navigate = sandboxesRoute.useNavigate();
  useEffect(() => setAppContext({ projectId, envId, selection: [], view: "sandboxes" }), [projectId, envId]);
  return <SandboxesPage projectId={projectId} envId={envId} selected={sb} tab={pane} start={start && { node }} onStarted={() => void navigate({ search: (cur) => ({ ...cur, new: undefined, node: undefined }), replace: true })} onSelect={(id, t) => void navigate({ search: { sb: id, pane: t }, replace: true })} />;
}

export function SandboxTerminalRoute() {
  const { projectId, envId, sandboxId } = sandboxTerminalRoute.useParams();
  return <SandboxTerminalPage projectId={projectId} envId={envId} id={sandboxId} session={sandboxTerminalRoute.useSearch().session} />;
}

export function ServiceTerminalRoute() {
  const { projectId, envId, resourceId } = serviceTerminalRoute.useParams();
  return <ServiceTerminalPage projectId={projectId} envId={envId} id={resourceId} session={serviceTerminalRoute.useSearch().session} />;
}

export function ComponentRoute() {
  return <ComponentPage id={componentRoute.useParams().id} />;
}
