// Create or duplicate a dashboard: a name and whether the project sees it.
import { useRef, useState, type ComponentProps } from "react";
import { useOpenKey } from "@/traces/parts";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Switch } from "@/ui/switch";

export function NameDialog(props: ComponentProps<typeof NameDialogBody>) {
  return <NameDialogBody key={useOpenKey(props.open)} {...props} />;
}

function NameDialogBody({
  open,
  title,
  description,
  initialName,
  initialShared = false,
  confirmLabel,
  onClose,
  onSubmit,
}: {
  open: boolean;
  title: string;
  description?: string;
  initialName: string;
  initialShared?: boolean;
  confirmLabel: string;
  onClose: () => void;
  onSubmit: (name: string, shared: boolean) => Promise<unknown>;
}) {
  const [name, setName] = useState(initialName);
  const [shared, setShared] = useState(initialShared);
  const [error, setError] = useState<string | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const submit = async () => {
    if (!name.trim()) return setError("Name the dashboard");
    try {
      await onSubmit(name.trim(), shared);
      onClose();
    } catch (err) {
      setError(errText(err));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={title}
      description={description}
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            {confirmLabel}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field label="Name" htmlFor="dash-name" error={error}>
          <Input id="dash-name" ref={input} value={name} maxLength={120} onChange={(e) => (setName(e.target.value), setError(null))} placeholder="Checkout health" />
        </Field>
        <label htmlFor="dash-shared" className="flex items-center justify-between gap-3 text-[13px]">
          <span>
            <span className="text-fg">Share with the project</span>
            <span className="block text-2xs text-fg-subtle">Everyone in the project sees it and editors may change it. Needs edit permission.</span>
          </span>
          <Switch id="dash-shared" checked={shared} onCheckedChange={setShared} />
        </label>
      </form>
    </Dialog>
  );
}
