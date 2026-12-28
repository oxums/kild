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
import { SpiceCursorConn } from './cursor.js';
import { SpiceConn } from './spiceconn.js';
import { DEBUG } from './utils.js';
import { SpiceFileXferTask } from './filexfer.js';
import { SpiceInputsConn, sendCtrlAltDel, typeText, sendKey, tapKey, keyForChar } from './inputs.js';
import { SpiceDisplayConn } from './display.js';
import { SpicePlaybackConn } from './playback.js';
import { SpiceRecordConn } from './record.js';
import { SpicePortConn } from './port.js';
import { handle_file_dragover, handle_file_drop } from './filexfer.js';
import { resize_helper, handle_resize } from './resize.js';

/*----------------------------------------------------------------------------
**  SpiceMainConn
**      This is the master Javascript class for establishing and
**  managing a connection to a Spice Server.
**
**      Invocation:  You must pass an object with properties as follows:
**          uri         (required)  Uri of a WebSocket listener that is
**                                  connected to a spice server.
**          password    (required)  Password to send to the spice server
**          message_id  (optional)  Identifier of an element in the DOM
**                                  where SpiceConn will write messages.
**                                  It will use classes spice-messages-x,
**                                  where x is one of info, warning, or error.
**          screen_id   (optional)  Identifier of an element in the DOM
**                                  where SpiceConn will create any new
**                                  client screens.  This is the main UI.
**          dump_id     (optional)  If given, an element to use for
**                                  dumping every single image + canvas drawn.
**                                  Sometimes useful for debugging.
**          ws          (optional)  An open WebSocket to use for the main
**                                  channel instead of opening one from uri;
**                                  nothing may have been sent or received
**                                  on it.  Its url serves the child channels
**                                  unless websocket_factory is given too.
**          websocket_factory (optional)  function(uri, channel_type,
**                                  channel_id) returning a WebSocket, open
**                                  or opening, for every channel; the way
**                                  to add subprotocols or headers per
**                                  connection, or to route channels.
**          onerror     (optional)  If given, a function to receive async
**                                  errors.  Note that you should also catch
**                                  errors for ones that occur inline
**          onagent     (optional)  If given, a function to be called when
**                                  a VD agent is connected; a good opportunity
**                                  to request a resize
**          onfilexfer  (optional)  If given, file transfers report to it
**                                  instead of drawing the stock progress
**                                  bars: { id, name, size, sent, state }
**                                  where state is progress, done, failed
**                                  or cancelled.  A failure adds reason:
**                                  no-space (with free_space), locked,
**                                  no-session, disabled, invalid-name,
**                                  cancelled-by-guest, agent-gone,
**                                  disconnected, unreadable (the browser
**                                  could not read the file) or error (with
**                                  error_code when the agent sent one).
**          onsuccess   (optional)  If given, a function to be called when the
**                                  session is successfully connected
**          preferred_compression (optional)  Image compression to ask the
**                                  server for on this connection, by name
**                                  ("lz4", "auto_glz", "quic", "lz", ...) or
**                                  SPICE_IMAGE_COMPRESSION_* value.  "lz4" trades
**                                  bandwidth for far less decoding work; suited
**                                  to a LAN, not a WAN.  Unset keeps the server's
**                                  own setting.
**          onvolume    (optional)  If given, called with the guest's mixer
**                                  { playback, mute, level, volumes } when
**                                  the agent reports it; playback levels are
**                                  applied to the audio the console plays.
**          disable_effects (optional)  Guest desktop effects to turn off
**                                  through the agent, any of "wallpaper",
**                                  "font-smooth", "animation"; fewer
**                                  pixels change, so less to send.  Sent
**                                  whenever given, even empty: the Windows
**                                  agent keeps what the last viewer turned
**                                  off, so [] brings the effects back.
**          color_depth (optional)  Colour depth to ask the guest desktop
**                                  for through the agent, e.g. 16.
**          coalesce_motion (optional)  Default true: mouse motion is sent
**                                  at most once per animation frame and the
**                                  newest position is never dropped.  false
**                                  sends every event and drops the excess.
**          onstate     (optional)  If given, called on every channel state
**                                  change with { channel, name, id, state,
**                                  detail } and the channel: connecting,
**                                  start, link, ticket, ready, error, closing,
**                                  closed (detail: the socket's close code).
**          onmodifiers (optional)  If given, called with the guest's lock-key
**                                  state { scroll_lock, num_lock, caps_lock,
**                                  raw } whenever the server reports it.
**          sync_lock_keys (optional)  If true, a keystroke whose Num, Caps
**                                  or Scroll Lock state differs from the
**                                  guest's is preceded by a press of that
**                                  lock key, so both sides agree.  On an
**                                  Apple keyboard, which has no Num Lock,
**                                  a keypad key turns the guest's on.
**          touch_input (optional)  Default true: fingers on a touchscreen
**                                  drive the guest's mouse (see touch.js).
**                                  false leaves touches to the browser.
**          touch_focus (optional)  Default true: a touch focuses the screen,
**                                  as a click does.  A page holding focus in
**                                  a field of its own, to keep a soft
**                                  keyboard up, sets this false; it is read
**                                  on every touch, so it can change live.
**          touch_mode  (optional)  'direct' (default): the pointer goes
**                                  where the finger is.  'trackpad': a
**                                  moving finger moves a drawn pointer from
**                                  where it stands and a tap clicks there.
**                                  Read as each touch begins.
**          touch_options (optional)  Overrides for the gesture thresholds
**                                  in touch.js (slop_px, long_press_ms, ...).
**          ontouchzoom (optional)  If given, two fingers moving apart or
**                                  together are a pinch, reported as (ratio,
**                                  clientX, clientY) for the page to zoom
**                                  its view by; otherwise they scroll.
**          ontouchpan  (optional)  Called with (dx, dy) in page pixels as a
**                                  pinch drifts, and for two fingers moving
**                                  together while touch_panning is true.
**          touch_panning (optional)  True while the page's view is zoomed,
**                                  so two fingers slide it rather than turn
**                                  the guest's wheel.  Read on every move.
**
**  Throws error if there are troubles.  Requires a modern (by 2012 standards)
**      browser, including WebSocket and WebSocket.binaryType == arraybuffer
**
**--------------------------------------------------------------------------*/
function SpiceMainConn()
{
    if (typeof WebSocket === "undefined")
        throw new Error("WebSocket unavailable.  You need to use a different browser.");

    SpiceConn.apply(this, arguments);

    this.agent_msg_queue = [];
    this.file_xfer_tasks = {};
    this.file_xfer_task_id = 0;
    this.file_xfer_read_queue = [];
    this.ports = [];
    this.agent_caps = [0]

    /* A main socket that closes on its own ends every transfer with it, as
       stop() does: otherwise a page that keeps the connection object never
       hears how its transfers ended. */
    var _this = this;
    if (this.ws)
        this.ws.addEventListener('close', function () { _this.abort_file_xfers(); });

    /* Capturing, so a page that stops the event further down does not
       hide it from us. */
    this.paste_listener = this.handle_browser_paste.bind(this);
    document.addEventListener('paste', this.paste_listener, true);
    /* Another application can change the clipboard only while the window is
       away, and this page only by a copy of its own. */
    this.clipboard_change_listener = () => {
        this.clipboard_stale = true;
        this.away_since_guest_copy = true;
    };
    window.addEventListener('blur', this.clipboard_change_listener);
    document.addEventListener('copy', this.clipboard_change_listener, true);
    document.addEventListener('cut', this.clipboard_change_listener, true);
    /* A session that ends on its own never calls cleanup(). */
    this.ws.addEventListener('close', () => this.remove_clipboard_listeners());
}

