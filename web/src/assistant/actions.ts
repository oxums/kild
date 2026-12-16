// Assistant actions (assistant.*): one behaviour for the palette, the top
// bar button and the keyboard. Imported once by shell/actions.ts.
import { MessageSquarePlus, Sparkles } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { getAssistant, newConversation, openAssistant, toggleAssistant } from "./store";

registerActions([
  {
    id: "assistant.toggle",
    title: () => (getAssistant().open ? "Close the assistant" : "Ask the assistant"),
    group: "Assistant",
    icon: Sparkles,
    shortcut: ["mod", "j"],
    keywords: ["ai", "chat", "claude", "help", "ask", "copilot", "agent"],
    run: toggleAssistant,
  },
  {
    id: "assistant.new",
    title: "New assistant conversation",
    group: "Assistant",
    icon: MessageSquarePlus,
    keywords: ["ai", "chat", "new chat"],
    run: newConversation,
  },
  {
    id: "assistant.addDatabase",
    title: "Ask the assistant to add a database",
    group: "Assistant",
    icon: Sparkles,
    keywords: ["postgres", "mysql", "redis", "ai"],
    disabled: (c) => (c.envId ? false : "Open an environment first"),
    run: () => openAssistant("Add a Postgres database and connect it to the services that need one."),
  },
]);
