// Rename a node. Its id stays, so nothing else changes; the one exception, a
// setting that names it, is said before.
import { useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { SettingText } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { nodesApi, type Node } from "./api";
import { nameProblem } from "./logic";
import { putNode } from "./queries";

export function RenameDialog({ node, onClose }: { node: Node | undefined; onClose(): void }) {
  // The last node stays shown while the dialog closes.
  const [last, setLast] = useState(node);
  if (node && node !== last) setLast(node);
  const key = useOpenKey(!!node);
  return last ? <Body key={key} n={last} open={!!node} onClose={onClose} /> : null;
}

function Body({ n, open, onClose }: { n: Node; open: boolean; onClose(): void }) {
  const [name, setName] = useState(n.name);
  const [error, setError] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const wrong = nameProblem(name);
  const save = async (sure = false): Promise<void> => {
    if (wrong) return setError(wrong);
    if (name === n.name) return onClose();
    try {
      putNode(await nodesApi.rename(n.id, name, sure));
      onClose();
    } catch (e) {
      // Public ports open there, and people connect by a name that follows the server's (D436).
      if (!sure && e instanceof ApiError && e.code === "confirmation_required") {
        if (await confirm({ title: `Rename ${n.name} to ${name}?`, body: e.detail?.replace(/\s*Repeat the request with .*$/, ""), confirmLabel: "Rename", danger: true })) await save(true);
        return;
      }
      setError(errText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Rename ${n.name}`}
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={() => save()}>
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
        <Field label="Name" htmlFor="k-node-name" error={error} hint={<SettingText text="What runs there is not touched. If sandbox.node names this machine, change it there too." />}>
          <Input id="k-node-name" ref={input} mono value={name} maxLength={40} spellCheck={false} autoComplete="off" onFocus={(e) => e.target.select()} onChange={(e) => (setName(e.target.value.trim()), setError(""))} />
        </Field>
      </form>
    </Dialog>
  );
}
