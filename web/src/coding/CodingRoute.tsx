// The coding route's component: URL params to the page, and the app context
// (the palette's nav and coding actions read the environment from it).
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { codingRoute } from "@/app/router";
import { CodingPage } from "./CodingPage";

export function CodingRoute() {
  const { projectId, envId } = codingRoute.useParams();
  const { task, new: creating, again } = codingRoute.useSearch();
  const navigate = codingRoute.useNavigate();
  useEffect(() => setAppContext({ projectId, envId, selection: [], view: "other" }), [projectId, envId]);
  return (
    <CodingPage
      envId={envId}
      projectId={projectId}
      selected={task}
      creating={!!creating}
      again={again}
      onSelect={(id) => void navigate({ search: { task: id }, replace: true })}
      onCreating={(o) => void navigate({ search: (s) => ({ ...s, new: o || undefined, again: undefined }), replace: true })}
    />
  );
}
