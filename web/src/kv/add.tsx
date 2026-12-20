// "Key-value store" in the canvas Add picker. A store needs no form (its
// settings have defaults and live in its panel), so picking it closes the
// picker and stages one right away, like the queue and bucket rows.
import { KeyRound } from "lucide-react";
import { canvasHandle } from "@/canvas/handle";
import { addKV } from "./ops";

function Tile() {
  return (
    <span className="grid size-7 shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] group-data-[selected=true]:text-fg">
      <KeyRound size={15} aria-hidden />
    </span>
  );
}

/** The picker closes on Escape from its focused field; the same key closes it here, before staging. */
function closePicker() {
  // shortcut: the picker has no close handle for rows (same as queues/add.tsx); when AddServiceDialog gets one, call it instead.
  const el = document.activeElement ?? document.body;
  el.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", code: "Escape", bubbles: true, cancelable: true }));
}

/** Rows for AddServiceDialog's type list. */
export function kvAddRows() {
  return [
    {
      value: "type kv",
      label: "Key-value store",
      hint: "Keys and values with expiry, versions and namespaces, over HTTP",
      keywords: ["kv", "key-value", "key value", "cache", "store", "redis", "workers kv", "sessions", "config", "flags", "ttl", "expiry"],
      icon: <Tile />,
      pick: () => {
        const envId = canvasHandle.get()?.envId;
        closePicker();
        if (envId) void addKV(envId);
      },
    },
  ];
}
