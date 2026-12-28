"use strict";
/*
   Copyright (C) 2012 by Jeremy P. White <jwhite@codeweavers.com>

   This file is part of spice-html5.

   spice-html5 is free software: you can redistribute it and/or modify
   it under the terms of the GNU Lesser General Public License as published by
   the Free Software Foundation, either version 3 of the License, or
   (at your option) any later version.

   spice-html5 is distributed in the hope that it will be useful,
   but WITHOUT ANY WARRANTY; without even the implied warranty of
   MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
   GNU Lesser General Public License for more details.

   You should have received a copy of the GNU Lesser General Public License
   along with spice-html5.  If not, see <http://www.gnu.org/licenses/>.
*/

import * as Messages from './spicemsg.js';
import { Constants } from './enums.js';
import { KeyNames } from './atKeynames.js';
import { SpiceConn } from './spiceconn.js';
import { DEBUG } from './utils.js';
import { code_to_scancode } from './code_to_scancode.js';

/*----------------------------------------------------------------------------
 ** Modifier Keystates
 **     These need to be tracked because focus in and out can get the keyboard
 **     out of sync.
 **------------------------------------------------------------------------*/
var Shift_state = -1;
var Ctrl_state = -1;
var Alt_state = -1;
var Meta_state = -1;

/* Extended (0xE0-prefixed) scancodes for the Meta/Super keys, matching
   the values in the scancode maps (utils.js / code_to_scancode.js). */
var META_L_SCAN = 0xE0 | (0x5B << 8);
var META_R_SCAN = 0xE0 | (0x5C << 8);

/*----------------------------------------------------------------------------
**  SpiceInputsConn
**      Drive the Spice Inputs channel (e.g. mouse + keyboard)
**--------------------------------------------------------------------------*/
function SpiceInputsConn()
{
    SpiceConn.apply(this, arguments);

    this.mousex = undefined;
    this.mousey = undefined;
    this.buttons_state = 0;
    this.waiting_for_ack = 0;
    this.lock_pending = {};
    this.meta_held = {};
    this.paste_key = null;

    /* Modifier tracking is module state; a page that tears down one
       connection and creates another must not inherit the previous
       session's held keys. */
    Shift_state = Ctrl_state = Alt_state = Meta_state = -1;
}

SpiceInputsConn.prototype = Object.create(SpiceConn.prototype);
SpiceInputsConn.prototype.cleanup = function()
{
    cancel_motion_flush(this);
    this.pending_motion = undefined;
    SpiceConn.prototype.cleanup.call(this);
}
SpiceInputsConn.prototype.process_channel_message = function(msg)
{
    if (msg.type == Constants.SPICE_MSG_INPUTS_INIT)
    {
        var inputs_init = new Messages.SpiceMsgInputsInit(msg.data);
        this.keyboard_modifiers = inputs_init.keyboard_modifiers;
        DEBUG > 1 && console.log("MsgInputsInit - modifier " + this.keyboard_modifiers);
        report_modifiers(this);
        return true;
    }
    if (msg.type == Constants.SPICE_MSG_INPUTS_KEY_MODIFIERS)
    {
        var key = new Messages.SpiceMsgInputsKeyModifiers(msg.data);
        this.keyboard_modifiers = key.keyboard_modifiers;
        DEBUG > 1 && console.log("MsgInputsKeyModifiers - modifier " + this.keyboard_modifiers);
        report_modifiers(this);
        return true;
    }
    if (msg.type == Constants.SPICE_MSG_INPUTS_MOUSE_MOTION_ACK)
    {
        DEBUG > 1 && console.log("mouse motion ack");
        this.waiting_for_ack -= Constants.SPICE_INPUT_MOTION_ACK_BUNCH;
        if (this.pending_motion && this.parent)
            flush_motion(this.parent);
        return true;
    }
    return false;
}



/* Motion is sent at most once per animation frame: the first event of a
   burst goes at once, later events in the same frame replace each other,
   and the frame sends the newest. While the server is behind on acks
   the newest position waits for the next ack instead of being dropped,
   so the pointer always ends where the mouse did; before, a burst that
   filled the window lost its last positions until the mouse moved
   again. coalesce_motion: false on the connection keeps the old
   one-send-per-event behaviour. */