SpiceMainConn.prototype = Object.create(SpiceConn.prototype);
SpiceMainConn.prototype.process_channel_message = function(msg)
{
    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_BEGIN)
    {
        this.known_unimplemented(msg.type, "Main Migrate Begin");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_CANCEL)
    {
        this.known_unimplemented(msg.type, "Main Migrate Cancel");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_INIT)
    {
        this.log_info("Connected to " + this.ws.url);
        this.report_success("Connected")
        this.main_init = new Messages.SpiceMsgMainInit(msg.data);
        this.connection_id = this.main_init.session_id;
        this.agent_tokens = this.main_init.agent_tokens;

        if (DEBUG > 0)
        {
            // FIXME - there is a lot here we don't handle; mouse modes, agent,
            //          ram_hint, multi_media_time
            this.log_info("session id "                 + this.main_init.session_id +
                          " ; display_channels_hint "   + this.main_init.display_channels_hint +
                          " ; supported_mouse_modes "   + this.main_init.supported_mouse_modes +
                          " ; current_mouse_mode "      + this.main_init.current_mouse_mode +
                          " ; agent_connected "         + this.main_init.agent_connected +
                          " ; agent_tokens "            + this.main_init.agent_tokens +
                          " ; multi_media_time "        + this.main_init.multi_media_time +
                          " ; ram_hint "                + this.main_init.ram_hint);
        }

        this.our_mm_time = Date.now();
        this.mm_time = this.main_init.multi_media_time;

        this.handle_mouse_mode(this.main_init.current_mouse_mode,
                               this.main_init.supported_mouse_modes);

        if (this.main_init.agent_connected)
            this.connect_agent();

        var attach = new Messages.SpiceMiniData;
        attach.type = Constants.SPICE_MSGC_MAIN_ATTACH_CHANNELS;
        attach.size = attach.buffer_size();
        this.send_msg(attach);
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MOUSE_MODE)
    {
        var mode = new Messages.SpiceMsgMainMouseMode(msg.data);
        DEBUG > 0 && this.log_info("Mouse supported modes " + mode.supported_modes + "; current " + mode.current_mode);
        this.handle_mouse_mode(mode.current_mode, mode.supported_modes);
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MULTI_MEDIA_TIME)
    {
        /* The server's multimedia clock. relative_now() estimates it from
           the value seeded at INIT plus elapsed wall time, which drifts as
           the two clocks diverge, and stream frames are scheduled and
           reported against that estimate. This message is the server
           resynchronising it. */
        var mm = new Messages.SpiceMsgMainMultiMediaTime(msg.data);
        this.our_mm_time = Date.now();
        this.mm_time = mm.time;
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_CHANNELS_LIST)
    {
        var i;
        var chans;
        DEBUG > 0 && console.log("channels");
        chans = new Messages.SpiceMsgChannels(msg.data);
        for (i = 0; i < chans.channels.length; i++)
        {
            var conn = {
                        uri: this.ws.url,
                        websocket_factory: this.websocket_factory,
                        parent: this,
                        connection_id : this.connection_id,
                        type : chans.channels[i].type,
                        chan_id : chans.channels[i].id
                    };
            if (chans.channels[i].type == Constants.SPICE_CHANNEL_DISPLAY)
            {
                if (chans.channels[i].id == 0) {
                    this.display = new SpiceDisplayConn(conn);
                } else {
                    this.log_warn("The spice-html5 client does not handle multiple heads.");
                }
            }
            else if (chans.channels[i].type == Constants.SPICE_CHANNEL_INPUTS)
            {
                this.inputs = new SpiceInputsConn(conn);
                this.inputs.mouse_mode = this.mouse_mode;
            }
            else if (chans.channels[i].type == Constants.SPICE_CHANNEL_CURSOR)
                this.cursor = new SpiceCursorConn(conn);
            else if (chans.channels[i].type == Constants.SPICE_CHANNEL_PLAYBACK)
                this.playback = new SpicePlaybackConn(conn);
            else if (chans.channels[i].type == Constants.SPICE_CHANNEL_RECORD)
                this.record = new SpiceRecordConn(conn);
            else if (chans.channels[i].type == Constants.SPICE_CHANNEL_PORT)
                this.ports.push(new SpicePortConn(conn));
            else
            {
                if (! ("extra_channels" in this))
                    this.extra_channels = [];
                this.extra_channels[i] = new SpiceConn(conn);
                this.log_err("Channel type " + this.extra_channels[i].channel_type() + " not implemented");
            }

        }

        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_AGENT_CONNECTED)
    {
        this.connect_agent();
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_AGENT_CONNECTED_TOKENS)
    {
        var connected_tokens = new Messages.SpiceMsgMainAgentTokens(msg.data);
        this.agent_tokens = connected_tokens.num_tokens;
        this.connect_agent();
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_AGENT_TOKEN)
    {
        var remaining_tokens, tokens = new Messages.SpiceMsgMainAgentTokens(msg.data);
        this.agent_tokens += tokens.num_tokens;
        this.send_agent_message_queue();

        remaining_tokens = this.agent_tokens;
        while (remaining_tokens > 0 && this.file_xfer_read_queue.length > 0)
        {
            var xfer_task = this.file_xfer_read_queue.shift();
            this.file_xfer_read(xfer_task, xfer_task.read_bytes);
            remaining_tokens--;
        }
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_AGENT_DISCONNECTED)
    {
        this.agent_connected = false;

        /* Fail transfers in flight rather than strand them: with the
           agent gone their chunks are silently dropped, so they would
           never complete, never error, and their progress bars would sit
           on screen forever. */
        this.agent_msg_queue = [];
        this.file_xfer_read_queue = [];
        for (var task_id in this.file_xfer_tasks)
            this.file_xfer_completed(this.file_xfer_tasks[task_id],
                new Error("Agent disconnected; file transfer aborted."), "agent-gone");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_AGENT_DATA)
    {
        var agent_data = new Messages.SpiceMsgMainAgentData(msg.data);
        if (agent_data.type == Constants.VD_AGENT_ANNOUNCE_CAPABILITIES)
        {
            var agent_caps = new Messages.VDAgentAnnounceCapabilities(agent_data.data);
            this.agent_caps = [agent_caps.caps];
            /* A new agent has neither a copy nor an offer of ours. */
            this.guest_copied = false;
            this.clipboard_offered = false;
            if (agent_caps.request)
                this.announce_agent_capabilities(0);
            this.send_display_config();
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_FILE_XFER_STATUS)
        {
            this.handle_file_xfer_status(new Messages.VDAgentFileXferStatusMessage(agent_data.data));
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_CLIPBOARD_GRAB)
        {
            this.handle_clipboard_grab(agent_data);
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_CLIPBOARD)
        {
            this.handle_clipboard_receive(agent_data);
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_CLIPBOARD_REQUEST)
        {
            this.handle_clipboard_send();
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_CLIPBOARD_RELEASE)
        {
            /* The Windows agent sends this when the guest copies again, also
               files, which it cannot offer. */
            if (this.is_windows_agent())
                this.note_guest_copy();
            else if (this.is_clipboard_selection(agent_data))
                this.guest_copied = false;
            return true;
        }
        else if (agent_data.type == Constants.VD_AGENT_AUDIO_VOLUME_SYNC)
        {
            this.handle_volume_sync(new Messages.VDAgentAudioVolumeSync(agent_data.data));
            return true;
        }

        /* An agent message we do not act on is still an agent message.
           Returning false sent it back as an unhandled main-channel
           message, so the console reported "Unknown message type 109"
           -- naming the agent-data envelope rather than the thing
           inside it, which is the part worth knowing. Name that once
           per type instead. */
        this.report_unhandled_agent_message(agent_data.type);
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_SWITCH_HOST)
    {
        this.known_unimplemented(msg.type, "Main Migrate Switch Host");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_END)
    {
        this.known_unimplemented(msg.type, "Main Migrate End");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_NAME)
    {
        this.known_unimplemented(msg.type, "Main Name");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_UUID)
    {
        this.known_unimplemented(msg.type, "Main UUID");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_BEGIN_SEAMLESS)
    {
        this.known_unimplemented(msg.type, "Main Migrate Begin Seamless");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_DST_SEAMLESS_ACK)
    {
        this.known_unimplemented(msg.type, "Main Migrate Dst Seamless ACK");
        return true;
    }

    if (msg.type == Constants.SPICE_MSG_MAIN_MIGRATE_DST_SEAMLESS_NACK)
    {
        this.known_unimplemented(msg.type, "Main Migrate Dst Seamless NACK");
        return true;
    }

    return false;
}

