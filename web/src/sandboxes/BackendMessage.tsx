// What a backend answered, under a line of ours: its prose, and each command
// it quotes on its own line with a copy button (logic.ts messageParts).
import { CommandLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { messageParts } from "./logic";

export function BackendMessage({ lead, text }: { lead: string; text: string }) {
  return (
    <div className="flex flex-col gap-2">
      <p>{lead}</p>
      {messageParts(text).map((p, i) =>
        p.command ? (
          <CommandLine key={i} command={p.text} />
        ) : (
          <p key={i} className="text-xs text-pretty select-text">
            <SettingText text={p.text} />
          </p>
        ),
      )}
    </div>
  );
}