var MOTION_FALLBACK_MS = 50;

function handle_mousemove(e)
{
    var sc = this.sc;
    release_vanished_buttons(sc, e.buttons);
    pointer_move(sc, e.offsetX, e.offsetY);

    if (sc && sc.cursor && sc.cursor.spice_simulated_cursor)
    {
        /* The image sits inside the screen element, so it is placed in
           that element's own coordinates: the pointer's position within
           its box, undone for any CSS scale on it.  Page coordinates put
           it off by the screen's offset, and by the scale, on any page
           that does not draw the screen at the top-left corner. */
        var sim = sc.cursor.spice_simulated_cursor;
        var screen = sim.spice_screen;
        var rect = screen.getBoundingClientRect();
        var scale_x = screen.offsetWidth ? rect.width / screen.offsetWidth : 1;
        var scale_y = screen.offsetHeight ? rect.height / screen.offsetHeight : 1;
        sim.style.display = 'block';
        sim.style.left = (e.clientX - rect.left) / scale_x - sim.spice_hot_x + 'px';
        sim.style.top = (e.clientY - rect.top) / scale_y - sim.spice_hot_y + 'px';
        e.preventDefault();
    }

}

/* The pointer is at x, y on the screen element, whatever moved it. */
function pointer_move(sc, x, y)
{
    if (! (sc && sc.inputs && sc.inputs.state === "ready"))
        return;
    var inputs = sc.inputs;
    if (sc.coalesce_motion === false)
    {
        if (! send_motion(sc, x, y))
            DEBUG > 0 && sc.log_info("Discarding mouse motion");
        return;
    }
    inputs.pending_motion = { x: x, y: y };
    if (inputs.motion_frame === undefined)
    {
        /* Leading edge: nothing in this frame yet, so send now and
           let the frame pick up whatever follows. */
        if (send_motion(sc, x, y))
            inputs.pending_motion = undefined;
        schedule_motion_flush(sc);
    }
}

/* One position or motion message, if the ack window allows it. Only
   build the message once it is known to go: mousemove can fire hundreds
   of times a second. */
function send_motion(sc, x, y)
{
    var inputs = sc.inputs;
    if (inputs.waiting_for_ack >= (2 * Constants.SPICE_INPUT_MOTION_ACK_BUNCH))
        return false;
    var msg = new Messages.SpiceMiniData();
    var move;
    if (sc.mouse_mode == Constants.SPICE_MOUSE_MODE_CLIENT)
    {
        move = new Messages.SpiceMsgcMousePosition(x, y, inputs.buttons_state);
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_POSITION, move);
    }
    else
    {
        /* Relative to where the pointer last was, which the cursor
           channel moves when the server warps it. */
        var dx = inputs.mousex !== undefined ? x - inputs.mousex : 0;
        var dy = inputs.mousey !== undefined ? y - inputs.mousey : 0;
        move = new Messages.SpiceMsgcMouseMotion(dx, dy, inputs.buttons_state);
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_MOTION, move);
    }
    inputs.mousex = x;
    inputs.mousey = y;
    inputs.send_msg(msg);
    inputs.waiting_for_ack++;
    return true;
}

/* A timer stands in for the frame in a hidden tab. */
function schedule_motion_flush(sc)
{
    var inputs = sc.inputs;
    if (inputs.motion_frame !== undefined)
        return;
    inputs.motion_frame = window.requestAnimationFrame(function() { flush_motion(sc); });
    inputs.motion_timer = window.setTimeout(function() { flush_motion(sc); }, MOTION_FALLBACK_MS);
}

function cancel_motion_flush(inputs)
{
    if (inputs.motion_frame !== undefined)
        window.cancelAnimationFrame(inputs.motion_frame);
    if (inputs.motion_timer !== undefined)
        window.clearTimeout(inputs.motion_timer);
    inputs.motion_frame = undefined;
    inputs.motion_timer = undefined;
}

