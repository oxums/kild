// The screen of a virtual machine in a tab of its own (vmDisplayRoute, D396):
// the picture fills the window, and everything else is in a bar that slides
// away. Patterns: noVNC's bar with a handle and its Extra keys, Guacamole's
// Ctrl+Alt+Shift and trackpad touch, Windows' and macOS' full screen bars that
// come back at the top edge, Chrome's Keyboard Lock for full screen.
// Ctrl+Alt+Shift gives the keyboard back to the page: without it a machine
// that takes every key would be a keyboard trap (WCAG 2.1.2).
import { useQuery } from "@tanstack/react-query";
import { Camera, Command, Expand, Keyboard, KeyboardOff, LayoutDashboard, MonitorOff, MonitorX, Play, PlugZap, Power, RotateCcw, Scale, Scaling, Shrink, SquareArrowUpRight, TextCursorInput, TriangleAlert, Users } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { ApiError } from "@/api/api";
import { envQuery } from "@/api/queries";
import { vmDisplayRoute } from "@/app/router";
import { saveBlob } from "@/functions/BinaryFile";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useEnvLive } from "@/live/LiveProvider";
import { errorText } from "@/panel/ops";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { previewSetting, writeSetting } from "@/settings/screen-write";
import { resolvedSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerAtom, SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import spiceLicence from "@/vendor/spice-html5/LICENSE.txt?url";
import { useVmSetting, vmSetting } from "../config";
import { awayWhy, cannot, type Machine } from "../logic";
import { askRestart, forceOff, start, stop } from "../ops";
import { Card, Line, Overlay } from "../parts";
import { useMachine } from "../queries";
import { usePending } from "../store";
import { displayApi } from "./api";
import { COMBOS, CONSOLES, FUNCTION_KEYS, PAD, pictureName, scaleOf, SINGLE, typedInto, wantedSize, type KeyCombo, type Size } from "./logic";
import { DisplaySession, type DisplayState } from "./session";
import { TypeDialog } from "./TypeDialog";
import type { ScreenViewer } from "./viewer";

const NONE: Size = { width: 0, height: 0 };
const MOST_ZOOM = 8;
const MODIFIERS = new Set(["ControlLeft", "ControlRight", "AltLeft", "AltRight", "ShiftLeft", "ShiftRight"]);

export function VmDisplayRoute() {
  const { projectId, vmId } = vmDisplayRoute.useParams();
  return <DisplayPage key={vmId} projectId={projectId} id={vmId} />;
}

/** The address names the machine only: its environment is asked for first. */
function DisplayPage({ projectId, id }: { projectId: string; id: string }) {
  const at = useQuery({ queryKey: ["vm", "display", id], queryFn: () => displayApi.machine(id), staleTime: Infinity, retry: (n, e) => n < 2 && !(e instanceof ApiError && e.status >= 400 && e.status < 500) });
  const envId = at.data?.environmentId;
  const env = useQuery({ ...envQuery(envId ?? ""), enabled: !!envId });
  const error = at.error ?? env.error;
  if (envId && env.data) return <Screen projectId={projectId} envId={envId} id={id} />;
  return (
    <main className="relative h-dvh bg-bg">
      <Overlay id={error ? "error" : "loading"}>
        {error ? (
          <Card icon={MonitorX} title={error instanceof ApiError && error.status === 404 ? "No such machine" : "Couldn't open the screen"} text={error instanceof ApiError && error.status === 404 ? "It was deleted, or you have no access to its project. Ask whoever sent you here, or look in the dashboard." : errorText(error)}>
            {!(error instanceof ApiError && error.status === 404) && (
              <Button size="sm" icon={RotateCcw} onClick={() => (at.error ? at.refetch() : env.refetch())}>
                Try again
              </Button>
            )}
            <Button size="sm" icon={LayoutDashboard} onClick={() => location.assign("/")}>
              Dashboard
            </Button>
          </Card>
        ) : (
          <SpinnerTrace size={20} className="text-building" />
        )}
      </Overlay>
    </main>
  );
}

function useSize(ref: RefObject<HTMLElement | null>): Size {
  const [size, setSize] = useState(NONE);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const read = () => setSize({ width: el.offsetWidth, height: el.offsetHeight });
    read();
    const o = new ResizeObserver(read);
    o.observe(el);
    return () => o.disconnect();
  }, [ref]);
  return size;
}