SpiceMainConn.prototype.stop = function(msg)
{
    this.set_state("closing");

    if (this.inputs)
    {
        this.inputs.cleanup();
        this.inputs = undefined;
    }

    if (this.cursor)
    {
        this.cursor.cleanup();
        this.cursor = undefined;
    }

    if (this.playback)
    {
        this.playback.cleanup();
        this.playback = undefined;
    }

    if (this.record)
    {
        this.record.cleanup();
        this.record = undefined;
    }

    for (var p = 0; p < this.ports.length; p++)
        this.ports[p].cleanup();
    this.ports = [];

    if (this.display)
    {
        this.display.cleanup();
        this.display.destroy_surfaces();
        this.display = undefined;
    }

    this.cleanup();

    if ("extra_channels" in this)
        for (var e in this.extra_channels)
            this.extra_channels[e].cleanup();
    this.extra_channels = undefined;
}

SpiceMainConn.prototype.send_agent_message_queue = function(message)
{
    if (!this.agent_connected)
        return;

    if (message)
        this.agent_msg_queue.push(message);

    while (this.agent_tokens > 0 && this.agent_msg_queue.length > 0)
    {
        var mr = this.agent_msg_queue.shift();
        this.send_msg(mr);
        this.agent_tokens--;
    }
}

SpiceMainConn.prototype.send_agent_message = function(type, message)
{
    var agent_data = new Messages.SpiceMsgcMainAgentData(type, message);
    var sb = 0, maxsize = Constants.VD_AGENT_MAX_DATA_SIZE - Messages.SpiceMiniData.prototype.buffer_size();
    var data = new ArrayBuffer(agent_data.buffer_size());
    agent_data.to_buffer(data);
    while (sb < agent_data.buffer_size())
    {
        var eb = Math.min(sb + maxsize, agent_data.buffer_size());
        var mr = new Messages.SpiceMiniData();
        mr.type = Constants.SPICE_MSGC_MAIN_AGENT_DATA;
        mr.size = eb - sb;
        mr.data = data.slice(sb, eb);
        this.send_agent_message_queue(mr);
        sb = eb;
    }
}

