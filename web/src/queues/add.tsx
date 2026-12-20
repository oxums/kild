// "Queue" in the canvas Add picker. A queue needs no form (its settings have
// defaults and live in its panel), so picking it closes the picker and stages
// one right away, like the bucket row.
import { Inbox } from "lucide-react";
import { canvasHandle } from "@/canvas/handle";
import { addQueue } from "./ops";

function Tile() {
  return (
    <span className="grid size-7 shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] group-data-[selected=true]:text-fg">
      <Inbox size={15} aria-hidden />
    </span>
  );
}

/** The picker closes on Escape from its focused field; the same key closes it here, before staging. */
function closePicker() {
  // shortcut: the picker has no close handle for rows (same as buckets/add.tsx); when AddServiceDialog gets one, call it instead.
  const el = document.activeElement ?? document.body;
  el.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", code: "Escape", bubbles: true, cancelable: true }));
}

/** Rows for AddServiceDialog's type list. */
export function queueAddRows() {
  return [
    {
      value: "type queue",
      label: "Queue",
      hint: "Background jobs and messages, with retries and dead letters",
      keywords: ["queue", "jobs", "messages", "worker", "background", "sqs", "pubsub", "rabbitmq", "tasks", "events", "dead letter"],
      icon: <Tile />,
      pick: () => {
        const envId = canvasHandle.get()?.envId;
        closePicker();
        if (envId) void addQueue(envId);
      },
    },
  ];
}