function useFullScreen() {
  const [on, setOn] = useState(false);
  useEffect(() => {
    const read = () => setOn(!!document.fullscreenElement);
    document.addEventListener("fullscreenchange", read);
    return () => document.removeEventListener("fullscreenchange", read);
  }, []);
  const toggle = async () => {
    if (document.fullscreenElement) return document.exitFullscreen();
    try {
      // The whole page, not the picture: menus and dialogs live beside it.
      await document.documentElement.requestFullscreen({ navigationUI: "hide" });
      // Alt+Tab, Esc and the like go to the machine too, where the browser allows it (Chrome, Edge). Holding Esc still leaves.
      await (navigator as Navigator & { keyboard?: { lock?(): Promise<void> } }).keyboard?.lock?.();
    } catch {
      if (!document.fullscreenElement) toast({ title: "No full screen here", description: "The browser refused it. Allow full screen for this page, or press F11.", tone: "danger" });
    }
  };
  return { on, toggle };
}

/** What a phone's keyboard covers at the bottom of the page, in pixels. */
function useCovered(on: boolean): number {
  const [px, setPx] = useState(0);
  useEffect(() => {
    const v = window.visualViewport;
    if (!on || !v) return;
    const read = () => setPx(v.scale === 1 ? Math.max(0, Math.round(window.innerHeight - v.height)) : 0);
    read();
    v.addEventListener("resize", read);
    return () => v.removeEventListener("resize", read);
  }, [on]);
  return on ? px : 0;
}

const touchy = () => typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