SpiceMainConn.prototype.announce_agent_capabilities = function(request)
{
    var caps = new Messages.VDAgentAnnounceCapabilities(request, (1 << Constants.VD_AGENT_CAP_MOUSE_STATE) |
                                                        (1 << Constants.VD_AGENT_CAP_MONITORS_CONFIG) |
                                                        (1 << Constants.VD_AGENT_CAP_REPLY) |
                                                        (1 << Constants.VD_AGENT_CAP_CLIPBOARD_SELECTION) |
                                                        (1 << Constants.VD_AGENT_CAP_CLIPBOARD_BY_DEMAND) |
                                                        (1 << Constants.VD_AGENT_CAP_AUDIO_VOLUME_SYNC) |
                                                        (1 << Constants.VD_AGENT_CAP_FILE_XFER_DETAILED_ERRORS));
    this.send_agent_message(Constants.VD_AGENT_ANNOUNCE_CAPABILITIES, caps);
}

/* Desktop effects and colour depth the application asked for, sent once
   the agent has said it takes display config; nothing is sent when
   nothing was asked, so the guest keeps its own settings. */
var DISPLAY_EFFECT_FLAGS = {
    "wallpaper": Constants.VD_AGENT_DISPLAY_CONFIG_FLAG_DISABLE_WALLPAPER,
    "font-smooth": Constants.VD_AGENT_DISPLAY_CONFIG_FLAG_DISABLE_FONT_SMOOTH,
    "animation": Constants.VD_AGENT_DISPLAY_CONFIG_FLAG_DISABLE_ANIMATION,
};

SpiceMainConn.prototype.send_display_config = function()
{
    if (! (this.agent_caps[0] & (1 << Constants.VD_AGENT_CAP_DISPLAY_CONFIG)))
        return;
    var flags = 0;
    var effects = this.disable_effects || [];
    for (var i = 0; i < effects.length; i++)
    {
        var flag = DISPLAY_EFFECT_FLAGS[effects[i]];
        if (flag === undefined)
            this.log_warn("Ignoring unknown disable_effects entry: " + effects[i]);
        else
            flags |= flag;
    }
    if (this.color_depth)
        flags |= Constants.VD_AGENT_DISPLAY_CONFIG_FLAG_SET_COLOR_DEPTH;
    /* Nothing asked for, nothing sent.  An empty list is still a request:
       the Windows agent keeps the effects the last viewer turned off, even
       after that viewer disconnects, until a config without them arrives. */
    if (! flags && this.disable_effects === undefined)
        return;
    this.send_agent_message(Constants.VD_AGENT_DISPLAY_CONFIG,
                            new Messages.VDAgentDisplayConfig(flags, this.color_depth || 0));
}