function flush_motion(sc)
{
    var inputs = sc.inputs;
    if (! inputs)
        return;
    cancel_motion_flush(inputs);
    if (! inputs.pending_motion || inputs.state !== "ready")
    {
        inputs.pending_motion = undefined;
        return;
    }
    /* Left pending when the window is full: the ack handler retries. */
    if (send_motion(sc, inputs.pending_motion.x, inputs.pending_motion.y))
        inputs.pending_motion = undefined;
}

/* A button event applies to where the pointer is now, so a position
   still parked by the coalescer goes first; otherwise the guest would
   press or release at the previous frame's position. */
function handle_mousedown(e)
{
    if (this.sc)
        flush_motion(this.sc);
    send_press(this.sc, e.button + 1, 1 << e.button);

    e.preventDefault();
}

function send_press(sc, button, buttons_state)
{
    var press = new Messages.SpiceMsgcMousePress(button, buttons_state);
    if (sc && sc.inputs)
        sc.inputs.buttons_state = buttons_state;
    var msg = new Messages.SpiceMiniData();
    msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_PRESS, press);
    if (sc && sc.inputs && sc.inputs.state === "ready")
        sc.inputs.send_msg(msg);
}

function handle_contextmenu(e)
{
    e.preventDefault();
    return false;
}

/* The buttons a DOM event says are down, as a SPICE mask. The two
   disagree on the order: DOM numbers them left, middle, right, and its
   buttons bitmap is left, right, middle. */
var DOM_BUTTONS_TO_SPICE = [
    [1, Constants.SPICE_MOUSE_BUTTON_MASK_LEFT],
    [2, Constants.SPICE_MOUSE_BUTTON_MASK_RIGHT],
    [4, Constants.SPICE_MOUSE_BUTTON_MASK_MIDDLE],
];

function spice_buttons(dom_buttons)
{
    var mask = 0;
    for (var i = 0; i < DOM_BUTTONS_TO_SPICE.length; i++)
        if (dom_buttons & DOM_BUTTONS_TO_SPICE[i][0])
            mask |= DOM_BUTTONS_TO_SPICE[i][1];
    return mask;
}

var SPICE_BUTTON_OF_MASK = [
    [Constants.SPICE_MOUSE_BUTTON_MASK_LEFT, Constants.SPICE_MOUSE_BUTTON_LEFT],
    [Constants.SPICE_MOUSE_BUTTON_MASK_MIDDLE, Constants.SPICE_MOUSE_BUTTON_MIDDLE],
    [Constants.SPICE_MOUSE_BUTTON_MASK_RIGHT, Constants.SPICE_MOUSE_BUTTON_RIGHT],
];

/* One release, from wherever the news arrived. */
function send_release(sc, button, buttons_state)
{
    var release = new Messages.SpiceMsgcMouseRelease(button, buttons_state);
    if (sc && sc.inputs)
        sc.inputs.buttons_state = buttons_state;
    var msg = new Messages.SpiceMiniData();
    msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_RELEASE, release);
    if (sc && sc.inputs && sc.inputs.state === "ready")
        sc.inputs.send_msg(msg);
}

/* A button can go up where this page never hears of it: over another
   element, outside the window, or in another application entirely. The
   guest would hold it down for good, turning every later move into a
   drag. Any event that carries a buttons bitmap is a chance to notice
   and let go of what is no longer held. */
function release_vanished_buttons(sc, dom_buttons)
{
    if (! sc || ! sc.inputs)
        return;
    var held = sc.inputs.buttons_state;
    var still = spice_buttons(dom_buttons);
    var gone = held & ~still;
    if (! gone)
        return;
    for (var i = 0; i < SPICE_BUTTON_OF_MASK.length; i++)
    {
        var mask = SPICE_BUTTON_OF_MASK[i][0];
        if (gone & mask)
        {
            held &= ~mask;
            send_release(sc, SPICE_BUTTON_OF_MASK[i][1], held);
        }
    }
}

/* Bound to the document, so a release outside the screen element still
   reaches the guest; the element's own listener is gone. */
function handle_document_mouseup(e)
{
    release_vanished_buttons(this.sc, e.buttons);
}

function handle_mouseup(e)
{
    if (this.sc)
        flush_motion(this.sc);
    /* The event names the button that went up; its bitmap names the ones
       still down, which is also how a release missed elsewhere is caught. */
    send_release(this.sc, e.button + 1, spice_buttons(e.buttons));

    e.preventDefault();
}

