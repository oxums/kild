// Lazy route components that pass URL params to screens taking props.
// Each is the route's own component, so the router's Suspense handles loading.
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { componentRoute, metricsRoute, setupRoute } from "@/app/router";
import { ComponentPage } from "@/screens/ComponentPage";
import { MetricsPage } from "@/screens/MetricsPage";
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

export function ComponentRoute() {
  return <ComponentPage id={componentRoute.useParams().id} />;
}
