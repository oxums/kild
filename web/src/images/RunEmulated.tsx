// The way out where an image has no build for the service's processor (D391):
// one button sets the service's architecture to one the image has, and turns
// emulation on for a machine first when none runs it yet.
import { Cpu } from "lucide-react";
import type { Resource } from "@/api/types";
import { archTitle } from "@/nodes/logic";
import { emulateSomewhere } from "@/nodes/ops";
import { useIsAdmin } from "@/nodes/queries";
import { stage } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { useEnvironmentImages, wayToRun } from "./platforms";

/** onPick: takes the architecture instead of staging it, for a form that is being filled in. */
export function RunEmulated({ envId, resource, platforms, onPick }: { envId: string; resource: Resource | undefined; platforms: string[] | undefined; onPick?(architecture: string): void }) {
  const admin = useIsAdmin();
  const way = wayToRun(useEnvironmentImages(envId).data?.architectures, platforms);
  // Turning emulation on is for instance admins; without them the sentence above has to do.
  if (!resource?.configSchema?.properties?.architecture || !way || (way.runs === "none" && !admin)) return null;
  const title = archTitle(way.architecture);
  const run = async () => {
    const only = (resource.config?.placement as { nodes?: string[] } | undefined)?.nodes;
    if (way.runs === "none" && !(await emulateSomewhere(way.architecture, only))) return;
    if (onPick) return onPick(way.architecture);
    await stage(envId, resource.id, { config: { ...resource.config, architecture: way.architecture } }, "architecture");
  };
  return (
    <Tip content={way.runs === "none" ? `Turns on ${title} emulation (about 30 MB) and sets the service's architecture. Several times slower.` : `Sets the service's architecture to ${title}. ${way.detail}`}>
      <Button size="xs" icon={Cpu} onClick={run}>
        {way.runs === "native" ? `Run it on ${title}` : "Run it emulated"}
      </Button>
    </Tip>
  );
}