function handle_mousewheel(e)
{
    pointer_wheel(this.sc, e.deltaY < 0);

    e.preventDefault();
}

/* One notch of the wheel, which SPICE carries as a button. */
function pointer_wheel(sc, up)
{
    if (sc)
        flush_motion(sc);
    var press = new Messages.SpiceMsgcMousePress;
    var release = new Messages.SpiceMsgcMouseRelease;
    press.button = release.button = up ? Constants.SPICE_MOUSE_BUTTON_UP : Constants.SPICE_MOUSE_BUTTON_DOWN;
    press.buttons_state = 0;
    release.buttons_state = 0;

    var msg = new Messages.SpiceMiniData();
    msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_PRESS, press);
    if (sc && sc.inputs && sc.inputs.state === "ready")
        sc.inputs.send_msg(msg);

    msg.build_msg(Constants.SPICE_MSGC_INPUTS_MOUSE_RELEASE, release);
    if (sc && sc.inputs && sc.inputs.state === "ready")
        sc.inputs.send_msg(msg);
}

/* A button going down or up with no DOM mouse event behind it, as a touch
   gesture produces. button is a SPICE_MOUSE_BUTTON_*. */
function button_mask(button)
{
    for (var i = 0; i < SPICE_BUTTON_OF_MASK.length; i++)
        if (SPICE_BUTTON_OF_MASK[i][1] === button)
            return SPICE_BUTTON_OF_MASK[i][0];
    return 0;
}

function pointer_press(sc, button)
{
    if (! (sc && sc.inputs))
        return;
    flush_motion(sc);
    send_press(sc, button, sc.inputs.buttons_state | button_mask(button));
}

function pointer_release(sc, button)
{
    if (! (sc && sc.inputs))
        return;
    flush_motion(sc);
    send_release(sc, button, sc.inputs.buttons_state & ~button_mask(button));
}

/* The shortcut goes by the letter the layout gives the key.  Under a
   layout with no Latin letters it goes by the key's position. */
function is_paste_key(e)
{
    var is_v = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() === "v" : e.code === "KeyV";
    return is_v && (e.ctrlKey || e.metaKey) && ! e.altKey;
}

/* Ctrl+C or Ctrl+X, which a guest takes as its copy. */
function is_copy_key(e)
{
    return e.ctrlKey && ! e.altKey && ! e.metaKey && /^[cx]$/i.test(e.key);
}

function handle_keydown(e)
{
    var key = new Messages.SpiceMsgcKeyDown(e)
    var msg = new Messages.SpiceMiniData();
    check_and_update_modifiers(e, key.code, this.sc);
    sync_lock_keys(e, this.sc);
    /* On a Mac Cmd+V hands the clipboard to the agent.  Sending Super+V
       too can type a literal v before the owner pastes with Ctrl+V. */
    if (inputs_live(this.sc))
    {
        var inputs = this.sc.inputs;
        /* A fresh press replaces the keyup macOS can omit under Cmd. */
        if (inputs.paste_key === e.code)
        {
            if (e.repeat)
                return;
            inputs.paste_key = null;
        }
        if (! e.repeat && e.metaKey && ! e.ctrlKey && is_paste_key(e) && apple_keyboard())
        {
            inputs.paste_key = e.code;
            return;
        }
    }
    if (e.metaKey && ! /^(Meta|Shift|Control|Alt)/.test(e.code) && inputs_live(this.sc))
        this.sc.inputs.meta_held[e.code] = e;
    msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_DOWN, key);
    if (this.sc && this.sc.inputs && this.sc.inputs.state === "ready")
        this.sc.inputs.send_msg(msg);

    /* The browser fires its paste event, which carries the clipboard to the
       guest (see handle_browser_paste), only if this key is left to it. */
    if (! is_paste_key(e))
        e.preventDefault();
    if (is_copy_key(e) && inputs_live(this.sc))
        this.sc.handle_copy_key();
}

function is_meta_key(e)
{
    return e.code === "MetaLeft" || e.code === "MetaRight";
}

/* macOS browsers report no keyup for a key let go while Cmd is down, and
   the guest would go on repeating it: Cmd going up lets go of them all.
   Modifiers do get their keyup, and may still be down. */