/* The guest's mixer level as a 0..1 gain (the mean of its channels, 0
   when muted), kept on the main connection so a playback channel that
   starts later picks it up, and applied to a live one at once. */
SpiceMainConn.prototype.handle_volume_sync = function(sync)
{
    var sum = 0;
    for (var i = 0; i < sync.volume.length; i++)
        sum += sync.volume[i];
    var level = sync.volume.length ? sum / sync.volume.length / 65535 : 1;
    var report = { playback: !!sync.is_playback, mute: !!sync.mute, level: level, volumes: sync.volume };
    if (sync.is_playback)
    {
        this.playback_volume = { mute: !!sync.mute, level: level };
        if (this.playback && this.playback.apply_volume)
            this.playback.apply_volume();
    }
    if (this.onvolume !== undefined)
        this.onvolume(report, this);
}

SpiceMainConn.prototype.resize_window = function(flags, width, height, depth, x, y)
{
    var monitors_config = new Messages.VDAgentMonitorsConfig(flags, width, height, depth, x, y);
    this.send_agent_message(Constants.VD_AGENT_MONITORS_CONFIG, monitors_config);
}

SpiceMainConn.prototype.file_xfer_start = function(file)
{
    var task_id, xfer_start, task;

    task_id = this.file_xfer_task_id++;
    task = new SpiceFileXferTask(task_id, file);
    if (!this.onfilexfer)
        task.create_progressbar();
    this.file_xfer_tasks[task_id] = task;
    xfer_start = new Messages.VDAgentFileXferStartMessage(task_id, file.name, file.size);
    this.send_agent_message(Constants.VD_AGENT_FILE_XFER_START, xfer_start);
    return task_id;
}

/* Stop a transfer from this side.  The agent is told at once, whether
   the transfer is waiting for its go-ahead, between chunks or queued
   for agent tokens; a chunk already being read is dropped when it lands. */
SpiceMainConn.prototype.file_xfer_cancel = function(task_id)
{
    var task = this.file_xfer_tasks[task_id];
    if (!task)
        return false;
    var xfer_status = new Messages.VDAgentFileXferStatusMessage(task.id,
                                                       Constants.VD_AGENT_FILE_XFER_STATUS_CANCELLED);
    this.send_agent_message(Constants.VD_AGENT_FILE_XFER_STATUS, xfer_status);
    task.cancelled = true;
    task.remove_progressbar();
    delete this.file_xfer_tasks[task.id];
    this.report_file_xfer(task, "cancelled");
    return true;
}

SpiceMainConn.prototype.report_file_xfer = function(task, state, extra)
{
    if (!this.onfilexfer)
        return;
    var event = { id: task.id, name: task.file.name, size: task.file.size,
                  sent: task.sent || 0, state: state };
    for (var key in extra)
        event[key] = extra[key];
    try { this.onfilexfer(event); }
    catch (e) { this.log_err("onfilexfer threw: " + e); }
}

SpiceMainConn.prototype.handle_file_xfer_status = function(file_xfer_status)
{
    var xfer_error, xfer_task, reason, detail = {};
    if (!this.file_xfer_tasks[file_xfer_status.id])
    {
        return;
    }
    xfer_task = this.file_xfer_tasks[file_xfer_status.id];
    switch (file_xfer_status.result)
    {
        case Constants.VD_AGENT_FILE_XFER_STATUS_CAN_SEND_DATA:
            this.file_xfer_read(xfer_task);
            return;
        case Constants.VD_AGENT_FILE_XFER_STATUS_CANCELLED:
            xfer_error = "transfer is cancelled by spice agent";
            reason = "cancelled-by-guest";
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_ERROR:
            xfer_error = "some errors occurred in the spice agent";
            reason = "error";
            if (file_xfer_status.error_type == Constants.VD_AGENT_FILE_XFER_STATUS_ERROR_GLIB_IO &&
                file_xfer_status.error_code == Constants.G_IO_ERROR_INVALID_FILENAME)
                reason = "invalid-name";
            else if (file_xfer_status.error_code !== undefined)
                detail.error_code = file_xfer_status.error_code;
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_NOT_ENOUGH_SPACE:
            xfer_error = "not enough free space in the guest";
            reason = "no-space";
            if (file_xfer_status.disk_free_space !== undefined)
                detail.free_space = file_xfer_status.disk_free_space;
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_SESSION_LOCKED:
            xfer_error = "the guest's session is locked";
            reason = "locked";
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_VDAGENT_NOT_CONNECTED:
            xfer_error = "no agent is running in the guest's session";
            reason = "no-session";
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_DISABLED:
            xfer_error = "file transfer is disabled in the guest";
            reason = "disabled";
            break;
        case Constants.VD_AGENT_FILE_XFER_STATUS_SUCCESS:
            break;
        default:
            xfer_error = "unhandled status type: " + file_xfer_status.result;
            reason = "error";
            break;
    }

    this.file_xfer_completed(xfer_task, xfer_error, reason, detail)
}

