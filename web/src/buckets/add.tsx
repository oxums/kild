// "Bucket" in the canvas Add picker. A bucket needs no form (name, max size and
// public read are edited on the card and in its panel), so picking it closes
// the picker and stages one right away, like Railway's one-click adds.
import { Archive } from "lucide-react";
import { canvasHandle } from "@/canvas/handle";
import { addBucket } from "./ops";

function Tile() {
  return (
    <span className="grid size-7 shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] group-data-[selected=true]:text-fg">
      <Archive size={15} aria-hidden />
    </span>
  );
}

/** The picker closes on Escape from its focused field; the same key closes it here, before staging. */
function closePicker() {
  // shortcut: the picker has no close handle for rows; when AddServiceDialog gets one, call it instead of sending Escape.
  const el = document.activeElement ?? document.body;
  el.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", code: "Escape", bubbles: true, cancelable: true }));
}

/** Rows for AddServiceDialog's type list. */
export function bucketAddRows() {
  return [
    {
      value: "type bucket",
      label: "Bucket",
      hint: "S3-compatible object storage with its own keys",
      keywords: ["bucket", "s3", "object storage", "files", "r2", "minio", "blob", "storage", "uploads"],
      icon: <Tile />,
      pick: () => {
        const envId = canvasHandle.get()?.envId;
        closePicker();
        if (envId) void addBucket(envId);
      },
    },
  ];
}
