//! kild-tcp's window: the saved addresses, each with a switch. It stands on
//! the same library as the command and shares its files.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod model;
mod paint;
mod system;
mod ui;
mod view;
mod work;

use kild_tcp::Fault;
use kild_tcp::store::Store;
use std::fs::{self, File, OpenOptions, TryLockError};
use std::path::{Path, PathBuf};
use std::process::Command;

/// How the window is started to show why the one before it ended.
const CRASHED: &str = "--crashed";

fn main() {
    let _app = fltk::app::App::default();
    let mut args = std::env::args_os().skip(1);
    if args.next().is_some_and(|a| a == CRASHED) {
        let file = args.next().map(PathBuf::from).unwrap_or_default();
        let what = fs::read_to_string(&file).unwrap_or_default();
        return say(&format!("kild-tcp's window ended unexpectedly\n\n{what}\n\nStart it again. If it stays, report it with the text in\n{}", file.display()));
    }
    if let Err(f) = start() {
        say(&f.to_string());
        std::process::exit(1);
    }
    std::process::exit(0); // a name lookup that hangs must not hold up the end
}

/// A message in a window of its own: there is no terminal to print it in.
fn say(text: &str) {
    paint::fonts();
    fltk::dialog::message_title_default("Kild TCP");
    // FLTK reads @ as the start of a symbol.
    fltk::dialog::alert_default(&text.replace('@', "@@"));
}

fn start() -> Result<(), Fault> {
    let store = Store::open()?;
    let dir = store.config_path().parent().map(Path::to_owned).unwrap_or_default();
    let _only = only_one(&dir)?;
    watch_for_crashes(dir.join("window-crash.txt"));
    let config = store.load();
    let work = work::Work::new(store, fltk::app::awake)
        .map_err(|e| Fault::new("kild-tcp could not start", format!("The system says: {e}."), "Close some programs and try again."))?;
    ui::run(work, config);
    Ok(())
}

/// Two windows would fight over the same ports, so there is one for each
/// directory of settings. The system drops the lock however the window ends.
fn only_one(dir: &Path) -> Result<File, Fault> {
    let fault = |e: std::io::Error| {
        Fault::new(
            format!("Can't write to {}", dir.display()),
            format!("The system says: {e}."),
            "Check who owns it and that the disk is not full, or set KILD_TCP_DIR to a directory you can write to.",
        )
    };
    let mut make = fs::DirBuilder::new();
    make.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut make, 0o700); // as the store makes it: sign-ins are kept there
    make.create(dir).map_err(fault)?;
    let file = OpenOptions::new().create(true).truncate(false).write(true).open(dir.join("window.lock")).map_err(fault)?;
    match file.try_lock() {
        Err(TryLockError::WouldBlock) => Err(Fault::new(
            "The window is open already",
            "A second one would fight with it over the same ports.",
            "Look for Kild TCP in the taskbar or the Dock: it may be minimised.",
        )),
        // A file system without locks: better two windows than none.
        Ok(()) | Err(TryLockError::Error(_)) => Ok(file),
    }
}

/// A bug ends the program without a word where there is no terminal. A fresh
/// process tells of it, since this one may not be able to draw any more.
fn watch_for_crashes(file: PathBuf) {
    let before = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |p| {
        before(p);
        let text = format!("kild-tcp {} on {} {}\n{p}\n", kild_tcp::version(), std::env::consts::OS, std::env::consts::ARCH);
        // Where a panic does not end the program (a debug build) it may come again with
        // every frame: only the first is told.
        static TOLD: std::sync::Once = std::sync::Once::new();
        TOLD.call_once(|| {
            if fs::write(&file, text).is_ok()
                && let Ok(me) = std::env::current_exe()
            {
                let _ = Command::new(me).arg(CRASHED).arg(&file).spawn();
            }
        });
    }));
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_second_window_is_told() {
        let dir = std::env::temp_dir().join(format!("kild-tcp-window-lock-{}", std::process::id()));
        let first = only_one(&dir).unwrap();
        let e = only_one(&dir).unwrap_err();
        assert!(e.what.contains("open already") && e.fix.contains("minimised"), "{e}");
        drop(first);
        only_one(&dir).unwrap();
        let _ = fs::remove_dir_all(&dir);
    }
}
