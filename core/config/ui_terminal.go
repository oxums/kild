package config

import "time"

// Shell tab (web/src/shell-tab). The server's terminal settings live with
// core/terminal. After changing this file run `bun run gen:settings` in web/.

var (
	UITerminalFontSize     = NewInt("ui.terminal.font_size", 13, ui(Desc("Terminal font size", "Font size of the web terminal."), Range(9, 28), UnitOf("px"))...)
	UITerminalLineHeight   = NewFloat("ui.terminal.line_height", 1.3, ui(Desc("Terminal line height", "Line height of the web terminal, as a multiple of the font size."), Range(1, 2), StepOf(0.05), IsAdvanced())...)
	UITerminalScrollback   = NewInt("ui.terminal.scrollback", 5000, ui(Desc("Terminal scrollback", "Lines of output the web terminal keeps to scroll back through and search."), Range(100, 100000))...)
	UITerminalCursorBlink  = NewBool("ui.terminal.cursor_blink", true, ui(Desc("Blinking cursor", "The cursor blinks in the web terminal."))...)
	UITerminalRenderer     = NewEnum("ui.terminal.renderer", "dom", []string{"dom", "webgl"}, ui(Desc("Terminal renderer", "dom: native selection, find and screen readers. webgl: faster for heavy output; falls back to dom."), IsAdvanced())...)
	UITerminalPing         = NewDuration("ui.terminal.ping_interval", 25*time.Second, ui(Desc("Terminal keepalive", "How often the open terminal socket is pinged so proxies don't drop it while idle; 0 means never."), Range(0, 300000), UnitOf("ms"), IsAdvanced())...)
	UITerminalReconnect    = NewString("ui.terminal.reconnect_delays", "250, 500, 1000, 2000, 4000", ui(Desc("Terminal reconnect delays", "Waits between reconnect attempts after the terminal socket drops (ms, comma-separated; the last repeats). Each gets up to 20% jitter."), IsAdvanced())...)
	UITerminalReconnectWin = NewDuration("ui.terminal.reconnect_window", 110*time.Second, ui(Desc("Terminal reconnect window", "How long the terminal keeps reconnecting before it gives up. Keep it under terminal.reconnect_grace, after which the session is gone."), Range(0, 3600000), UnitOf("ms"))...)
	UITerminalCopyOnSelect = NewBool("ui.terminal.copy_on_select", false, ui(Desc("Copy on select", "Selecting text in the terminal copies it at once, like many Linux terminals."))...)
	UITerminalSessionsPoll = NewDuration("ui.terminal.sessions_refresh", 15*time.Second, ui(Desc("Open shells refresh", "How often the list of your open shell sessions refreshes while it is shown."), Range(1000, 300000), UnitOf("ms"), IsAdvanced())...)
)

// File browser (web/src/files). The server's file settings live with core/filebrowser.
var (
	UIFilesRowHeight     = NewInt("ui.files.row_height", 32, ui(Desc("File row height", "Height of one row in the file browser."), Range(24, 48), UnitOf("px"), IsAdvanced())...)
	UIFilesChunk         = NewInt("ui.files.upload_chunk_bytes", 8<<20, ui(Desc("Upload chunk size", "Uploads go up in chunks of this size; a dropped connection resumes from the last chunk the server confirmed."), Range(256<<10, 64<<20), UnitOf("bytes"), IsAdvanced())...)
	UIFilesUploads       = NewInt("ui.files.upload_concurrency", 3, ui(Desc("Parallel file uploads", "How many files the file browser uploads at the same time."), Range(1, 8))...)
	UIFilesFilterDelay   = NewDuration("ui.files.filter_debounce", 100*time.Millisecond, ui(Desc("File filter delay", "How long the file filter waits after you stop typing."), Range(0, 1000), UnitOf("ms"), IsAdvanced())...)
	UIFilesShowHidden    = NewBool("ui.files.show_hidden", false, ui(Desc("Show hidden files", "Show dot files (.env, .git) in the file browser by default."))...)
	UIFilesTypedDeleteAt = NewInt("ui.files.typed_delete_threshold", 20, ui(Desc("Typed confirmation above", "Deleting more items than this at once, or any folder with its contents, asks you to type its name."), Range(1, 1000))...)
	UIFilesReloadCommand = NewString("ui.files.reload_command", "kill -HUP 1", ui(Desc("Default reload command", "What a shared file's \"On change: Command\" starts with. It runs inside each replica after the file is rewritten."), IsAdvanced())...)
)
