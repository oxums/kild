// Opens a service's Superuser setup card: the panel on Deployments, then the
// card scrolls into view and flashes (panel-store request, read when it mounts).
import { canvasHandle } from "@/canvas/handle";
import { requestSuperuser } from "@/panel/panel-store";

export function openSuperuser(resourceId: string) {
  requestSuperuser(resourceId);
  canvasHandle.get()?.openResource(resourceId, "deployments");
}
