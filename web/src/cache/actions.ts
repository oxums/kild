// Cache and image update actions (cache.*, image.*): one behaviour for the
// palette, the canvas service menu and buttons. Imported once by
// shell/actions.ts; keeps its imports light (the screen loads lazily).
import { DatabaseZap, Eraser, Hammer, HardDrive, Layers, Package, RefreshCcwDot, Scissors, SlidersHorizontal } from "lucide-react";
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
    title: "Open the build cache",
    group: "Navigate",
    icon: HardDrive,
    keywords: ["cache", "buildkit", "layers", "disk", "prune", "map"],
    run: () => void router.navigate({ to: "/settings/cache" }),
  },
  {
    id: "cache.overview",
    title: "Saved caches and mirrored images…",
    group: "Build cache",
    icon: DatabaseZap,
    keywords: ["hit rate", "mirror", "pull-through", "docker hub", "rate limit", "s3", "registry"],
    run: () => void router.navigate({ to: "/settings/cache", search: { tab: "overview" } }),
  },
  {
    id: "cache.steps",
    title: (c) => (one(c) ? `Why was “${one(c)!.name}” slow to build?` : "Steps of a build…"),
    group: "Build cache",
    icon: Layers,
    keywords: ["cache", "slow build", "reused", "steps", "layers", "hit rate"],
    run: (c) => void router.navigate({ to: "/settings/cache", search: { tab: "services", service: c.projectId && built(c) ? `${c.projectId}/${one(c)!.id}` : undefined } }),
  },
  {
    id: "cache.images",
    title: "Pulled images…",
    group: "Build cache",
    icon: Package,
    keywords: ["image", "docker", "prune unused", "disk", "space", "node", "sandbox"],
    run: () => void router.navigate({ to: "/settings/cache", search: { tab: "images" } }),
  },
  {
    id: "cache.cleanup",
    title: "Clean up the build cache…",
    group: "Build cache",
    icon: Scissors,
    keywords: ["disk", "space", "free", "prune", "layers", "old"],
    run: () => void router.navigate({ to: "/settings/cache", search: { tab: "cleanup" } }),
  },
  {
    id: "cache.rules",
    title: "Rules of the build cache…",
    group: "Build cache",
    icon: SlidersHorizontal,
    keywords: ["retention", "limit", "keep", "pin", "gc", "layers"],
    run: () => void router.navigate({ to: "/settings/cache", search: { tab: "rules" } }),
  },
  {
    id: "cache.tools",
    title: "Tool caches…",
    group: "Build cache",
    icon: Hammer,
    keywords: ["turborepo", "turbo", "nx", "moon", "npm", "pnpm", "yarn", "bun", "deno", "next.js", "webpack", "cargo", "rust", "uv", "pip", "poetry", "composer", "bundler", "hex", "mix", "elixir", "erlang", "nuget", "dart", "share", "bazel", "gradle", "maven", "ccache", "sccache", "go", "gocacheprog", "remote cache", "build tools"],
    run: () => void router.navigate({ to: "/settings/cache", search: { tab: "overview" }, hash: "tools" }),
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
