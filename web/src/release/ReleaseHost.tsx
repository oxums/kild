// Mounted once in the app shell: the open environment's releases, kept current
// live, so the rollout bar and the service card's menu read them at once.
import { useAppContext } from "@/app/context";
import { useRolloutsLive } from "./live";

export function ReleaseHost() {
  useRolloutsLive(useAppContext().envId);
  return null;
}
