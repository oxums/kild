// A linked value (repository, branch): shown as a connected row with Edit and
// Disconnect, like a settings "account row" on macOS. Disconnect asks first.
// Empty: an input and Connect. Right-click the row for Copy, Open, Edit and
// Disconnect.
import { Copy, ExternalLink, Pencil, Unplug } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { SchemaIcon } from "./common";

const webUrl = (v: string) => (/^[\w.-]+\.[a-z]{2,}\//i.test(v) ? `https://${v}` : /^https?:\/\//.test(v) ? v : undefined);

export function Connection({
  id,
  title,
  value,
  onChange,
  onBlur,
  icon,
  placeholder,
  disabled,
  invalid,
}: {
  id: string;
  title: string;
  value: unknown;
  onChange: (v: string | undefined) => void;
  onBlur: () => void;
  icon?: string;
  placeholder?: string;
  disabled?: boolean;
  invalid?: boolean;
}) {
  const cur = typeof value === "string" ? value : "";
  const [editing, setEditing] = useState(false);
  const [text, setText] = useState(cur);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const what = title.toLowerCase();

  const start = () => {
    setText(cur);
    setEditing(true);
  };
  const save = () => {
    const t = text.trim();
    setEditing(false);
    onBlur();
    if (t !== cur) onChange(t || undefined);
  };
  const disconnect = async () => {
    const ok = await confirm({
      title: `Disconnect ${what}?`,
      body: `“${cur}” is unlinked when you stage and deploy this change. You can connect it again later.`,
      confirmLabel: "Disconnect",
      danger: true,
    });
    if (ok) onChange(undefined);
  };
  const url = webUrl(cur);

  const showInput = editing || !cur;
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      {showInput ? (
        <motion.div
          key="edit"
          initial={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
          transition={spring}
          className="flex items-center gap-1.5"
        >
          <div className="relative min-w-0 flex-1">
            <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2">
              <SchemaIcon name={icon} size={14} />
            </span>
            <Input
              id={id}
              mono
              autoFocus={editing}
              disabled={disabled}
              spellCheck={false}
              autoComplete="off"
              aria-invalid={invalid || undefined}
              placeholder={placeholder}
              className={icon ? "pl-8" : undefined}
              value={editing ? text : ""}
              onChange={(e) => {
                setText(e.target.value);
                if (!editing) setEditing(true);
              }}
              onBlur={() => editing && cur && save()}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  save();
                } else if (e.key === "Escape" && cur) {
                  e.stopPropagation();
                  setEditing(false);
                }
              }}
            />
          </div>
          <Button size="sm" variant="secondary" disabled={disabled || !text.trim()} onMouseDown={(e) => e.preventDefault()} onClick={save}>
            {cur ? "Save" : "Connect"}
          </Button>
        </motion.div>
      ) : (
        <motion.div
          key="row"
          initial={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
          transition={spring}
          onContextMenu={(e) =>
            openContextMenu(e, [
              { kind: "item", label: `Copy ${what}`, icon: Copy, onSelect: () => void copy(cur, what) },
              { kind: "item", label: "Open", icon: ExternalLink, disabled: url ? false : "Not a web address", onSelect: () => window.open(url, "_blank", "noreferrer") },
              { kind: "separator" },
              { kind: "item", label: "Edit", icon: Pencil, disabled: disabled ? "Read only" : false, onSelect: start },
              { kind: "item", label: "Disconnect…", icon: Unplug, danger: true, disabled: disabled ? "Read only" : false, onSelect: () => void disconnect() },
            ])
          }
          className="flex h-9 items-center gap-2 rounded-sm bg-surface-2 pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]"
        >
          <SchemaIcon name={icon} size={16} />
          <span id={id} className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={cur}>
            {cur}
          </span>
          <IconButton label={`Edit ${what}`} icon={Pencil} size="icon-sm" disabled={disabled} onClick={start} />
          <Button size="xs" variant="outline" disabled={disabled} onClick={disconnect}>
            Disconnect
          </Button>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