function release_meta_held(sc)
{
    var held = sc.inputs.meta_held;
    sc.inputs.meta_held = {};
    for (var code in held)
    {
        var msg = new Messages.SpiceMiniData();
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_UP, new Messages.SpiceMsgcKeyUp(held[code]));
        sc.inputs.send_msg(msg);
    }
}

function handle_keyup(e)
{
    if (inputs_live(this.sc))
    {
        delete this.sc.inputs.meta_held[e.code];
        if (is_meta_key(e))
            release_meta_held(this.sc);
    }
    var key = new Messages.SpiceMsgcKeyUp(e)
    var msg = new Messages.SpiceMiniData();
    check_and_update_modifiers(e, key.code, this.sc);
    if (inputs_live(this.sc) && this.sc.inputs.paste_key === e.code)
    {
        this.sc.inputs.paste_key = null;
        e.preventDefault();
        return;
    }
    msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_UP, key);
    if (this.sc && this.sc.inputs && this.sc.inputs.state === "ready")
        this.sc.inputs.send_msg(msg);

    e.preventDefault();
}

function sendCtrlAltDel(sc)
{
    if (sc && sc.inputs && sc.inputs.state === "ready"){
        var key = new Messages.SpiceMsgcKeyDown();
        var msg = new Messages.SpiceMiniData();

        update_modifier(true, KeyNames.KEY_LCtrl, sc);
        update_modifier(true, KeyNames.KEY_Alt, sc);

        key.code = KeyNames.KEY_KP_Decimal;
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_DOWN, key);
        sc.inputs.send_msg(msg);
        /* The server forwards scancode bytes verbatim, so the release must
           carry the break bit itself, as keycode_to_end_scan does. */
        key.code = 0x80 | KeyNames.KEY_KP_Decimal;
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_UP, key);
        sc.inputs.send_msg(msg);

        /* Release unless the key is positively known to be held: the state
           starts as the -1 sentinel (no key seen yet), and -1 == false is
           false, so testing against false left the synthetic Ctrl+Alt held
           in the guest whenever this ran before the first real keydown. */
        if(Ctrl_state !== true) update_modifier(false, KeyNames.KEY_LCtrl, sc);
        if(Alt_state !== true) update_modifier(false, KeyNames.KEY_Alt, sc);
    }
}

/* The guest's lock-key state, as the server last reported it.  A press
   on its way stays pending until a report shows its effect, or comes after
   the time a press is given: with two lock keys in flight, the first
   report shows only one of them. */
function report_modifiers(inputs)
{
    for (var i = 0; i < LOCK_KEYS.length; i++)
    {
        var pending = inputs.lock_pending[LOCK_KEYS[i].name];
        if (pending && (pending.until <= Date.now() ||
                        pending.want === !!(inputs.keyboard_modifiers & LOCK_KEYS[i].flag)))
            delete inputs.lock_pending[LOCK_KEYS[i].name];
    }
    var cb = inputs.parent !== undefined ? inputs.parent.onmodifiers : undefined;
    if (cb === undefined)
        return;
    var m = inputs.keyboard_modifiers;
    cb({ scroll_lock: !!(m & Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_SCROLL_LOCK),
         num_lock: !!(m & Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_NUM_LOCK),
         caps_lock: !!(m & Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_CAPS_LOCK),
         raw: m }, inputs.parent);
}

var LOCK_KEYS = [
    { name: "NumLock", flag: Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_NUM_LOCK, code: KeyNames.KEY_NumLock },
    { name: "CapsLock", flag: Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_CAPS_LOCK, code: KeyNames.KEY_CapsLock },
    { name: "ScrollLock", flag: Constants.SPICE_KEYBOARD_MODIFIER_FLAGS_SCROLL_LOCK, code: KeyNames.KEY_ScrollLock },
];
/* How long a press of a lock key is given to show in the server's
   report. */
var LOCK_SYNC_SETTLE_MS = 2000;

/* Before a keystroke goes to the guest, bring the guest's lock keys
   into line with the browser's where the two are known to differ.
   Opt-in: a lock key set inside the guest by other means would
   otherwise be undone at the next keystroke.  A lock key itself is
   only noted: it toggles both sides, but the guest's report of that can
   arrive after the next keystroke. */
