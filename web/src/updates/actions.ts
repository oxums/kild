// Update actions (updates.*, image.checkUpdate): one behaviour for the
// palette, the canvas service menu and buttons. Imported once by
// shell/actions.ts; keeps its imports light (the screen loads lazily).
import { RefreshCcwDot } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";
import { resourceOf } from "@/canvas/ops";

const one = (c: ActionCtx) => (c.envId && c.targets.length === 1 ? resourceOf(c.envId, c.targets[0]!) : undefined);

registerActions([
  {
    id: "nav.updates",
    title: "Open automatic updates",
    group: "Navigate",
    icon: RefreshCcwDot,
    keywords: ["updates", "auto-update", "upgrade", "new version", "tag", "semver", "watchtower", "renovate", "dependabot", "maintenance window", "rollback"],
    run: () => void router.navigate({ to: "/settings/updates" }),
  },
  {
    id: "updates.check",
    title: (c) => (one(c) ? `Check “${one(c)!.name}” for a new version` : "Check for a new version"),
    group: "Updates",
    icon: RefreshCcwDot,
    keywords: ["update", "version", "tag", "image", "template", "upgrade"],
    when: (c) => !!one(c)?.source?.image,
    disabled: (c) => (!one(c)?.source?.image ? "Only services deployed from an image or a template follow new versions" : false),
    run: async (c) => (await import("./ops")).check(one(c)!.id, one(c)!.name),
  },
]);
