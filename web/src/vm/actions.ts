// Machine actions (canvas.addVM, vm.*), registered once at import. The card's
// context menu, the panel and the palette all run these, so every surface does
// the same thing (docs/12-ui-ux.md principle 2).
import { Camera, DatabaseBackup, Monitor, MonitorUp, Play, PlugZap, Power, RotateCcw, SquareTerminal, Terminal } from "lucide-react";
import { registerActions, type Action, type ActionCtx } from "@/actions/registry";
import { canvasHandle } from "@/canvas/handle";
import { copyText, resourceOf } from "@/canvas/ops";
import { cannot, machineOf, type PowerAction } from "./logic";
import { consoleCommand, copyAddress, forceOff, newSnapshot, openDisplay, openVM, restart, sshCommand, start, stop } from "./ops";
import { vmOf } from "./queries";
import { pendingOf } from "./store";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const id = (c: ActionCtx) => c.targets[0] ?? "";
const res = (c: ActionCtx) => (c.targets.length === 1 ? resourceOf(env(c), id(c)) : undefined);
const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvasHandle.get() ? "Open the canvas first" : false);
const isVM = (c: ActionCtx) => res(c)?.kind === "vm";
const needVM = (c: ActionCtx) => needCanvas(c) || (isVM(c) ? false : "Select a virtual machine first");
const can = (action: PowerAction) => (c: ActionCtx) => needVM(c) || cannot(action, machineOf(res(c)?.status, vmOf(id(c)), pendingOf(id(c))), pendingOf(id(c)));

const vm = (a: Omit<Action, "group" | "when">): Action => ({ group: "Virtual machine", when: isVM, disabled: needVM, ...a });

const actions: Action[] = [
  { id: "canvas.addVM", title: "Add virtual machine…", group: "Canvas", icon: Monitor, keywords: ["vm", "server", "debian", "ubuntu", "linux", "incus", "kvm", "new"], disabled: needCanvas, run: () => canvasHandle.get()?.openAdd("vm") },
  vm({ id: "vm.console", title: "Open console", icon: SquareTerminal, keywords: ["terminal", "shell", "serial", "login"], run: (c) => openVM(id(c)) }),
  vm({
    id: "vm.display",
    title: "Open display",
    icon: MonitorUp,
    keywords: ["screen", "monitor", "desktop", "graphics", "vga", "spice", "vnc", "mouse"],
    disabled: (c) => needVM(c) || (res(c)?.status ? false : "Deploy it first: then it has a screen"),
    run: (c) => openDisplay(env(c), id(c)),
  }),
  vm({ id: "vm.start", title: "Start", icon: Play, keywords: ["power on", "boot", "turn on"], disabled: can("start"), run: (c) => start(env(c), id(c)) }),
  vm({ id: "vm.stop", title: "Stop…", icon: Power, keywords: ["shut down", "shutdown", "power off", "turn off"], disabled: can("stop"), run: (c) => stop(env(c), id(c)) }),
  vm({ id: "vm.restart", title: "Restart", icon: RotateCcw, keywords: ["reboot"], disabled: can("restart"), run: (c) => restart(env(c), id(c)) }),
  vm({ id: "vm.snapshot", title: "Take a snapshot…", icon: Camera, keywords: ["checkpoint", "save", "before"], disabled: can("snapshot"), run: (c) => newSnapshot(id(c)) }),
  vm({ id: "vm.snapshots", title: "Snapshots", icon: Camera, keywords: ["restore", "go back"], run: (c) => openVM(id(c), "snapshots") }),
  vm({ id: "vm.backups", title: "Backups", icon: DatabaseBackup, run: (c) => openVM(id(c), "backups") }),
  vm({ id: "vm.copyAddress", title: "Copy address", icon: Monitor, keywords: ["ip"], disabled: (c) => needVM(c) || (vmOf(id(c))?.address ? false : "It has no address yet"), run: (c) => copyAddress(id(c)) }),
  vm({ id: "vm.copySsh", title: "Copy SSH command", icon: Terminal, keywords: ["ssh", "sign in"], run: (c) => copyText(sshCommand(env(c), id(c)), "SSH command") }),
  vm({ id: "vm.copyConsole", title: "Copy console command", icon: Terminal, keywords: ["kild vm console"], run: (c) => copyText(consoleCommand(env(c), id(c)), "console command") }),
  vm({ id: "vm.forceOff", title: "Force off…", icon: PlugZap, danger: true, keywords: ["power", "kill", "pull the plug", "hard stop"], disabled: can("forceOff"), run: (c) => forceOff(env(c), id(c)) }),
];

registerActions(actions);
