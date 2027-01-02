// What a node needs to have to get a replica of this service (config.placement.required,
// D514), whatever its place. It is saved with ids, and people read names.
import type { Need } from "./api";
import { withNames } from "./logic";
import { NeedsEditor } from "./NeedsEditor";
import { useKnown } from "./queries";

export function PlacementNeeds({ value, onChange, envId, disabled }: { value: unknown; onChange(v: Need[] | undefined): void; envId?: string; disabled?: boolean }) {
  const { names } = useKnown(envId);
  const required = Array.isArray(value) ? (value as Need[]) : [];
  return <NeedsEditor value={{ required: required.map((n) => withNames(n, names)) }} onChange={(v) => onChange(v.required)} scope={{ environment: envId }} wishes={false} options={[]} quiet disabled={disabled} />;
}