SpiceMainConn.prototype.file_xfer_read = function(file_xfer_task, start_byte)
{
    var FILE_XFER_CHUNK_SIZE = 32 * Constants.VD_AGENT_MAX_DATA_SIZE;
    var _this = this;
    var sb, eb;
    var slice, reader;

    if (!file_xfer_task ||
        !this.file_xfer_tasks[file_xfer_task.id] ||
        (start_byte > 0 && start_byte == file_xfer_task.file.size))
    {
        return;
    }

    if (file_xfer_task.cancelled)
    {
        var xfer_status = new Messages.VDAgentFileXferStatusMessage(file_xfer_task.id,
                                                           Constants.VD_AGENT_FILE_XFER_STATUS_CANCELLED);
        this.send_agent_message(Constants.VD_AGENT_FILE_XFER_STATUS, xfer_status);
        delete this.file_xfer_tasks[file_xfer_task.id];
        return;
    }

    sb = start_byte || 0,
    eb = Math.min(sb + FILE_XFER_CHUNK_SIZE, file_xfer_task.file.size);

    if (!this.agent_tokens)
    {
        file_xfer_task.read_bytes = sb;
        this.file_xfer_read_queue.push(file_xfer_task);
        return;
    }

    reader = new FileReader();
    reader.onload = function(e)
    {
        /* Cancelled, failed or disconnected while this chunk was read. */
        if (_this.file_xfer_tasks[file_xfer_task.id] !== file_xfer_task)
            return;
        var xfer_data = new Messages.VDAgentFileXferDataMessage(file_xfer_task.id,
                                                       e.target.result.byteLength,
                                                       e.target.result);
        _this.send_agent_message(Constants.VD_AGENT_FILE_XFER_DATA, xfer_data);
        /* Only recurse while bytes remain.  The old code always recursed
           and relied on the start_byte > 0 guard above to terminate, which
           a zero-byte file never satisfies — it looped forever, burning an
           agent token per iteration. */
        if (eb < file_xfer_task.file.size)
            _this.file_xfer_read(file_xfer_task, eb);
        file_xfer_task.sent = eb;
        file_xfer_task.update_progressbar(eb);
        _this.report_file_xfer(file_xfer_task, "progress");
    };

    /* A file that went away after it was picked, or a folder from a browser
       that cannot tell one from a file: the agent drops what it wrote. */
    reader.onerror = function()
    {
        if (_this.file_xfer_tasks[file_xfer_task.id] !== file_xfer_task)
            return;
        var xfer_status = new Messages.VDAgentFileXferStatusMessage(file_xfer_task.id,
                                                           Constants.VD_AGENT_FILE_XFER_STATUS_CANCELLED);
        _this.send_agent_message(Constants.VD_AGENT_FILE_XFER_STATUS, xfer_status);
        _this.file_xfer_completed(file_xfer_task,
            new Error("could not read '" + file_xfer_task.file.name + "'"), "unreadable");
    };

    slice = file_xfer_task.file.slice(sb, eb);
    reader.readAsArrayBuffer(slice);
}

SpiceMainConn.prototype.file_xfer_completed = function(file_xfer_task, error, reason, detail)
{
    if (error)
        this.log_err(error);
    else
        this.log_info("transfer of '" + file_xfer_task.file.name +"' was successful");

    file_xfer_task.remove_progressbar();

    delete this.file_xfer_tasks[file_xfer_task.id];

    if (error)
    {
        var extra = { reason: reason || "error" };
        for (var key in detail)
            extra[key] = detail[key];
        this.report_file_xfer(file_xfer_task, "failed", extra);
    }
    else
        this.report_file_xfer(file_xfer_task, "done");
}

/* The guest agent sends more than this client acts on -- a reply
   acknowledging our capabilities, mouse state under server mouse mode,
   monitor and display configuration. None need handling, but each was
   arriving as an anonymous "unknown message" on the main channel. */
SpiceMainConn.prototype.report_unhandled_agent_message = function(type)
{
    var names = {};
    names[Constants.VD_AGENT_MOUSE_STATE] = "Mouse State";
    names[Constants.VD_AGENT_MONITORS_CONFIG] = "Monitors Config";
    names[Constants.VD_AGENT_REPLY] = "Reply";
    names[Constants.VD_AGENT_DISPLAY_CONFIG] = "Display Config";
    names[Constants.VD_AGENT_FILE_XFER_START] = "File Xfer Start";
    names[Constants.VD_AGENT_FILE_XFER_DATA] = "File Xfer Data";
    names[Constants.VD_AGENT_CLIENT_DISCONNECTED] = "Client Disconnected";
    names[Constants.VD_AGENT_MAX_CLIPBOARD] = "Max Clipboard";

    if (! this.reported_agent_types)
        this.reported_agent_types = {};
    if (this.reported_agent_types[type])
        return;
    this.reported_agent_types[type] = true;

    this.log_warn("Agent message not handled: " + (names[type] || "type " + type) +
                  " [ further notices suppressed ]");
}

