// The top bar's assistant button: the same assistant.toggle as mod+J and the
// palette. Pressed while the panel is open.
import { Sparkles } from "lucide-react";
import { IconButton } from "@/ui/button";
import { toggleAssistant, useAssistant } from "./store";

export function AssistantButton() {
  const { open } = useAssistant();
  return <IconButton label={open ? "Close the assistant" : "Ask the assistant"} shortcut={["mod", "j"]} icon={Sparkles} aria-pressed={open} onClick={toggleAssistant} className={open ? "text-accent" : undefined} />;
}
