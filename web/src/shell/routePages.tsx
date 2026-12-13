// Lazy route components that pass URL params to screens taking props.
// Each is the route's own component, so the router's Suspense handles loading.
import { componentRoute, metricsRoute, setupRoute } from "@/app/router";
import { ComponentPage } from "@/screens/ComponentPage";
import { MetricsPage } from "@/screens/MetricsPage";
import { SetupScreen } from "@/screens/Setup";

export function SetupRoute() {
  return <SetupScreen token={setupRoute.useSearch().token} />;
}

export function MetricsRoute() {
  return <MetricsPage envId={metricsRoute.useParams().envId} />;
}

export function ComponentRoute() {
  return <ComponentPage id={componentRoute.useParams().id} />;
}