SpiceMainConn.prototype.handle_clipboard_grab = function(agent_data)
{
    DEBUG > 1 && console.log("handling clipboard grab from agent");

    if (! this.is_clipboard_selection(agent_data))
        return;

    this.note_guest_copy();
    this.clipboard_offered = false;

    // agent is requesting clipboard grab, so we send a message to request clipboard contents
    const type = Constants.VD_AGENT_CLIPBOARD_UTF8_TEXT;
    const clipboard_request = new Messages.SpiceMsgClipboardRequest(type, this.agent_caps);
    this.send_agent_message(Constants.VD_AGENT_CLIPBOARD_REQUEST, clipboard_request);
}

SpiceMainConn.prototype.handle_clipboard_receive = function(agent_data)
{
    DEBUG > 1 && console.log("received clipboard data from agent");

    // received clipboard data from agent, copy it to browser clipboard
    const received_clipboard = new Messages.SpiceMsgClipboardReceive(agent_data, this.agent_caps);
    if (received_clipboard.type === Constants.VD_AGENT_CLIPBOARD_UTF8_TEXT)
    {
        const text = received_clipboard.get_text();
        this.guest_text = normalize_text(text);
        this.cache_clipboard(text);
        // write it to the browser clipboard
        if (navigator.clipboard && navigator.clipboard.writeText)
        {
            navigator.clipboard.writeText(text).then(() => {
                this.own_text = normalize_text(text);
            }).catch(err => {
                console.warn("Failed to write to navigator clipboard:", err);
            });
        }
    }
    else
    {
        console.log("Unsupported clipboard type:", received_clipboard.type);
    }
}

SpiceMainConn.prototype.handle_clipboard_send = function()
{
    DEBUG > 1 && console.log("sending clipboard data to agent");

    /* The guest asks when something in it pastes, and a browser may refuse
       readText() then, or have no permission to offer for it. The text of
       the last paste into this page needs no permission, and is current
       until the window loses focus: only then can another application
       have changed the clipboard. After that prefer a direct read, where
       the browser allows one, and the cached text where it does not. */
    if (this.clipboard_cache !== undefined && ! this.clipboard_stale)
    {
        this.send_clipboard_text(this.clipboard_cache);
        return;
    }

    if (navigator.clipboard && navigator.clipboard.readText)
    {
        navigator.clipboard.readText().then(text => {
            this.own_text = normalize_text(text);
            this.send_clipboard_text(text);
        }).catch(err => {
            if (this.clipboard_cache !== undefined)
                this.send_clipboard_text(this.clipboard_cache);
            else
                console.log("Failed to read clipboard:", err);
        });
    }
    else if (this.clipboard_cache !== undefined)
        this.send_clipboard_text(this.clipboard_cache);
}

SpiceMainConn.prototype.send_clipboard_text = function(text)
{
    /* A read can resolve after the session has ended. */
    if (! this.ws || this.ws.readyState !== WebSocket.OPEN)
        return;

    const type = Constants.VD_AGENT_CLIPBOARD_UTF8_TEXT;
    const clipboard_msg = new Messages.SpiceMsgClipboardSend(type, text, this.agent_caps);
    this.send_agent_message(Constants.VD_AGENT_CLIPBOARD, clipboard_msg);
}

SpiceMainConn.prototype.cache_clipboard = function(text)
{
    this.clipboard_cache = text;
    /* A window already away gets no blur event to say so later. */
    this.clipboard_stale = ! document.hasFocus();
}

/* One computer's CRLF is another's LF. */
function normalize_text(text)
{
    return text.replace(/\r\n/g, "\n");
}

/* A Linux agent also reports text merely selected with the mouse. */
SpiceMainConn.prototype.is_clipboard_selection = function(agent_data)
{
    const has_selection = (this.agent_caps[0] >> Constants.VD_AGENT_CAP_CLIPBOARD_SELECTION) & 1;
    return ! has_selection || agent_data.data.byteLength < 1 ||
           new DataView(agent_data.data).getUint8(0) === 0;
}

SpiceMainConn.prototype.is_windows_agent = function()
{
    return ((this.agent_caps[0] >> Constants.VD_AGENT_CAP_GUEST_LINEEND_CRLF) & 1) != 0;
}

/* The guest was the last to copy.  An offer of ours would replace that copy,
   be it an image, files or formatted text, so none is made until this
   computer's text is newer (see is_new_text). */
SpiceMainConn.prototype.note_guest_copy = function()
{
    const copy = this.guest_copies = (this.guest_copies || 0) + 1;
    const own_text = this.own_text;
    this.guest_copied = true;
    this.guest_text = undefined;
    this.away_since_guest_copy = ! document.hasFocus();
    read_clipboard_if_granted().then(text => {
        if (text !== undefined && this.guest_copies === copy &&
            this.own_text === own_text && ! this.away_since_guest_copy)
            this.own_text = normalize_text(text);
    });
}

/* The Windows agent says nothing when files are copied while our offer
   stands, so the shortcut has to.  If it copied nothing, our offer still
   stands and a paste is answered from the cache. */
SpiceMainConn.prototype.handle_copy_key = function()
{
    if (this.clipboard_offered && this.is_windows_agent())
        this.note_guest_copy();
}

/* Whether this computer's text was copied after the guest's last copy:
   only if the window was away since, and the text is neither own_text, as
   last seen here, nor what the guest itself supplied. */
SpiceMainConn.prototype.is_new_text = function(text)
{
    text = normalize_text(text);
    return this.away_since_guest_copy && text !== this.own_text && text !== this.guest_text;
}

