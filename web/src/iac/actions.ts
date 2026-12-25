// project.exportCode: the palette and the project pill's context menu open "Export as code".
import { FileCode2 } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { signal } from "@/panel/panel-store";

registerActions([
  {
    id: "project.exportCode",
    title: "Export as code…",
    group: "Project",
    icon: FileCode2,
    keywords: ["terraform", "opentofu", "pulumi", "yaml", "iac", "infrastructure as code", "project file", "download", "pull"],
    disabled: (c) => (c.projectId ? false : "Open a project first"),
    run: () => signal("project.exportCode"),
  },
]);
