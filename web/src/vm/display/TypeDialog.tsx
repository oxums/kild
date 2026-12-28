// Paste as typing: a screen has no clipboard, so the text goes in as key
// presses (Proxmox' and VMware's "paste as keystrokes"). Says beforehand which
// characters have no key, and can be stopped, as a long text takes a while.
import { Keyboard } from "lucide-react";
import { useEffect, useId, useRef, useState } from "react";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Textarea } from "@/ui/input";
import { toast } from "@/ui/toast";
import { useVmSetting } from "../config";
import { typingTime, untypeable } from "./logic";
import type { ScreenViewer } from "./viewer";

const took = (ms: number) => (ms < 60_000 ? `${Math.max(1, Math.round(ms / 1000))} s` : `${Math.round(ms / 60_000)} min`);

export function TypeDialog({ open, onOpenChange, viewer }: { open: boolean; onOpenChange(open: boolean): void; viewer(): ScreenViewer | undefined }) {
  const delay = useVmSetting("ui.vm_display.type_delay");
  const [text, setText] = useState("");
  const [done, setDone] = useState<number | null>(null);
  const field = useRef<HTMLTextAreaElement>(null);
  const stop = useRef<AbortController>(undefined);
  const id = useId();
  const lost = untypeable(text);
  const typing = done !== null;

  useEffect(() => {
    if (open) return () => stop.current?.abort();
  }, [open]);

  const close = () => {
    stop.current?.abort();
    onOpenChange(false);
    setText("");
    setDone(null);
  };
  const type = async () => {
    const v = viewer();
    if (!v) return toast({ title: "The screen is not connected", description: "Wait until the picture is back, then type again. Your text is still here.", tone: "danger" });
    stop.current = new AbortController();
    setDone(0);
    const r = await v.type(text, delay, stop.current.signal, setDone);
    if (stop.current.signal.aborted) return setDone(null);
    if (r.aborted) {
      setDone(null);
      return toast({ title: "Typing stopped in the middle", description: "The connection to the screen broke. Look at what arrived before you type the rest.", tone: "danger" });
    }
    close();
    v.focus();
    if (r.skipped.length) toast({ title: "Some characters were left out", description: `A US keyboard has no key for ${r.skipped.slice(0, 8).join(" ")}. Put them in by hand.` });
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => (o ? onOpenChange(true) : close())}
      title="Type text"
      description="Pressed key by key, where the cursor is in the machine."
      initialFocus={field}
      footer={
        <>
          <span className="mr-auto text-2xs text-fg-subtle tabular" aria-live="polite">
            {typing ? `${done} of ${text.length}` : text.length > 200 ? `Takes about ${took(typingTime(text, delay))}` : ""}
          </span>
          <Button size="sm" className="min-w-18" onClick={typing ? () => stop.current?.abort() : close}>
            {typing ? "Stop" : "Cancel"}
          </Button>
          <Button size="sm" variant="primary" icon={Keyboard} disabled={!text || lost.length === [...text].length} pending={typing} onClick={() => void type()}>
            Type
          </Button>
        </>
      }
    >
      <label htmlFor={id} className="sr-only">
        Text to type
      </label>
      <Textarea
        id={id}
        ref={field}
        mono
        rows={5}
        spellCheck={false}
        value={text}
        readOnly={typing}
        placeholder="Paste or write here…"
        className="max-h-[40vh]"
        aria-describedby={`${id}-hint`}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey) || typing || !text) return;
          e.preventDefault();
          void type();
        }}
      />
      {/* Always two lines, so nothing moves while you type. */}
      <p id={`${id}-hint`} className="mt-2 min-h-8 text-2xs text-pretty text-fg-subtle">
        {lost.length ? (
          <span className="text-warning">
            Left out, as a US keyboard has no key for them: <span className="font-mono">{lost.slice(0, 12).join(" ")}</span>
            {lost.length > 12 && ` and ${lost.length - 12} more`}
          </span>
        ) : (
          "The machine must have a US keyboard layout set for signs to come out right. A line break presses Enter."
        )}
      </p>
    </Dialog>
  );
}