function Screen({ projectId, envId, id }: { projectId: string; envId: string; id: string }) {
  const { r, q, v, m } = useMachine(envId, id);
  useEnvLive(envId);
  const pending = usePending(id);
  const name = r?.name ?? "The machine";
  const room = useRef<HTMLDivElement>(null);
  const screen = useRef<HTMLDivElement>(null);
  const still = useRef<HTMLCanvasElement>(null);
  const size = useSize(room);
  const [guest, setGuest] = useState(NONE);
  const [state, setState] = useState<DisplayState>({ phase: "idle" });
  const [session, setSession] = useState<DisplaySession | null>(null);
  const [zoom, setZoom] = useState(1);
  const [typing, setTyping] = useState(false);
  const [flash, setFlash] = useState(0);
  const [soft, setSoft] = useState(false);
  const [bar, setBar] = useState(true);
  const barRef = useRef<HTMLDivElement>(null);
  const field = useRef<HTMLTextAreaElement>(null);
  const full = useFullScreen();
  const covered = useCovered(soft);
  const reduce = useReduce();
  const fit = useVmSetting("ui.vm_display.fit");
  const follow = useVmSetting("ui.vm_display.resize");
  const minWidth = useVmSetting("ui.vm_display.min_width");
  const minHeight = useVmSetting("ui.vm_display.min_height");
  const resizeDelay = useVmSetting("ui.vm_display.resize_delay");
  const barDelay = useVmSetting("ui.vm_display.bar_delay");
  const hiddenAfter = useVmSetting("ui.vm_display.hidden_after");
  const trackpad = useVmSetting("ui.vm_display.trackpad");

  // The view follows the deployment by a moment: there is a screen once it says so too.
  const up = m.on && m.state !== "restarting" && !!v && (v.state === "running" || v.state === "starting" || v.state === "stopping");
  const boot = v?.startedAt ?? "";
  const { phase } = state;
  const open = phase === "open";
  const scale = scaleOf(guest, size, fit, zoom);

  // ------------------------------------------------------------ connection

  const zoomed = useRef<(ratio: number, x: number, y: number) => void>(() => {});
  useEffect(() => {
    const s = new DisplaySession({
      open: (how) => displayApi.open(id, how),
      viewer: (which, on) => {
        if (!screen.current || !still.current) throw new Error("The page is closed");
        return displayApi.viewer(id, which, {
          screen: screen.current,
          still: still.current,
          maxPixels: vmSetting("ui.vm_display.max_pixels"),
          trackpad: vmSetting("ui.vm_display.trackpad"),
          onSize: (width, height) => setGuest({ width, height }),
          onZoom: (ratio, x, y) => zoomed.current(ratio, x, y),
          onPan: (dx, dy) => room.current?.scrollBy(-dx, -dy),
          ...on,
        });
      },
      retry: () => vmSetting("ui.vm_display.retry"),
      change: setState,
    });
    // oxlint-disable-next-line react-hooks/set-state-in-effect -- the session lives as long as the page
    setSession(s);
    return () => {
      s.stop();
    };
  }, [id]);

  // A machine that started again has a new screen (boot).
  useEffect(() => {
    if (!session) return;
    if (up) void session.connect();
    else session.stop();
  }, [session, up, boot]);

  // A tab that nobody sees lets go after a while, and comes back with it.
  useEffect(() => {
    if (!session || !up) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const look = () => {
      clearTimeout(timer);
      if (!document.hidden) {
        if (session.state.phase === "away") void session.connect();
        return;
      }
      if (hiddenAfter > 0)
        timer = setTimeout(() => {
          const now = session.state.phase;
          if (now === "open" || now === "connecting" || now === "reconnecting") session.stop("away");
        }, hiddenAfter);
    };
    document.addEventListener("visibilitychange", look);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", look);
    };
  }, [session, up, hiddenAfter]);

  const viewer = (): ScreenViewer | undefined => session?.viewer;
  useEffect(() => {
    if (!open || !follow || !size.width || soft) return;
    const t = setTimeout(() => {
      const w = wantedSize(size, { width: minWidth, height: minHeight });
      session?.viewer?.resize(w.width, w.height);
    }, resizeDelay);
    return () => clearTimeout(t);
  }, [session, open, follow, size, soft, minWidth, minHeight, resizeDelay]);
  // Whoever opened this page came for the keyboard of the machine.
  useEffect(() => {
    if (open && !barRef.current?.contains(document.activeElement)) session?.viewer?.focus();
  }, [session, open]);

  // ------------------------------------------------------------ pinch

  const over = scale * guest.width > size.width + 1 || scale * guest.height > size.height + 1;
  useEffect(() => {
    if (open) session?.viewer?.touch({ trackpad, panning: over, focus: !soft });
  }, [session, open, trackpad, over, soft]);
  const hold = useRef<{ x: number; y: number; left: number; top: number; from: number } | null>(null);
  useEffect(() => {
    zoomed.current = (ratio, x, y) => {
      const el = room.current;
      if (!el) return;
      const next = Math.min(MOST_ZOOM, Math.max(1, zoom * ratio));
      hold.current = { x, y, left: el.scrollLeft, top: el.scrollTop, from: zoom };
      setZoom(next);
    };
  });
  // What is under the fingers stays there.
  useLayoutEffect(() => {
    const h = hold.current;
    const el = room.current;
    if (!h || !el) return;
    hold.current = null;
    const by = zoom / h.from;
    el.scrollTo((h.left + h.x) * by - h.x, (h.top + h.y) * by - h.y);
  }, [zoom]);

  // ------------------------------------------------------------ bar

  // It stays while something points at it, a menu of it is open, or there is nothing to see behind it.
  useEffect(() => {
    if (!bar || !open || barDelay <= 0) return;
    const t = setInterval(() => {
      const el = barRef.current;
      if (el?.matches(":hover, :focus-within") || el?.querySelector("[aria-expanded=true]") || document.querySelector("[role=dialog]")) return;
      setBar(false);
    }, barDelay);
    return () => clearInterval(t);
  }, [bar, open, barDelay]);
  const shown = bar || !open;

  const leave = () => {
    setBar(false);
    session?.viewer?.focus();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!MODIFIERS.has(e.code) || !(e.ctrlKey && e.altKey && e.shiftKey) || e.repeat) return;
      e.preventDefault();
      e.stopImmediatePropagation();
      session?.viewer?.release();
      if (barRef.current?.contains(document.activeElement)) return leave();
      setBar(true);
      // Not while it is inert.
      requestAnimationFrame(() => barRef.current?.querySelector<HTMLElement>("button:not(:disabled)")?.focus({ focusVisible: true } as FocusOptions));
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  });

  // ------------------------------------------------------------ actions

  const off = open ? false : "Wait for the picture";
  // What was chosen is done: the machine has the keyboard again, after the menu gave the focus back to its button.
  const back = () => void setTimeout(() => !soft && viewer()?.focus(), 50);
  const press = (k: KeyCombo) => {
    viewer()?.keys(...k.codes);
    back();
  };
  const keyItem = (k: KeyCombo): MenuEntry => ({ kind: "item", label: k.label, disabled: off, onSelect: () => press(k) });
  const keyMenu = (): MenuEntry[] => [
    ...COMBOS.map(keyItem),
    { kind: "separator" },
    { kind: "submenu", label: "Function keys", disabled: off, items: FUNCTION_KEYS.map(keyItem) },
    { kind: "submenu", label: "Text consoles", disabled: off, items: CONSOLES.map(keyItem) },
    { kind: "submenu", label: "Esc, Tab, arrows", disabled: off, items: SINGLE.map(keyItem) },
  ];
  const shoot = async () => {
    const png = await viewer()?.picture();
    if (!png) return toast({ title: "There is no picture yet", description: "Wait until the screen shows something, then take it again.", tone: "danger" });
    setFlash((n) => n + 1);
    const file = pictureName(name, new Date());
    saveBlob(png, file);
    back();
    toast({
      title: "Screenshot saved",
      description: file,
      tone: "success",
      action: typeof ClipboardItem === "undefined" ? undefined : { label: "Copy", onClick: () => void navigator.clipboard.write([new ClipboardItem({ "image/png": png })]).then(back).then(() => toast({ title: "Screenshot copied" }), () => toast({ title: "Couldn't copy it", description: "The browser refused. The file is in your downloads.", tone: "danger" })) },
    });
  };
  const toggle = (key: "ui.vm_display.fit" | "ui.vm_display.resize" | "ui.vm_display.trackpad", on: boolean) => {
    const was = resolvedSetting(key);
    previewSetting(key, on);
    void writeSetting(key, on, was);
    back();
  };
  const toggleFit = () => {
    setZoom(1);
    toggle("ui.vm_display.fit", !fit);
  };
  const power = (): MenuEntry[] => [
    m.on || m.state === "unknown"
      ? { kind: "item", label: "Shut down…", icon: Power, disabled: cannot("stop", m, pending), onSelect: () => void stop(envId, id) }
      : { kind: "item", label: "Start", icon: Play, disabled: cannot("start", m, pending), onSelect: () => void start(envId, id) },
    { kind: "item", label: "Restart…", icon: RotateCcw, disabled: cannot("restart", m, pending), onSelect: () => void askRestart(envId, id) },
    { kind: "separator" },
    { kind: "item", label: "Force off…", icon: PlugZap, danger: true, disabled: cannot("forceOff", m, pending), onSelect: () => void forceOff(envId, id) },
  ];
  const view = (): MenuEntry[] => [
    { kind: "item", label: "Fit to window", checked: fit, onSelect: toggleFit },
    { kind: "item", label: "Machine follows the window", checked: follow, disabled: open && follow && viewer()?.follows === false && "The machine needs spice-vdagent for this", onSelect: () => toggle("ui.vm_display.resize", !follow) },
    { kind: "item", label: "Touch as a trackpad", checked: trackpad, onSelect: () => toggle("ui.vm_display.trackpad", !trackpad) },
  ];
  const noFull = document.fullscreenEnabled ? false : "This browser has no full screen for pages";
  const dashboard = `/p/${encodeURIComponent(projectId)}/e/${encodeURIComponent(envId)}?sel=${encodeURIComponent(id)}&tab=console`;
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Ctrl + Alt + Del", icon: Keyboard, disabled: off, onSelect: () => press(COMBOS[0]!) },
    { kind: "submenu", label: "More keys", icon: Keyboard, disabled: off, items: keyMenu().slice(1) },
    { kind: "item", label: "Type text…", icon: TextCursorInput, disabled: off, onSelect: () => setTyping(true) },
    { kind: "item", label: "Screenshot", icon: Camera, disabled: off, onSelect: () => void shoot() },
    { kind: "separator" },
    { kind: "item", label: full.on ? "Leave full screen" : "Full screen", icon: full.on ? Shrink : Expand, disabled: noFull, onSelect: () => void full.toggle().then(back) },
    ...view(),
    { kind: "separator" },
    ...power(),
    { kind: "separator" },
    { kind: "item", label: "Open in the dashboard", icon: LayoutDashboard, onSelect: () => void window.open(dashboard, "_blank", "noopener") },
  ]);

  // A phone's keyboard reports text, not keys: what changed in a hidden field is typed.
  const queue = useRef(Promise.resolve());
  const onSoftInput = (el: HTMLTextAreaElement) => {
    const { back, text } = typedInto(el.dataset.was ?? PAD, el.value);
    if (el.value.length < PAD.length / 2 || el.value.length > 400 || el.value.endsWith("\n")) el.value = PAD;
    el.dataset.was = el.value;
    queue.current = queue.current.then(async () => {
      const to = viewer();
      for (let i = 0; i < back; i++) to?.keys("Backspace");
      if (text) await to?.type(text, vmSetting("ui.vm_display.type_delay"));
    });
  };

  useEffect(() => {
    const was = document.title;
    document.title = `${name} · Screen · Kild`;
    return () => void (document.title = was);
  }, [name]);

  const word = open ? "Connected" : phase === "reconnecting" ? "Reconnecting" : phase === "connecting" ? "Connecting" : phase === "away" ? "Paused" : up ? "Not connected" : m.label;
  const bouncy = useSpring("bouncy");
  const label = `Screen of ${name}. It takes every key; Ctrl+Alt+Shift opens the bar and gives the keyboard back`;

  return (
    // Over the picture a right click is the machine's; without one the menu is everywhere.
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also in the bar or on the card
    <main className="relative h-dvh overflow-hidden bg-canvas" data-testid="vm-display" data-keeps-keys={open ? "" : undefined} onContextMenu={open ? undefined : onContextMenu}>
      <h1 className="sr-only">Screen of {name}</h1>
      <div ref={room} className={cn("absolute inset-0 overscroll-none", over ? "overflow-auto" : "overflow-hidden")} style={{ bottom: covered }}>
        <div className="grid min-h-full min-w-full place-items-center" style={{ width: over ? Math.floor(guest.width * scale) : undefined, height: over ? Math.floor(guest.height * scale) : undefined }}>
          <div
            className={cn("relative transition-opacity duration-[calc(300ms*var(--k-dur,1))] ease-out", guest.width > 0 && !open && "opacity-45")}
            style={{ width: Math.floor(guest.width * scale), height: Math.floor(guest.height * scale) }}
          >
            <canvas ref={still} aria-hidden className="absolute inset-0 size-full object-contain" />
            <div
              ref={screen}
              id="vm-screen"
              aria-label={label}
              className="absolute top-0 left-0 origin-top-left [&_canvas]:absolute [&_canvas]:inset-0 [&_canvas]:outline-none [&_canvas]:transition-opacity [&_canvas]:duration-150"
              style={{ width: guest.width, height: guest.height, transform: `scale(${scale})` }}
            />
          </div>
        </div>
      </div>

      {flash > 0 && !reduce && <motion.div key={flash} aria-hidden initial={{ opacity: 0.55 }} animate={{ opacity: 0 }} transition={{ duration: 0.35, ease: "easeOut" }} className="pointer-events-none absolute inset-0 bg-tint" />}

      <State envId={envId} id={id} m={m} up={up} state={state} error={q.isError ? errorText(q.error) : undefined} away={awayWhy(v)} dashboard={dashboard} connect={(takeOver) => void session?.connect(takeOver)} reread={() => void q.refetch()} seen={guest.width > 0} />

      {/* The way back to the bar: the middle of the top edge, where a pointer cannot overshoot. */}
      <button
        type="button"
        aria-label="Show the bar"
        aria-expanded={shown}
        tabIndex={shown ? -1 : 0}
        onClick={() => setBar(true)}
        onPointerEnter={(e) => e.pointerType === "mouse" && e.buttons === 0 && setBar(true)}
        className={cn(
          "k-no-ring group absolute top-0 left-1/2 z-10 grid h-2 w-28 -translate-x-1/2 cursor-pointer place-items-center rounded-b-[10px] outline-none transition-[opacity,translate] duration-[calc(200ms*var(--k-dur,1))] ease-out focus-visible:shadow-[0_0_0_2px_var(--color-accent)] pointer-coarse:h-6",
          shown && "pointer-events-none -translate-y-full opacity-0",
        )}
      >
        <span className="h-1 w-9 rounded-full bg-white/80 shadow-[0_0_0_1px_#0006] transition-[width] duration-150 group-hover:w-12" />
      </button>

      <motion.div
        ref={barRef}
        role="toolbar"
        aria-label={`Screen of ${name}`}
        inert={!shown}
        initial={false}
        animate={reduce ? { opacity: shown ? 1 : 0, y: 0 } : { opacity: shown ? 1 : 0.4, y: shown ? 0 : "-140%" }}
        transition={bouncy}
        onContextMenu={open ? onContextMenu : undefined}
        // A right click takes no focus, so Esc in the menu leaves it with the machine.
        onMouseDown={(e) => e.button === 2 && e.preventDefault()}
        // Before a tooltip takes it; an open menu closes first.
        onKeyDownCapture={(e) => {
          if (e.key !== "Escape" || !open || !barRef.current?.contains(e.target as Node) || barRef.current.querySelector("[aria-expanded=true]")) return;
          e.preventDefault();
          leave();
        }}
        className="pointer-events-none absolute inset-x-0 top-2 z-10 mx-auto flex w-max max-w-[calc(100vw-16px)]"
      >
        <div className="pointer-events-auto flex min-w-0 items-center gap-0.5 rounded-full bg-surface py-1 pr-1.5 pl-3 shadow-float pointer-coarse:[&_button]:h-10">
          <span className="grid size-4 shrink-0 place-items-center [&_*]:max-h-4 [&_*]:max-w-4">{r && <ResourceIcon icon={r.icon} size={14} />}</span>
          <span className="ml-1 min-w-0 max-w-44 truncate font-display text-[13px] text-fg">{name}</span>
          <span className="mr-1.5 ml-2 flex shrink-0 items-center gap-1.5 text-2xs text-fg-subtle" aria-live="polite">
            <span aria-hidden className={cn("size-1.5 rounded-full transition-colors duration-[calc(300ms*var(--k-dur,1))]", open ? "bg-live" : phase === "connecting" || phase === "reconnecting" ? "bg-warning" : "bg-fg-subtle")} />
            {/* As wide as its longest word, so the buttons stay where they are. */}
            <span className="w-20 truncate max-sm:sr-only">{word}</span>
          </span>
          {touchy() && (
            <IconButton
              label={soft ? "Put the keyboard away" : "Keyboard"}
              icon={soft ? KeyboardOff : Keyboard}
              size="icon-sm"
              tipSide="bottom"
              disabled={!!off}
              onClick={() => (soft ? field.current?.blur() : field.current?.focus())}
            />
          )}
          <DropdownMenu align="center" entries={keyMenu} trigger={<IconButton label="Keys" icon={Command} size="icon-sm" tipSide="bottom" disabled={!!off} />} />
          <IconButton label="Type text" icon={TextCursorInput} size="icon-sm" tipSide="bottom" disabled={!!off} onClick={() => setTyping(true)} />
          <IconButton label="Screenshot" icon={Camera} size="icon-sm" tipSide="bottom" disabled={!!off} onClick={shoot} />
          <span aria-hidden className="mx-1 h-4 w-px shrink-0 bg-line max-sm:hidden" />
          <DropdownMenu align="center" entries={() => [...view(), { kind: "separator" }, { kind: "item", label: "Shown with spice-html5 (LGPL)", icon: Scale, onSelect: () => void window.open(spiceLicence, "_blank", "noopener") }]} trigger={<IconButton label="View" icon={Scaling} size="icon-sm" tipSide="bottom" />} />
          <Tip content={noFull} disabled={!noFull} side="bottom">
            <span className="inline-flex">
              <IconButton label={full.on ? "Leave full screen" : "Full screen"} icon={full.on ? Shrink : Expand} size="icon-sm" tipSide="bottom" disabled={!!noFull} onClick={() => full.toggle().then(back)} />
            </span>
          </Tip>
          <DropdownMenu align="end" entries={power} trigger={<IconButton label="Power" icon={Power} size="icon-sm" tipSide="bottom" />} />
          <IconButton label="Open in the dashboard" icon={LayoutDashboard} size="icon-sm" tipSide="bottom" onClick={() => void window.open(dashboard, "_blank", "noopener")} />
        </div>
      </motion.div>

      {/* 16px, or iOS zooms the page when it gets the focus. */}
      <textarea
        ref={field}
        aria-label={`Type in ${name}`}
        tabIndex={-1}
        defaultValue={PAD}
        autoCapitalize="off"
        autoComplete="off"
        autoCorrect="off"
        spellCheck={false}
        className="pointer-events-none fixed bottom-0 left-0 size-px resize-none text-[16px] opacity-0"
        onFocus={(e) => {
          e.target.value = PAD;
          e.target.dataset.was = PAD;
          e.target.setSelectionRange(PAD.length, PAD.length);
          setSoft(true);
        }}
        onBlur={() => setSoft(false)}
        onChange={(e) => onSoftInput(e.target)}
      />
      <TypeDialog
        open={typing}
        onOpenChange={(o) => {
          setTyping(o);
          if (!o) back();
        }}
        viewer={viewer}
      />
    </main>
  );
}