/* The clipboard's text where that takes no prompt, or else undefined. */
function read_clipboard_if_granted()
{
    if (! navigator.permissions || ! navigator.clipboard || ! navigator.clipboard.readText)
        return Promise.resolve(undefined);
    return navigator.permissions.query({ name: "clipboard-read" })
        .then(p => p.state === "granted" ? navigator.clipboard.readText() : undefined)
        .catch(() => undefined);
}

/* The guest's screen took the focus. */
SpiceMainConn.prototype.handle_screen_focus = function()
{
    if (! this.guest_copied)
    {
        this.send_clipboard_grab();
        return;
    }
    if (! this.away_since_guest_copy)
        return;
    const copy = this.guest_copies;
    read_clipboard_if_granted().then(text => {
        /* The guest may have copied again meanwhile. */
        if (! text || ! this.guest_copied || this.guest_copies !== copy)
            return;
        const is_new = this.is_new_text(text);
        this.own_text = normalize_text(text);
        if (! is_new)
            return;
        this.cache_clipboard(text);
        this.send_clipboard_grab();
    });
}

/* A paste event carries the clipboard's text with no permission involved.
   Keep it and tell the guest the clipboard changed, unless the guest copied
   something since; the guest asks for it through the normal path and is
   answered from the cache. Only a paste
   made with the focus on this session's screen is meant for its guest.
   The event's own target does not say: Firefox names the body for a
   focused canvas. */
SpiceMainConn.prototype.handle_browser_paste = function(e)
{
    const screen = document.getElementById(this.screen_id);
    if (this.state !== "ready" || ! screen || ! screen.contains(document.activeElement))
        return;

    const text = e.clipboardData && e.clipboardData.getData('text/plain');
    if (! text)
        return;

    const keep_guest_copy = this.guest_copied && ! this.is_new_text(text);
    this.own_text = normalize_text(text);
    this.cache_clipboard(text);
    if (! keep_guest_copy)
        this.send_clipboard_grab();
}

SpiceMainConn.prototype.remove_clipboard_listeners = function()
{
    document.removeEventListener('paste', this.paste_listener, true);
    window.removeEventListener('blur', this.clipboard_change_listener);
    document.removeEventListener('copy', this.clipboard_change_listener, true);
    document.removeEventListener('cut', this.clipboard_change_listener, true);
}

/* Transfers end with the connection: a chunk still being read would
   otherwise land after the socket is gone and throw sending it. */
SpiceMainConn.prototype.abort_file_xfers = function()
{
    this.agent_connected = false;
    this.agent_msg_queue = [];
    this.file_xfer_read_queue = [];
    for (var task_id in this.file_xfer_tasks)
        this.file_xfer_completed(this.file_xfer_tasks[task_id],
            new Error("Connection closed; file transfer aborted."), "disconnected");
}

SpiceMainConn.prototype.cleanup = function()
{
    this.remove_clipboard_listeners();
    this.abort_file_xfers();
    SpiceConn.prototype.cleanup.call(this);
}

SpiceMainConn.prototype.send_clipboard_grab = function()
{
    DEBUG > 1 && console.log("browser is asking agent to grab clipboard");

    if (! this.agent_connected)
        return;
    this.guest_copied = false;
    this.clipboard_offered = true;

    // Send clipboard grab to agent. Agent will then ask for the host os clipboard contents in a dedicated message.
    const type = Constants.VD_AGENT_CLIPBOARD_UTF8_TEXT;
    const grab_message = new Messages.SpiceMsgClipboardGrab(type, this.agent_caps);
    this.send_agent_message(Constants.VD_AGENT_CLIPBOARD_GRAB, grab_message)
}

SpiceMainConn.prototype.connect_agent = function()
{
    this.agent_connected = true;

    var agent_start = new Messages.SpiceMsgcMainAgentStart(~0);
    var mr = new Messages.SpiceMiniData();
    mr.build_msg(Constants.SPICE_MSGC_MAIN_AGENT_START, agent_start);
    this.send_msg(mr);

    this.announce_agent_capabilities(1);

    if (this.onagent !== undefined)
        this.onagent(this);

}

SpiceMainConn.prototype.handle_mouse_mode = function(current, supported)
{
    this.mouse_mode = current;
    if (current != Constants.SPICE_MOUSE_MODE_CLIENT && (supported & Constants.SPICE_MOUSE_MODE_CLIENT))
    {
        var mode_request = new Messages.SpiceMsgcMainMouseModeRequest(Constants.SPICE_MOUSE_MODE_CLIENT);
        var mr = new Messages.SpiceMiniData();
        mr.build_msg(Constants.SPICE_MSGC_MAIN_MOUSE_MODE_REQUEST, mode_request);
        this.send_msg(mr);
    }

    if (this.inputs)
        this.inputs.mouse_mode = current;
}

/* Shift current time to attempt to get a time matching that of the server */
SpiceMainConn.prototype.relative_now = function()
{
    var ret = (Date.now() - this.our_mm_time) + this.mm_time;
    return ret;
}

export {
  SpiceMainConn,
  handle_file_dragover,
  handle_file_drop,
  resize_helper,
  handle_resize,
  sendCtrlAltDel,
  typeText,
  sendKey,
  tapKey,
  keyForChar,
};
