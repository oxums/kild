// "Connect via SSH" for a sandbox: the gateway's ssh, scp, sftp and -L
// commands with the sandbox id as the user (core/sshgw), in the Shell tab's
// SSH dialog. Opened from the header or the context menu, so the
// open state lives outside React (one dialog, mounted once by the page).
import { useSyncExternalStore } from "react";
import { SshDialog } from "@/shell-tab/SshDialog";

// The id stays after closing, so the dialog keeps its content while it animates out.
let state = { id: "", open: false };
const subs = new Set<() => void>();
const set = (next: typeof state) => {
  state = next;
  subs.forEach((f) => f());
};

/** Opens the dialog for a sandbox. */
export const openSandboxSsh = (id: string) => set({ id, open: true });

export function SandboxSshHost() {
  const s = useSyncExternalStore(
    (f) => (subs.add(f), () => void subs.delete(f)),
    () => state,
  );
  return <SshDialog open={s.open} onOpenChange={(o) => !o && set({ ...s, open: false })} resourceId={s.id} kind="sandbox" />;
}
