// The index on the Components page: the way to Browse with how many updates
// wait, the withdrawn versions that run here, and the update mark of a card.
import { useNavigate } from "@tanstack/react-router";
import { PackageSearch } from "lucide-react";
import { useIsAdmin } from "@/nodes/queries";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { plural } from "./logic";
import { RevokedBanner } from "./parts";
import { useIndexList, useIndexLive } from "./queries";

const useItems = () => useIndexList(useIsAdmin() === true).data?.items ?? [];

export function BrowseButton() {
  const navigate = useNavigate();
  useIndexLive(useIsAdmin() === true);
  const updates = useItems().filter((i) => i.update).length;
  return (
    <Tip content={updates ? `${plural(updates, "component")} ${updates === 1 ? "has" : "have"} an update` : "Find and install components others publish"}>
      <Button size="md" icon={PackageSearch} aria-label={updates ? `Browse, ${plural(updates, "update")}` : "Browse"} onClick={() => void navigate({ to: "/components/browse" })}>
        Browse
        {/* On the corner, outside the layout: it moves nothing when it comes. */}
        {updates > 0 && <span className="k-rise absolute -top-1.5 -right-1.5 grid h-4 min-w-4 place-items-center rounded-full bg-warning px-1 text-2xs font-semibold text-bg tabular">{updates}</span>}
      </Button>
    </Tip>
  );
}

/** The withdrawn versions are not known yet. They stand above the list, so it waits for them instead of moving down. */
export function useRevokedPending(): boolean {
  const admin = useIsAdmin();
  return useIndexList(admin === true).isPending && admin !== false;
}

export function RevokedComponents() {
  const navigate = useNavigate();
  const items = useItems().filter((i) => i.installed?.revoked && i.installed.index === i.index);
  if (!items.length) return null;
  return (
    <div className="flex shrink-0 flex-col gap-1.5">
      {items.map((i) => (
        <RevokedBanner key={i.id} item={i} onWay={(x) => void navigate({ to: "/components/browse", search: { id: x.id, index: x.index } })} />
      ))}
    </div>
  );
}

/** "Update" on an instance's card when its component has one. */
export function UpdateChip({ component }: { component: string }) {
  const navigate = useNavigate();
  const i = useItems().find((x) => x.id === component && x.update);
  if (!i) return null;
  return (
    <Tip content={`${i.installed!.version} to ${i.latest!.version}. See what changed first.`}>
      <button
        type="button"
        aria-label={`Update ${i.name}`}
        onClick={() => void navigate({ to: "/components/browse", search: { id: i.id, index: i.index } })}
        className="k-ring pointer-events-auto relative shrink-0 rounded-full bg-warning/15 px-1.5 font-sans text-warning outline-none transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-warning/25 active:scale-[0.95]"
      >
        Update
      </button>
    </Tip>
  );
}