function sync_lock_keys(e, sc)
{
    if (! sc || ! sc.sync_lock_keys || ! inputs_live(sc))
        return;
    var inputs = sc.inputs;
    if (inputs.keyboard_modifiers === undefined || typeof e.getModifierState != "function")
        return;
    var i, lock, pending;
    var now = Date.now();
    for (i = 0; i < LOCK_KEYS.length; i++)
    {
        lock = LOCK_KEYS[i];
        if (e.code !== lock.name)
            continue;
        if (! e.repeat)
        {
            pending = inputs.lock_pending[lock.name];
            inputs.lock_pending[lock.name] = {
                want: pending && pending.until > now ? ! pending.want : ! (inputs.keyboard_modifiers & lock.flag),
                until: now + LOCK_SYNC_SETTLE_MS };
        }
        return;
    }
    for (i = 0; i < LOCK_KEYS.length; i++)
    {
        lock = LOCK_KEYS[i];
        var want = e.getModifierState(lock.name);
        if (lock.name === "NumLock" && apple_keyboard())
        {
            /* Such a keypad always types digits and the browser always
               reports Num Lock off, so that report says nothing: leave
               the guest alone until the keypad is used, then make sure
               it types digits there too. */
            if ((e.code || "").indexOf("Numpad") !== 0)
                continue;
            want = true;
        }
        var have = !!(inputs.keyboard_modifiers & lock.flag);
        pending = inputs.lock_pending[lock.name];
        if (pending && pending.until > now)
            continue;
        if (want === have)
        {
            delete inputs.lock_pending[lock.name];
            continue;
        }
        /* A guest that ignores the key, or uses it for something else,
           never reports a change: it gets one press, not one after another. */
        if (pending && pending.synced && pending.want === want)
            continue;
        inputs.lock_pending[lock.name] = { want: want, until: now + LOCK_SYNC_SETTLE_MS, synced: true };
        send_scancode(sc, lock.code, true);
        window.setTimeout(release_lock_key, KEY_HOLD_MS, sc, lock.code);
    }
}

/* Apple keyboards have no Num Lock; read at call time, not load time. */
function apple_keyboard()
{
    return /Mac|iPhone|iPad|iPod/.test(navigator.platform || "");
}

function release_lock_key(sc, code)
{
    if (inputs_live(sc))
        send_scancode(sc, code, false);
}

function update_modifier(state, code, sc)
{
    var msg = new Messages.SpiceMiniData();
    if (!state)
    {
        var key = new Messages.SpiceMsgcKeyUp()
        /* Extended (two-byte) scancodes carry the break bit in their second
           byte, as keycode_to_end_scan does; 0x80 would land in the 0xE0
           prefix and corrupt it. */
        key.code = code < 0x100 ? (0x80|code) : (0x8000|code);
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_UP, key);
    }
    else
    {
        var key = new Messages.SpiceMsgcKeyDown()
        key.code = code;
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_DOWN, key);
    }

    sc.inputs.send_msg(msg);
}

function check_and_update_modifiers(e, code, sc)
{
    if (Shift_state === -1)
    {
        Shift_state = e.shiftKey;
        Ctrl_state = e.ctrlKey;
        Alt_state = e.altKey;
        Meta_state = e.metaKey;
    }

    if (code === KeyNames.KEY_ShiftL)
        Shift_state = true;
    else if (code === KeyNames.KEY_Alt)
        Alt_state = true;
    else if (code === KeyNames.KEY_LCtrl)
        Ctrl_state = true;
    else if (code === META_L_SCAN || code === META_R_SCAN)
        Meta_state = true;
    else if (code === (0x80|KeyNames.KEY_ShiftL))
        Shift_state = false;
    else if (code === (0x80|KeyNames.KEY_Alt))
        Alt_state = false;
    else if (code === (0x80|KeyNames.KEY_LCtrl))
        Ctrl_state = false;
    else if (code === (0x8000|META_L_SCAN) || code === (0x8000|META_R_SCAN))
        Meta_state = false;

    if (sc && sc.inputs && sc.inputs.state === "ready")
    {
        if (Shift_state != e.shiftKey)
        {
            console.log("Shift state out of sync");
            update_modifier(e.shiftKey, KeyNames.KEY_ShiftL, sc);
            Shift_state = e.shiftKey;
        }
        if (Alt_state != e.altKey)
        {
            console.log("Alt state out of sync");
            update_modifier(e.altKey, KeyNames.KEY_Alt, sc);
            Alt_state = e.altKey;
        }
        if (Ctrl_state != e.ctrlKey)
        {
            console.log("Ctrl state out of sync");
            update_modifier(e.ctrlKey, KeyNames.KEY_LCtrl, sc);
            Ctrl_state = e.ctrlKey;
        }
        if (Meta_state != e.metaKey)
        {
            console.log("Meta state out of sync");
            update_modifier(e.metaKey, META_L_SCAN, sc);
            Meta_state = e.metaKey;
        }
    }
}