/** What is said over the last picture, and the way on. */
function State({ envId, id, m, up, state, error, away, dashboard, connect, reread, seen }: { envId: string; id: string; m: Machine; up: boolean; state: DisplayState; error?: string; away: string; dashboard: string; connect(takeOver?: boolean): void; reread(): void; seen: boolean }) {
  const { phase, problem } = state;
  let key: string = phase;
  let body: ReactNode = null;
  const inDashboard = (
    <Button size="sm" icon={SquareArrowUpRight} onClick={() => void location.assign(dashboard)}>
      Open in the dashboard
    </Button>
  );
  if (!up) {
    key = m.state;
    if (m.state === "off")
      body = (
        <Card icon={MonitorOff} title="The machine is off" text="Its disk keeps everything. It stays off until you start it.">
          <Button size="sm" variant="primary" icon={Play} onClick={() => start(envId, id)}>
            Start
          </Button>
        </Card>
      );
    else if (error)
      body = (
        <Card icon={TriangleAlert} title="Couldn't read the machine" text={error}>
          <Button size="sm" icon={RotateCcw} onClick={reread}>
            Try again
          </Button>
        </Card>
      );
    else if (m.state === "none")
      body = (
        <Card title="Not made yet" text="The machine is staged in your draft. Deploy it: then it has a screen.">
          {inDashboard}
        </Card>
      );
    else if (m.state === "failed" || m.state === "crashed")
      body = (
        <Card icon={TriangleAlert} title={m.state === "failed" ? "It could not be deployed" : "It crashed"} text="The log of its last deployment says why.">
          {inDashboard}
        </Card>
      );
    else if (m.state === "unknown")
      body = (
        <Card icon={TriangleAlert} title="The machine does not answer" text={`It may be running all the same. ${away}`}>
          <Button size="sm" icon={RotateCcw} onClick={reread}>
            Try again
          </Button>
        </Card>
      );
    else
      body = (
        <Line>
          {m.state === "stopping" ? <SpinnerClassic size={16} /> : <SpinnerTrace size={16} className="text-building" />}
          {m.state === "running" ? "Opening the screen…" : m.label}
        </Line>
      );
  } else if (phase === "idle" || phase === "connecting")
    body = (
      <Line>
        <SpinnerTrace size={16} className="text-building" />
        Opening the screen…
      </Line>
    );
  else if (phase === "reconnecting" || phase === "away")
    body = (
      <div className={cn(seen && "mt-12")}>
        <Line pill={seen}>
          <SpinnerAtom size={14} className="text-restarting" />
          Reconnecting…
        </Line>
      </div>
    );
  else if (phase === "busy" || phase === "moved")
    body = (
      <Card icon={Users} title={phase === "busy" ? (problem?.title ?? "Somebody is using this screen") : state.by ? `${state.by} took over` : "Open in another window"} text={phase === "busy" ? (problem?.text ?? "") : state.by ? "A screen goes to one person at a time. The machine runs on, and what you had open in it is still there." : "You opened this screen somewhere else, and it goes to one window at a time."}>
        <Button size="sm" variant="primary" onClick={() => connect(true)}>
          Take over
        </Button>
        <Button size="sm" icon={RotateCcw} onClick={() => connect()}>
          Look again
        </Button>
      </Card>
    );
  else if (phase === "failed")
    body = (
      <Card icon={MonitorX} title={problem?.title ?? "The screen could not be opened"} text={problem?.text ?? ""}>
        <Button size="sm" icon={RotateCcw} onClick={() => connect()}>
          Try again
        </Button>
        {inDashboard}
      </Card>
    );
  return (
    <Overlay id={key} top={up && seen && (phase === "reconnecting" || phase === "away")}>
      {body}
    </Overlay>
  );
}

