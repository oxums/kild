// What the page of a resource says about its high-availability group (D360): a
// part names the database it belongs to, and the settings a group decides say
// so once at the top, instead of failing one by one.
import { Crown } from "lucide-react";
import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { envQuery } from "@/api/queries";
import type { EnvironmentView, Resource } from "@/api/types";
import { canvasHandle } from "@/canvas/handle";
import { CopyButton } from "@/panel/CopyButton";
import { showAvailability } from "./ha-ops";
import { groupOf, isPart, partWord } from "./parts";

const link = "k-ring rounded-xs text-accent underline-offset-2 outline-none hover:underline";

function useDatabaseName(envId: string, r: Resource): string {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.resources.find((x) => x.id === groupOf(r))?.name }).data ?? "a database";
}

/** Under the header of a part's page. Nothing for any other resource. */
export function PartBanner({ envId, resource: r }: { envId: string; resource: Resource }) {
  const db = useDatabaseName(envId, r);
  if (!isPart(r)) return null;
  return (
    <div className="flex min-h-11 items-center gap-2.5 rounded-md bg-accent/8 px-3 py-2 text-xs">
      <Crown size={14} aria-hidden className="shrink-0 text-accent" />
      <p className="min-w-0 flex-1 text-pretty text-fg-muted">
        Part of{" "}
        <button type="button" className={link} onClick={() => canvasHandle.get()?.openResource(groupOf(r))}>
          {db}
        </button>
        's group. {partWord(r, db)}. Its settings follow the database.
      </p>
      <button type="button" className={`${link} shrink-0`} onClick={() => showAvailability({ envId, id: groupOf(r) })}>
        Availability
      </button>
    </div>
  );
}

/** In the panel of a group's volume: whose data it is, and why there is no size, path or machine to change. */
export function GroupVolumeNote({ envId, owner }: { envId: string; owner: Resource }) {
  const db = useDatabaseName(envId, owner);
  return (
    <p className="rounded-md bg-accent/8 px-3 py-2 text-xs text-pretty text-fg-muted">
      {owner.ha?.part === "voter" ? "What a voter remembers. It holds no data of the database. " : isPart(owner) ? `A copy of ${db}'s data. ` : "Every member of the group has its own copy of this data. "}
      <button type="button" className={link} onClick={() => showAvailability({ envId, id: groupOf(owner) })}>
        The group of {db}
      </button>{" "}
      decides its size, path and machine, and deletes it.
    </p>
  );
}

/** At the top of the Settings of anything in a group. */
export function GroupNote({ envId, resource: r }: { envId: string; resource: Resource }) {
  const db = useDatabaseName(envId, r);
  if (!r.ha) return null;
  return (
    <p className="mb-3 rounded-sm bg-tint/[0.05] px-2.5 py-1.5 text-xs text-pretty text-fg-muted">
      {isPart(r) ? (
        <>
          These settings are the group's.{" "}
          <button type="button" className={link} onClick={() => canvasHandle.get()?.openResource(groupOf(r), "settings")}>
            Change limits, variables and ports on {db}
          </button>
          , and every member gets them.
        </>
      ) : (
        <>
          The image, start command, health check, replicas, sleep and machines are set by{" "}
          <button type="button" className={link} onClick={() => showAvailability({ envId, id: r.id })}>
            its high-availability group
          </button>
          , the same on all of them.
        </>
      )}
    </p>
  );
}

/** Where a setting would be: its value, and why it can't be changed here. */
export const Held = ({ value, what, children }: { value: string; what: string; children: ReactNode }) => (
  <div className="flex flex-col gap-1 pb-3">
    <div className="flex h-8 items-center gap-2 rounded-sm bg-surface-2 pr-1 pl-2.5">
      <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg-muted select-text" title={value}>
        {value}
      </span>
      {value && <CopyButton text={value} what={what} />}
    </div>
    <p className="text-xs text-pretty text-fg-subtle">{children}</p>
  </div>
);
