// The hub's actions: open it (nav.templates) and save an environment as a
// template (env.saveTemplate, in the environment and canvas menus). Imported
// once from ../actions.ts; the pages and the wizard load on first use.
import { BookmarkPlus, LayoutTemplate } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Environment } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { openSaveTemplate } from "../export/store";

const envName = (id?: string) => queryClient.getQueryData<{ environments: Environment[] }>(qk.projects)?.environments.find((e) => e.id === id)?.name;

registerActions([
  {
    id: "nav.templates",
    title: "Open templates",
    group: "Navigate",
    icon: LayoutTemplate,
    keywords: ["template", "hub", "gallery", "marketplace", "starter", "blueprint", "deploy", "my templates"],
    run: () => void router.navigate({ to: "/templates" }),
  },
  {
    id: "env.saveTemplate",
    title: (c) => (envName(c.envId) ? `Save “${envName(c.envId)}” as template…` : "Save as template…"),
    group: "Environment",
    icon: BookmarkPlus,
    keywords: ["template", "export", "blueprint", "compose", "yaml", "share", "reuse"],
    disabled: (c) => (c.envId ? false : "Open an environment first"),
    run: (c) => openSaveTemplate(c.envId!),
  },
]);
