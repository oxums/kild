// The Lucide icon index (PascalCase name → component) as a separate module, so
// the picker can load every icon lazily without pulling the barrel into the
// main bundle.
declare module "lucide-react/dist/esm/icons/index.mjs" {
  import type { LucideIcon } from "lucide-react";
  const icons: Record<string, LucideIcon>;
  export = icons;
}
