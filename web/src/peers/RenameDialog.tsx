// Name an instance: another one only on this page, this one everywhere it is
// shown. Empty goes back to what it calls itself.
import { useRef, useState } from "react";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { peersApi, type InstanceInfo, type PeerView } from "./api";
import { putPeer, readList } from "./queries";

type What = PeerView | InstanceInfo;
const isPeer = (w: What): w is PeerView => "peer" in w;

export function RenameDialog({ what, onClose }: { what: What | undefined; onClose(): void }) {
  // The last one stays shown while the dialog closes.
  const [last, setLast] = useState(what);
  if (what && what !== last) setLast(what);
  const key = useOpenKey(!!what);
  return last ? <Body key={key} w={last} open={!!what} onClose={onClose} /> : null;
}

function Body({ w, open, onClose }: { w: What; open: boolean; onClose(): void }) {
  const was = isPeer(w) ? w.peer.name : w.name;
  const [name, setName] = useState(was);
  const [error, setError] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const save = async () => {
    const to = name.trim();
    if (to === was) return onClose();
    if (!to && !isPeer(w)) return setError("It needs a name, like the city its server is in.");
    try {
      if (isPeer(w)) putPeer(await peersApi.rename(w.peer.id, to));
      else {
        await peersApi.nameSelf(to);
        void readList();
      }
      onClose();
    } catch (e) {
      setError(errText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={isPeer(w) ? `Rename ${was}` : "Name this instance"}
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save}>
            Rename
          </Button>
        </>
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <Field
          label="Name"
          htmlFor="k-peer-name"
          error={error}
          hint={isPeer(w) ? "On this page only. Empty: what it calls itself, or its address while you are not signed in there." : "Next to the logo, on the Instances page and in messages from here. Only people who are signed in see it."}
        >
          <button type="submit" hidden aria-label="Rename" />
          <Input id="k-peer-name" ref={input} value={name} maxLength={60} autoComplete="off" onFocus={(e) => e.target.select()} onChange={(e) => (setName(e.target.value), setError(""))} />
        </Field>
      </form>
    </Dialog>
  );
}
