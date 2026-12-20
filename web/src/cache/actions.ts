// Cache and image update actions (cache.*, image.*): one behaviour for the
// palette, the canvas service menu and buttons. Imported once by
// shell/actions.ts; keeps its imports light (the screen loads lazily).
import { DatabaseZap, Eraser, Hammer, HardDrive, RefreshCcwDot } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { resourceOf } from "@/canvas/ops";
import { checkUpdate, clearCache } from "./ops";

const one = (c: ActionCtx) => (c.envId && c.targets.length === 1 ? resourceOf(c.envId, c.targets[0]!) : undefined);
const built = (c: ActionCtx) => {
  const r = one(c);
  return !!r && (r.kind === "service" || r.kind === "function" || r.kind === "cron") && !!r.source?.repo;
};
const fromImage = (c: ActionCtx) => {
  const r = one(c);
  return !!r && !!r.source?.image && !r.source.repo;
};

registerActions([
  {
    id: "cache.clear",
    title: (c) => (one(c) ? `Clear “${one(c)!.name}” build cache…` : "Clear build cache…"),
    group: "Build cache",
    icon: Eraser,
    keywords: ["cache", "rebuild", "from scratch", "no-cache", "layers", "purge"],
    when: built,
    disabled: (c) => (!c.projectId ? "Open a project first" : !built(c) ? "Only services built from a repository have a build cache" : false),
    danger: true,
    run: (c) => clearCache(c.projectId!, one(c)!.name, one(c)!.id),
  },
  {
    id: "image.checkUpdate",
    title: (c) => (one(c) ? `Check “${one(c)!.name}” for a new image` : "Check for a new image"),
    group: "Build cache",
    icon: RefreshCcwDot,
    keywords: ["update", "image", "tag", "digest", "pull", "watchtower", "latest"],
    when: fromImage,
    disabled: (c) => (!fromImage(c) ? "Only services deployed from an image follow a tag" : false),
    run: (c) => checkUpdate(one(c)!.id, one(c)!.name),
  },
  {
    id: "nav.cache",
    title: "Open build cache settings",
    group: "Navigate",
    icon: HardDrive,
    keywords: ["cache", "buildkit", "layers", "disk", "prune", "hit rate", "mirror", "pull-through", "docker hub", "rate limit", "image updates"],
    run: () => void router.navigate({ to: "/settings/cache" }),
  },
  {
    id: "cache.tools",
    title: "Tool caches…",
    group: "Build cache",
    icon: Hammer,
    keywords: ["turborepo", "turbo", "nx", "bazel", "gradle", "maven", "ccache", "sccache", "go", "gocacheprog", "remote cache", "build tools"],
    run: () => void router.navigate({ to: "/settings/cache", hash: "tools" }),
  },
  {
    id: "cache.updates",
    title: "Image updates…",
    group: "Build cache",
    icon: DatabaseZap,
    keywords: ["auto-update", "tag", "digest", "watchtower", "renovate"],
    run: () => void router.navigate({ to: "/settings/updates" }),
  },
]);
