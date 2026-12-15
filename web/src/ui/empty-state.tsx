import type { LucideIcon } from "lucide-react";
import type { ReactNode } from "react";
import { settingNode } from "@/settings/SettingLink";

export function EmptyState({
  icon: Icon,
  title,
  body,
  action,
}: {
  icon?: LucideIcon;
  title: string;
  body?: ReactNode;
  action?: ReactNode;
}) {
  return (
    <div className="k-rise flex flex-col items-center justify-center gap-2 px-6 py-10 text-center">
      {Icon && (
        <div className="mb-1 grid size-10 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-pop">
          <Icon size={18} strokeWidth={1.75} />
        </div>
      )}
      <div className="font-display text-[15px] text-fg">{title}</div>
      {body && <div className="max-w-80 text-[13px] text-pretty text-fg-muted">{settingNode(body)}</div>}
      {action && <div className="mt-2">{action}</div>}
    </div>
  );
}
