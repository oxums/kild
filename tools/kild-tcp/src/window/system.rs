//! How the system wants to look: dark or light, and whether things may move.
//! It is asked through its own programs, since the calls for it need unsafe
//! code.

use std::process::{Command, Stdio};

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct System {
    pub dark: bool,
    pub still: bool,
}

#[cfg(windows)]
fn ask(program: &str, args: &[&str]) -> String {
    use std::os::windows::process::CommandExt;
    let mut c = Command::new(kild_tcp::system32(program));
    c.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    run(c, args)
}

#[cfg(not(windows))]
fn ask(program: &str, args: &[&str]) -> String {
    run(Command::new(program), args)
}

fn run(mut c: Command, args: &[&str]) -> String {
    let out = c.args(args).stdin(Stdio::null()).stderr(Stdio::null()).output();
    out.map(|o| String::from_utf8_lossy(&o.stdout).into_owned()).unwrap_or_default()
}

/// Blocks for some milliseconds.
pub fn look() -> System {
    if cfg!(windows) {
        System {
            dark: windows_dark(&ask("reg.exe", &["query", r"HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize", "/v", "AppsUseLightTheme"])),
            still: windows_still(&ask("reg.exe", &["query", r"HKCU\Control Panel\Desktop", "/v", "UserPreferencesMask"])),
        }
    } else if cfg!(target_os = "macos") {
        System {
            dark: ask("/usr/bin/defaults", &["read", "-g", "AppleInterfaceStyle"]).trim() == "Dark",
            still: ask("/usr/bin/defaults", &["read", "com.apple.universalaccess", "reduceMotion"]).trim() == "1",
        }
    } else {
        // GNOME's settings, which KDE's portal and most other desktops keep in step.
        let get = |key| ask("gsettings", &["get", "org.gnome.desktop.interface", key]);
        System { dark: get("color-scheme").contains("dark"), still: get("enable-animations").trim() == "false" }
    }
}

/// The last word of the line reg.exe prints for a value.
fn value(out: &str) -> Option<&str> {
    out.lines().find(|l| l.contains("REG_"))?.split_whitespace().last()
}

fn windows_dark(out: &str) -> bool {
    value(out) == Some("0x0")
}

/// UserPreferencesMask: bit 1 of its fifth byte is SPI_GETCLIENTAREAANIMATION,
/// the switch "Animation effects" in the settings.
fn windows_still(out: &str) -> bool {
    let byte = value(out).and_then(|v| v.get(8..10)).and_then(|b| u8::from_str_radix(b, 16).ok());
    byte.is_some_and(|b| b & 2 == 0)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn what_windows_says() {
        let line = |n: &str, t: &str, v: &str| format!("\r\nHKEY_CURRENT_USER\\Control Panel\\Desktop\r\n    {n}    {t}    {v}\r\n\r\n");
        assert!(windows_dark(&line("AppsUseLightTheme", "REG_DWORD", "0x0")));
        assert!(!windows_dark(&line("AppsUseLightTheme", "REG_DWORD", "0x1")) && !windows_dark(""));
        assert!(!windows_still(&line("UserPreferencesMask", "REG_BINARY", "9E1E078012000000")));
        assert!(windows_still(&line("UserPreferencesMask", "REG_BINARY", "9012038010000000")));
        assert!(!windows_still("") && !windows_still(&line("UserPreferencesMask", "REG_BINARY", "9E")));
    }
}
