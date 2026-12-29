// The top bar's assistant button: the same assistant.toggle as mod+J and the
// palette. Round like the notifications bell, pressed while the panel is
// open; the panel drops down from it. A minimized chat folds back into it,
// leaving a dot (pulsing while it is still answering).
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useShortcuts } from "@/actions/registry";
import { useAppContext } from "@/app/context";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { IconButton } from "@/ui/button";
import { AgentIcon } from "./AgentIcon";
import { statusQuery, toggleAssistant, useAssistant } from "./store";

/** The panel reads this button's position to open under it. */
export const ASSISTANT_BUTTON_ID = "kild-assistant-button";

export function AssistantButton() {
  const { open, minimized, streaming } = useAssistant();
  const spring = useSpring("bouncy");
  // Loaded once for each project: the menus say why nothing can be mentioned when the assistant is off here.
  const { envId, projectId } = useAppContext();
  useQuery({ ...statusQuery({ environmentId: envId || undefined, projectId: projectId || undefined }), enabled: !!projectId, staleTime: 5 * 60_000 });
  const shown = open && !minimized;
  return (
    <span className="relative grid shrink-0">
      <IconButton
        id={ASSISTANT_BUTTON_ID}
        label={shown ? "Close the assistant" : minimized ? "Open the minimized chat" : "Ask the assistant"}
        shortcut={useShortcuts("assistant.toggle")}
        icon={AgentIcon}
        tipSide="bottom"
        aria-pressed={shown}
        onClick={toggleAssistant}
        className={cn("size-9 rounded-full text-fg-muted hover:text-fg active:scale-[0.94] [&_svg]:size-[17px]", shown && "bg-surface-3 text-fg shadow-[0_1px_0_#ffffff0d_inset]")}
      />
      <AnimatePresence>
        {open && minimized && (
          <motion.span
            key="dot"
            aria-hidden
            initial={{ scale: 0 }}
            animate={{ scale: 1 }}
            exit={{ scale: 0 }}
            transition={spring}
            className={cn("pointer-events-none absolute top-1 right-1 size-2 rounded-full bg-accent ring-2 ring-bg", streaming && "animate-pulse")}
          />
        )}
      </AnimatePresence>
    </span>
  );
}