/*----------------------------------------------------------------------------
**  typeText
**      Deliver a string to the guest as synthetic keystrokes on the inputs
**  channel. The inputs channel speaks PC scancodes — positions on a physical
**  keyboard, not characters — so this maps each character to the key that
**  produces it on a US layout. A guest configured for another keymap will
**  type different characters, and anything a US layout cannot produce with
**  at most Shift (AltGr combinations, dead keys, non-ASCII) cannot be
**  expressed at all; such characters are skipped and reported back.
**--------------------------------------------------------------------------*/

/* character → [KeyboardEvent.code, needs-shift] on a US layout. */
var US_TYPEABLE = (function ()
{
    var map = {};
    var i;

    var letters = "abcdefghijklmnopqrstuvwxyz";
    for (i = 0; i < letters.length; i++)
    {
        var code = "Key" + letters[i].toUpperCase();
        map[letters[i]] = [code, false];
        map[letters[i].toUpperCase()] = [code, true];
    }

    var digits = "1234567890";
    var shifted_digits = "!@#$%^&*()";
    for (i = 0; i < digits.length; i++)
    {
        map[digits[i]] = ["Digit" + digits[i], false];
        map[shifted_digits[i]] = ["Digit" + digits[i], true];
    }

    var punctuation = [
        ["-", "_", "Minus"],
        ["=", "+", "Equal"],
        ["[", "{", "BracketLeft"],
        ["]", "}", "BracketRight"],
        ["\\", "|", "Backslash"],
        [";", ":", "Semicolon"],
        ["'", "\"", "Quote"],
        [",", "<", "Comma"],
        [".", ">", "Period"],
        ["/", "?", "Slash"],
        ["`", "~", "Backquote"],
    ];
    for (i = 0; i < punctuation.length; i++)
    {
        map[punctuation[i][0]] = [punctuation[i][2], false];
        map[punctuation[i][1]] = [punctuation[i][2], true];
    }

    map[" "] = ["Space", false];
    map["\n"] = ["Enter", false];
    map["\t"] = ["Tab", false];
    return map;
})();

function send_scancode(sc, scancode, down)
{
    var msg = new Messages.SpiceMiniData();
    var key;
    if (down)
    {
        key = new Messages.SpiceMsgcKeyDown();
        key.code = scancode;
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_DOWN, key);
    }
    else
    {
        key = new Messages.SpiceMsgcKeyUp();
        /* Break code; every key this file types is a one-byte scancode. */
        key.code = 0x80 | scancode;
        msg.build_msg(Constants.SPICE_MSGC_INPUTS_KEY_UP, key);
    }
    sc.inputs.send_msg(msg);
}

/* A keystroke is a press and a release separated by time.  Sending both in
   the same tick, as this once did, makes a guest drop characters: Windows in
   particular discards a key whose break code arrives in the same instant as
   its make code, and the loss is silent and intermittent — a pasted URL or
   password arrives subtly wrong.  So hold each key down, and give Shift its
   own settle time either side, before moving on. */
var KEY_HOLD_MS = 12;
var SHIFT_SETTLE_MS = 12;

/* A server-side close leaves the channel's state at "ready", since the
   close handler only reports; the socket itself says whether keystrokes
   can still reach the guest. */
