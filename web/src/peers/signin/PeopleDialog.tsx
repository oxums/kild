// Who may sign in on another instance with their account here: everybody, or
// people picked from a list. Only their names and addresses are learned there.
import { useRef, useState } from "react";
import { Problem } from "@/data/parts";
import { Checkbox } from "@/envs/parts";
import { AutoHeight, Swap } from "@/screens/authorize-parts";
import { Person, SkeletonRows } from "@/team/parts";
import { matchesPerson } from "@/team/logic";
import { useTeamUsers } from "@/team/queries";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { toast } from "@/ui/toast";
import type { PeerView } from "../api";
import { signInApi, type IssuerClient } from "./api";
import { many } from "./logic";
import { putIssuer, useIssuer } from "./queries";

export function PeopleDialog({ view, onClose }: { view?: PeerView; onClose(): void }) {
  const [last, setLast] = useState(view); // stays drawn while the dialog closes
  if (view && view !== last) setLast(view);
  const key = useOpenKey(!!view);
  const c = useIssuer(!!last).data?.clients.find((x) => x.peerId === last?.peer.id);
  return last && c ? <Body key={key} v={last} c={c} open={!!view} onClose={onClose} /> : null;
}

function Body({ v, c, open, onClose }: { v: PeerView; c: IssuerClient; open: boolean; onClose(): void }) {
  const name = v.peer.name;
  const [everyone, setEveryone] = useState(c.everyone);
  const [picked, setPicked] = useState(() => new Set(c.people));
  const [query, setQuery] = useState("");
  const search = useRef<HTMLInputElement>(null);
  const [error, setError] = useState<unknown>();
  const users = useTeamUsers(open);
  const rows = (users.data ?? []).filter((u) => matchesPerson(u, query));
  const save = async () => {
    setError(undefined);
    try {
      putIssuer(await signInApi.people(v.peer.id, everyone, everyone ? [] : [...picked]));
      toast({ title: `${everyone ? "Everybody" : picked.size ? many(picked.size, "person", "people") : "Nobody"} may sign in on ${name}`, description: "It counts from the next sign-in on.", tone: "success" });
      onClose();
    } catch (e) {
      setError(e);
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Who may sign in on ${name}?`}
      description={`With the account they have here. What they may do there is decided on ${name}.`}
      size="sm"
      initialFocus={search}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save}>
            Save
          </Button>
        </>
      }
    >
      <div className="flex items-center justify-between gap-2">
        <Segmented
          size="sm"
          value={everyone ? "all" : "some"}
          onChange={(x) => setEveryone(x === "all")}
          aria-label="Who may sign in there"
          items={[
            { value: "all", label: "Everybody here" },
            { value: "some", label: "Only some people" },
          ]}
        />
        <span aria-live="polite" className="tabular shrink-0 text-2xs text-fg-subtle">
          {!everyone && `${picked.size} picked`}
        </span>
      </div>
      <AutoHeight>
        <Swap k={everyone ? "all" : "some"}>
          {everyone ? (
            <p className="pt-3 text-xs text-fg-subtle">Also whoever gets an account here later.</p>
          ) : (
            <div className="pt-3">
              <SearchInput ref={search} value={query} onChange={setQuery} placeholder="Search name or email" aria-label="Search people" />
              <ul className="mt-2 h-60 overflow-y-auto rounded-md shadow-[inset_0_0_0_1px_var(--color-line)]" aria-label="People">
                {users.isPending ? (
                  <li>
                    <SkeletonRows n={4} height={48} />
                  </li>
                ) : (
                  rows.map((u) => (
                    <li key={u.id} className="not-first:border-t not-first:border-line">
                      {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
                      <label className="relative flex min-h-12 cursor-pointer items-center gap-3 px-3 transition-colors duration-150 hover:bg-tint/[0.04]">
                        <Checkbox
                          checked={picked.has(u.id)}
                          label={u.name || u.email}
                          onChange={(on) => {
                            const next = new Set(picked);
                            if (on) next.add(u.id);
                            else next.delete(u.id);
                            setPicked(next);
                          }}
                        />
                        <Person name={u.name} email={u.email} url={u.avatarUrl} dim={u.disabled} />
                      </label>
                    </li>
                  ))
                )}
                {users.data && !rows.length && <li className="grid h-24 place-items-center text-xs text-fg-subtle">Nobody matches</li>}
              </ul>
              {users.isError && <Problem className="mt-2" error={users.error} onRetry={() => users.refetch()} />}
            </div>
          )}
        </Swap>
      </AutoHeight>
      {!!error && <Problem className="mt-3" error={error} />}
    </Dialog>
  );
}
