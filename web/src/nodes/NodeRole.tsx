// What a node is for services (D356), on its own page: the region it counts
// for, and whether visitors reach it. The server's own machine has only the
// region (it always serves), and none of this while it is the only one.
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errText } from "@/traces/http";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Switch } from "@/ui/switch";
import type { Node } from "./api";
import { isPrivate, regionProblem, regionsOf, WAYS } from "./logic";
import * as ops from "./ops";

export function NodeRole({ n, all }: { n: Node; all: readonly Node[] }) {
  const spring = useSpring("snappy");
  return (
    <div className="flex flex-col gap-3">
      <Saved
        key={`region:${n.region ?? ""}`}
        id="k-node-region"
        label="Region"
        was={n.region ?? ""}
        hint="Services can ask for a number of replicas in each region. What runs already moves with its next deployment."
        check={regionProblem}
        save={(v) => ops.setRegion(n, v)}
      >
        {(p) => <AutocompleteInput {...p} mono items={regionsOf(all)} maxLength={40} placeholder="None, or a name such as eu-west" />}
      </Saved>
      {!n.server && (
        <div>
          {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
          <label className="flex min-h-8 items-start gap-3">
            <span className="min-w-0 flex-1">
              <span className="block text-xs font-medium text-fg-muted">Serves public traffic</span>
              <span className="block text-2xs leading-4 text-pretty text-fg-subtle">A router runs on it with the certificates of the names it serves, and visitors reach your services there too.</span>
            </span>
            <Switch checked={n.public} onCheckedChange={(on) => void ops.setPublic(n, on)} aria-label={`${n.name} serves public traffic`} className="mt-0.5" />
          </label>
          <AnimatePresence initial={false}>
            {n.public && (
              <motion.div key="addresses" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
                <div className="pt-3">
                  <Saved
                    key={`addresses:${(n.publicAddresses ?? []).join()}`}
                    id="k-node-public"
                    label="Public addresses"
                    was={(n.publicAddresses ?? []).join(", ")}
                    hint={
                      n.via === "http" || n.via === "tailscale"
                        ? `Where visitors reach it, for the DNS records. Needed here: it connects over ${WAYS[n.via].title}, so Kild cannot tell what its address is.`
                        : n.address && isPrivate(n.address)
                        ? `Where visitors reach it, for the DNS records. Needed here: it connects from ${n.address}, which only your own network reaches.`
                        : `Where visitors reach it, for the DNS records. Empty: ${n.address || "the address its connection comes from"}.`
                    }
                    save={(v) => ops.setAddresses(n, v.split(/[\s,]+/).filter(Boolean))}
                  >
                    {({ onChange, ...p }) => <Input {...p} mono spellCheck={false} autoComplete="off" placeholder="203.0.113.7, 2001:db8::7" onChange={(e) => onChange(e.target.value)} />}
                  </Saved>
                </div>
              </motion.div>
            )}
          </AnimatePresence>
        </div>
      )}
    </div>
  );
}

interface Control {
  id: string;
  value: string;
  "aria-invalid"?: boolean;
  onChange(v: string): void;
}

/** A field that is saved with Enter or its button, whose place is kept so the field never changes its width. */
function Saved({ id, label, was, hint, check, save, children }: { id: string; label: string; was: string; hint: string; check?(v: string): string; save(v: string): Promise<unknown>; children(p: Control): ReactNode }) {
  const [value, setValue] = useState(was);
  const [error, setError] = useState("");
  const changed = value.trim() !== was;
  const submit = async () => {
    const v = value.trim();
    const wrong = check?.(v) ?? "";
    setError(wrong);
    if (wrong || !changed) return;
    try {
      await save(v);
    } catch (e) {
      setError(errText(e));
    }
  };
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <Field label={label} htmlFor={id} hint={hint} error={error}>
        <div className="flex items-center gap-2">
          <div className="min-w-0 flex-1">{children({ id, value, "aria-invalid": !!error || undefined, onChange: (v) => (setValue(v), setError("")) })}</div>
          <Button size="sm" disabled={!changed} className={cn("transition-opacity duration-150", !changed && "opacity-0")} onClick={submit}>
            Save
          </Button>
        </div>
      </Field>
    </form>
  );
}
