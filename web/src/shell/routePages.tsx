// Lazy route components that pass URL params to screens taking props.
// Each is the route's own component, so the router's Suspense handles loading.
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { componentRoute, metricsRoute, sandboxesRoute, setupRoute } from "@/app/router";
import { ComponentPage } from "@/screens/ComponentPage";
import { MetricsPage } from "@/screens/MetricsPage";
import { SandboxesPage } from "@/sandboxes/SandboxesPage";
import { SetupScreen } from "@/screens/Setup";

export function SetupRoute() {
  return <SetupScreen token={setupRoute.useSearch().token} />;
}

export function MetricsRoute() {
  const { projectId, envId } = metricsRoute.useParams();
  // the top switcher reads the view from the app context
  useEffect(() => setAppContext({ projectId, envId, selection: [], view: "metrics" }), [projectId, envId]);
  return <MetricsPage projectId={projectId} envId={envId} tab={metricsRoute.useSearch().section} />;
}

export function SandboxesRoute() {
  const { projectId, envId } = sandboxesRoute.useParams();
  const { sb, pane } = sandboxesRoute.useSearch();
  const navigate = sandboxesRoute.useNavigate();
  useEffect(() => setAppContext({ projectId, envId, selection: [], view: "sandboxes" }), [projectId, envId]);
  return <SandboxesPage projectId={projectId} envId={envId} selected={sb} tab={pane} onSelect={(id, t) => void navigate({ search: { sb: id, pane: t }, replace: true })} />;
}

export function ComponentRoute() {
  return <ComponentPage id={componentRoute.useParams().id} />;
}
