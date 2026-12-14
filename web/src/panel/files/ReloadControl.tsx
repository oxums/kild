// What a file mount does when its content changes (P2b live reload,
// core/deploy/sharedfiles.go): redeploy the service (default), or rewrite the
// file in place in the running service and send it a signal or run a command,
// like Kubernetes ConfigMap volumes with a configmap-reload / Reloader hook.
import { useState } from "react";
import { RefreshCw } from "lucide-react";
import type { FileView } from "@/api/types";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { getSetting } from "@/settings/store";
import { updateFile } from "./ops";

type OnChange = NonNullable<FileView["onChange"]>;
// The signals core/api/ops_files_reload.go accepts; "" is deploy.files.reload_signal.
const SIGNALS = [
  "",
  "SIGHUP",
  "SIGUSR1",
  "SIGUSR2",
  "SIGWINCH",
  "SIGQUIT",
  "SIGINT",
  "SIGTERM",
];

const HINT: Record<OnChange, string> = {
  redeploy: "A change redeploys the service with the new content",
  signal:
    "A change rewrites the file in the running service, then signals its main process (nginx, HAProxy, Prometheus reload on SIGHUP)",
  command:
    "A change rewrites the file in the running service, then runs this command in it",
};

export function ReloadControl({
  envId,
  file,
  onError,
}: {
  envId: string;
  file: FileView;
  onError(err: string | undefined): void;
}) {
  const on: OnChange = file.onChange || "redeploy";
  const [cmd, setCmd] = useState<string | null>(null);
  const save = async (next: {
    onChange: OnChange;
    reloadSignal?: string;
    reloadCommand?: string;
  }) => onError(await updateFile(envId, file.id, next));
  const saveCmd = () => {
    if (cmd === null || cmd.trim() === (file.reloadCommand ?? ""))
      return setCmd(null);
    if (!cmd.trim())
      return onError("Type the command to run, like: nginx -s reload");
    void save({ onChange: "command", reloadCommand: cmd.trim() }).then(() =>
      setCmd(null),
    );
  };
  return (
    <div className="flex flex-col gap-2 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-6 items-center justify-between gap-2">
        <span className="flex items-center gap-1.5 text-xs font-medium text-fg-muted">
          <RefreshCw size={12} aria-hidden /> On change
        </span>
        <Segmented
          size="sm"
          aria-label="What a content change does"
          value={on}
          onChange={(v) =>
            void save(
              v === "command"
                ? {
                    onChange: v,
                    reloadCommand: file.reloadCommand || getSetting("ui.files.reload_command"),
                  }
                : {
                    onChange: v,
                    reloadSignal:
                      v === "signal" ? file.reloadSignal : undefined,
                  },
            )
          }
          items={[
            { value: "redeploy", label: "Redeploy" },
            { value: "signal", label: "Signal" },
            { value: "command", label: "Command" },
          ]}
        />
      </div>
      <p className="text-2xs text-pretty text-fg-subtle">
        {HINT[on]}. Needs deploy.files.live_reload on; otherwise it redeploys.
      </p>
      {on === "signal" && (
        <Field label="Signal">
          <Select
            aria-label="Signal"
            value={file.reloadSignal ?? ""}
            onChange={(s) =>
              void save({ onChange: "signal", reloadSignal: s || undefined })
            }
            items={SIGNALS.map((s) => ({
              value: s,
              label: s || "Default (deploy.files.reload_signal)",
            }))}
          />
        </Field>
      )}
      {on === "command" && (
        <Field
          label="Command"
          htmlFor={`k-reload-${file.id}`}
          hint="Runs in the service with sh -c; Enter saves"
        >
          <Input
            id={`k-reload-${file.id}`}
            mono
            spellCheck={false}
            maxLength={1000}
            value={cmd ?? file.reloadCommand ?? ""}
            placeholder="nginx -s reload"
            onChange={(e) => setCmd(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") saveCmd();
              if (e.key === "Escape") setCmd(null);
            }}
            onBlur={saveCmd}
          />
        </Field>
      )}
    </div>
  );
}
