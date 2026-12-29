// Which machine something new runs on (New sandbox, New dev box). Nothing at
// all while the server is the only machine: the server then sends no nodes.
import { Field } from "@/ui/input";
import { Select } from "@/ui/select";
import type { NodeOption } from "./api";
import { pickerItems } from "./logic";

export function NodePicker({ nodes, auto = false, value, onChange, hint, oneLine }: { nodes: readonly NodeOption[] | undefined; auto?: boolean; value: string; onChange(v: string): void; hint: string; oneLine?: boolean }) {
  const items = pickerItems(nodes, auto, value);
  if (!items.length) return null;
  const off = items.find((i) => i.value === value && i.disabled);
  return (
    <Field label="Node" hint={hint} error={off && `${off.description}. Pick another node.`}>
      <Select aria-label="Node" value={value} onChange={onChange} items={items} oneLine={oneLine} />
    </Field>
  );
}