function inputs_live(sc)
{
    return sc && sc.inputs && sc.inputs.state === "ready" &&
           sc.inputs.ws && sc.inputs.ws.readyState === WebSocket.OPEN;
}

/* Resolves to { typed, skipped, aborted }: how many characters went out,
   which distinct characters had no US-layout key, and whether the inputs
   channel died mid-string. delay_ms is the gap between characters, which
   paces a large paste so a guest's keyboard buffer is not flooded. */
function typeText(sc, text, delay_ms)
{
    var delay = typeof delay_ms === 'number' ? delay_ms : 25;
    /* A CRLF must land as a single Enter, not Enter twice. */
    var chars = text.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
    var skipped = [];
    var typed = 0;
    var at = 0;

    return new Promise(function (resolve)
    {
        function step()
        {
            if (! inputs_live(sc))
            {
                resolve({ typed: typed, skipped: skipped, aborted: at < chars.length });
                return;
            }
            if (at >= chars.length)
            {
                resolve({ typed: typed, skipped: skipped, aborted: false });
                return;
            }

            var ch = chars[at++];
            var entry = US_TYPEABLE[ch];
            var scancode = entry && code_to_scancode[entry[0]];
            if (!scancode)
            {
                if (skipped.indexOf(ch) === -1)
                    skipped.push(ch);
                step();
                return;
            }

            /* Each phase is [what to send, how long to wait after it], run in
               order; the guest sees a press, a hold, and a release. */
            var shifted = entry[1];
            var phases = [];
            if (shifted)
                phases.push([function () { send_scancode(sc, KeyNames.KEY_ShiftL, true); }, SHIFT_SETTLE_MS]);
            phases.push([function () { send_scancode(sc, scancode, true); }, KEY_HOLD_MS]);
            phases.push([function () { send_scancode(sc, scancode, false); }, shifted ? SHIFT_SETTLE_MS : delay]);
            if (shifted)
                phases.push([function () { send_scancode(sc, KeyNames.KEY_ShiftL, false); }, delay]);
            typed++;

            var phase = 0;
            (function run()
            {
                if (phase >= phases.length)
                {
                    step();
                    return;
                }
                /* The channel can die mid-character; stop rather than send a
                   press whose release will never follow. */
                if (!(sc && sc.inputs && sc.inputs.state === "ready"))
                {
                    resolve({ typed: typed - 1, skipped: skipped, aborted: true });
                    return;
                }
                var current = phases[phase++];
                current[0]();
                window.setTimeout(run, current[1]);
            })();
        }
        step();
    });
}

/* The US-layout key that types a character: { code, shift }, or undefined.
   For a page holding a modifier of its own down, where the character has to
   go out as its key (Ctrl and the C key) and not as typed text. */
function keyForChar(ch)
{
    var entry = US_TYPEABLE[ch];
    return entry ? { code: entry[0], shift: !! entry[1] } : undefined;
}

/* A key named as KeyboardEvent.code names it ("Backspace", "ArrowLeft",
   "ControlLeft"), for a page with keys of its own to offer: a soft keyboard
   reports no codes, and a phone has no Escape. False if the key is unknown
   or the channel is down. */
function sendKey(sc, code, down)
{
    var scancode = code_to_scancode[code];
    if (! scancode || ! inputs_live(sc))
        return false;
    update_modifier(down, scancode, sc);
    return true;
}

/* A press, and the release a moment later: see KEY_HOLD_MS. Resolves to
   whether the key went out. */
function tapKey(sc, code)
{
    return new Promise(function (resolve)
    {
        if (! sendKey(sc, code, true))
        {
            resolve(false);
            return;
        }
        window.setTimeout(function ()
        {
            resolve(sendKey(sc, code, false));
        }, KEY_HOLD_MS);
    });
}

export {
  SpiceInputsConn,
  handle_mousemove,
  handle_mousedown,
  handle_contextmenu,
  handle_document_mouseup,
  handle_mouseup,
  handle_mousewheel,
  handle_keydown,
  handle_keyup,
  sendCtrlAltDel,
  typeText,
  sendKey,
  tapKey,
  keyForChar,
  pointer_move,
  pointer_press,
  pointer_release,
  pointer_wheel,
};
