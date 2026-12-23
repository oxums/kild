//! Small decisions with no kernel in them: versions, exit codes, the environment, finding a command.

use std::collections::HashSet;
use std::io;
use std::net::{IpAddr, Ipv4Addr};

use crate::fail::{Fail, Res, text};

/// The versions of kild.guest.v1 this kild-init speaks.
pub const VERSION: u32 = 1;
pub const OLDEST: u32 = 1;

/// The newest version both sides know.
pub fn choose_version(newest: u32, oldest: u32) -> Res<u32> {
    let ours = if OLDEST == VERSION { format!("version {VERSION}") } else { format!("versions {OLDEST} to {VERSION}") };
    if newest < OLDEST {
        return Err(Fail::precondition(format!(
            "the node's microVM component is older than this VM's kild-init: it speaks version {newest} of the guest protocol, \
             kild-init {ours}. Update Kild on the node, then start the service again"
        )));
    }
    if oldest > VERSION {
        return Err(Fail::precondition(format!(
            "this VM's kild-init is older than the node's microVM component: it speaks {ours} of the guest protocol, \
             the component needs {oldest} or newer. Start the service again, so that its VM gets the current kild-init"
        )));
    }
    Ok(newest.min(VERSION))
}

/// A wait status as a container's exit code: 128 and the signal when one ended the process.
pub fn exit_code(status: i32) -> i32 {
    match status & 0x7f {
        0 => (status >> 8) & 0xff,
        signal => 128 + signal,
    }
}

/// The environment as runc makes it: the last value of a name wins, and HOME comes from the user when it is unset.
pub fn environment(env: &[String], home: impl FnOnce() -> String) -> Res<Vec<String>> {
    let (mut seen, mut out) = (HashSet::new(), Vec::with_capacity(env.len() + 1));
    for kv in env.iter().rev() {
        // The text never holds the value: it may be a secret.
        let Some((name, value)) = kv.split_once('=').filter(|(n, _)| !n.is_empty()) else {
            return Err(Fail::invalid("an environment variable has no name or no '='"));
        };
        if kv.contains('\0') {
            return Err(Fail::invalid(format!("the environment variable {name:?} contains a NUL byte")));
        }
        if seen.insert(name) && !(name == "HOME" && value.is_empty()) {
            out.push(kv.clone());
        }
    }
    out.reverse();
    if !out.iter().any(|kv| kv.starts_with("HOME=")) {
        out.push(format!("HOME={}", home()));
    }
    Ok(out)
}

/// PATH when the environment has none.
const DEFAULT_PATH: &str = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";

/// Finds a command as Go's exec.LookPath does, in its words. `probe` says whether a file can be run.
pub fn look_path(command: &str, env: &[String], probe: impl Fn(&str) -> io::Result<()>) -> Result<String, String> {
    if command.contains('/') {
        return match probe(command) {
            Ok(()) => Ok(command.to_owned()),
            Err(e) if e.kind() == io::ErrorKind::NotFound => {
                Err(format!("exec: {command:?}: stat {command}: no such file or directory"))
            }
            Err(e) => Err(format!("exec: {command:?}: {}", text(&e))),
        };
    }
    let path = env.iter().find_map(|kv| kv.strip_prefix("PATH=")).unwrap_or(DEFAULT_PATH);
    let mut denied = false;
    for dir in path.split(':').filter(|d| d.starts_with('/') && !command.is_empty()) {
        let file = format!("{}/{command}", dir.trim_end_matches('/'));
        match probe(&file) {
            Ok(()) => return Ok(file),
            Err(e) => denied |= e.kind() == io::ErrorKind::PermissionDenied,
        }
    }
    Err(format!(
        "exec: {command:?}: {}",
        if denied { "permission denied" } else { "executable file not found in $PATH" }
    ))
}

/// What goes after kild-init's own text of why a command beside the workload did not start: the reason in
/// plain words, and the fix. look_path's texts begin with "exec: ", those of the exec itself with "exec <file>: ".
pub fn exec_advice(message: &str) -> &'static str {
    let reason = message.rsplit(": ").next().unwrap_or_default();
    if message.starts_with("change to the working directory ") {
        return ". Commands start in the service's working directory: it was deleted or moved, or the service's user \
                may not enter it. Restart the service, or correct its working directory";
    }
    match reason {
        "executable file not found in $PATH" => " (is it installed in the image?)",
        "no such file or directory" if message.starts_with("exec: ") => " (is it installed in the image?)",
        "no such file or directory" if message.starts_with("exec ") => {
            ". The file is there, but what it needs to start is not: the interpreter in a script's first line (such \
             as bash on Alpine, or any with Windows line endings), or the C library a program was built for. Save \
             scripts with LF line endings, and install the interpreter or use a program built for this image"
        }
        "permission denied" if message.starts_with("exec") => {
            ". The service's user may not run it: it is a directory, or it, a folder above it or its interpreter is \
             closed to that user. For a file, add RUN chmod 755 <file> to the Dockerfile"
        }
        "exec format error" => {
            ". It is a program for another processor, or a script without a first line such as #!/bin/sh. Use a build \
             for this machine's processor, or run the script with sh <file>"
        }
        "argument list too long" => {
            ". The command and the service's variables are too large together. Put large values into a file"
        }
        "resource temporarily unavailable" => {
            ". The service has as many processes as it may have. End some, or raise its process limit and deploy"
        }
        r if r.contains("out of memory") || r == "cannot allocate memory" => {
            ". The service's memory is used up. Raise its memory limit and deploy"
        }
        _ => ". Try again. If it stays, restart the service, which gives it a new VM",
    }
}

/// 1536 is "1.5 KiB", as go-humanize's IBytes writes it.
pub fn ibytes(n: u64) -> String {
    if n < 10 {
        return format!("{n} B");
    }
    let units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];
    let e = (n.ilog2() / 10) as usize;
    #[allow(clippy::cast_precision_loss)]
    let v = (n as f64 / (1u64 << (10 * e)) as f64 * 10.0 + 0.5).floor() / 10.0;
    if v < 10.0 { format!("{v:.1} {}", units[e]) } else { format!("{v:.0} {}", units[e]) }
}

/// The n-th virtio disk: 0 is vda, 26 is vdaa.
pub fn disk(n: usize) -> String {
    let last = char::from(b'a' + u8::try_from(n % 26).unwrap_or(0));
    if n < 26 { format!("vd{last}") } else { format!("{}{last}", disk(n / 26 - 1)) }
}

/// The cloud metadata address, also inside an IPv6 one. It is never dialled.
pub fn is_metadata(ip: IpAddr) -> bool {
    let v4 = match ip {
        IpAddr::V4(v4) => Some(v4),
        IpAddr::V6(v6) => v6.to_ipv4(),
    };
    v4 == Some(Ipv4Addr::new(169, 254, 169, 254))
}

/// The numbers of capability.h, in order.
const CAPABILITIES: [&str; 41] = [
    "CHOWN",
    "DAC_OVERRIDE",
    "DAC_READ_SEARCH",
    "FOWNER",
    "FSETID",
    "KILL",
    "SETGID",
    "SETUID",
    "SETPCAP",
    "LINUX_IMMUTABLE",
    "NET_BIND_SERVICE",
    "NET_BROADCAST",
    "NET_ADMIN",
    "NET_RAW",
    "IPC_LOCK",
    "IPC_OWNER",
    "SYS_MODULE",
    "SYS_RAWIO",
    "SYS_CHROOT",
    "SYS_PTRACE",
    "SYS_PACCT",
    "SYS_ADMIN",
    "SYS_BOOT",
    "SYS_NICE",
    "SYS_RESOURCE",
    "SYS_TIME",
    "SYS_TTY_CONFIG",
    "MKNOD",
    "LEASE",
    "AUDIT_WRITE",
    "AUDIT_CONTROL",
    "SETFCAP",
    "MAC_OVERRIDE",
    "MAC_ADMIN",
    "SYSLOG",
    "WAKE_ALARM",
    "BLOCK_SUSPEND",
    "AUDIT_READ",
    "PERFMON",
    "BPF",
    "CHECKPOINT_RESTORE",
];

/// "CAP_CHOWN"... as a bit mask.
pub fn capability_mask(names: &[String]) -> Res<u64> {
    names.iter().try_fold(0, |mask, name| {
        let short = name.strip_prefix("CAP_").unwrap_or(name);
        let bit = CAPABILITIES.iter().position(|c| *c == short);
        Ok(mask | 1 << bit.ok_or_else(|| Fail::invalid(format!("{name:?} is not a capability")))?)
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn versions() {
        assert_eq!(choose_version(1, 1), Ok(1));
        assert_eq!(choose_version(9, 1), Ok(VERSION));
        let host = choose_version(0, 0).unwrap_err();
        assert!(host.code == 9 && host.message.starts_with("the node's microVM component is older"), "{host:?}");
        let guest = choose_version(9, 2).unwrap_err();
        assert!(guest.code == 9 && guest.message.starts_with("this VM's kild-init is older"), "{guest:?}");
        assert!(host.message.contains("start the service again") && guest.message.contains("Start the service again"));
    }

    #[test]
    fn exit_codes() {
        assert_eq!(exit_code(0), 0);
        assert_eq!(exit_code(3 << 8), 3);
        assert_eq!(exit_code(255 << 8), 255);
        assert_eq!(exit_code(9), 137);
        assert_eq!(exit_code(11 | 0x80), 139); // with a core dump
    }

    fn strings(s: &[&str]) -> Vec<String> {
        s.iter().map(|s| (*s).to_owned()).collect()
    }

    #[test]
    fn environments() {
        let home = || "/home/app".to_owned();
        assert_eq!(
            environment(&strings(&["A=1", "B=2", "A=3"]), home).unwrap(),
            strings(&["B=2", "A=3", "HOME=/home/app"])
        );
        assert_eq!(environment(&strings(&["HOME=/x"]), home).unwrap(), strings(&["HOME=/x"]));
        assert_eq!(environment(&strings(&["HOME="]), home).unwrap(), strings(&["HOME=/home/app"]));
        assert_eq!(environment(&strings(&["A=b=c", "E="]), home).unwrap()[..2], strings(&["A=b=c", "E="]));
        for bad in ["secret", "=secret", "A=secret\0"] {
            assert!(!environment(&strings(&[bad]), home).unwrap_err().message.contains("secret"));
        }
    }

    #[test]
    fn commands() {
        let probe = |f: &str| match f {
            "/bin/sh" | "./run" | "/opt/bin/tool" => Ok(()),
            "/usr/bin/data" | "/etc/passwd" => Err(io::ErrorKind::PermissionDenied.into()),
            _ => Err(io::ErrorKind::NotFound.into()),
        };
        let find = |c: &str, path: &str| look_path(c, &strings(&[path]), probe);
        assert_eq!(find("sh", "PATH=/usr/bin:/bin").unwrap(), "/bin/sh");
        assert_eq!(find("sh", "X=1").unwrap(), "/bin/sh");
        assert_eq!(find("tool", "PATH=/opt/bin/").unwrap(), "/opt/bin/tool");
        assert_eq!(find("./run", "PATH=/bin").unwrap(), "./run");
        assert_eq!(find("run", "PATH=:.:/bin").unwrap_err(), "exec: \"run\": executable file not found in $PATH");
        assert_eq!(find("", "PATH=/bin").unwrap_err(), "exec: \"\": executable file not found in $PATH");
        assert_eq!(find("data", "PATH=/usr/bin").unwrap_err(), "exec: \"data\": permission denied");
        assert_eq!(find("/etc/passwd", "").unwrap_err(), "exec: \"/etc/passwd\": permission denied");
        assert_eq!(find("/no", "").unwrap_err(), "exec: \"/no\": stat /no: no such file or directory");
    }

    #[test]
    fn advice_for_an_exec() {
        let missing = " (is it installed in the image?)";
        for (message, want) in [
            ("exec: \"nope\": executable file not found in $PATH", missing),
            ("exec: \"/no\": stat /no: no such file or directory", missing),
            ("exec /run.sh: no such file or directory", "The file is there"),
            ("change to the working directory /app: no such file or directory", "working directory: it was deleted"),
            ("change to the working directory /app: permission denied", "may not enter it"),
            ("exec: \"/etc/passwd\": permission denied", "chmod 755"),
            ("exec /run.sh: permission denied", "chmod 755"),
            ("exec /run: exec format error", "another processor"),
            ("exec /run: argument list too long", "into a file"),
            ("exec /run: out of memory", "memory limit"),
            ("start a process: cannot allocate memory", "memory limit"),
            ("the new process ended before it could run its command (killed, or out of memory?)", "memory limit"),
            ("start a process: resource temporarily unavailable", "process limit"),
            ("join the workload's namespaces: operation not permitted", "restart the service"),
        ] {
            let advice = exec_advice(message);
            assert!(advice.contains(want), "{message}{advice}");
            assert_eq!(advice == missing, want == missing, "{message}{advice}");
        }
    }

    #[test]
    fn numbers_for_people_and_disks() {
        assert_eq!(ibytes(9), "9 B");
        assert_eq!(ibytes(82), "82 B");
        assert_eq!(ibytes(1536), "1.5 KiB");
        assert_eq!(ibytes(512 << 20), "512 MiB");
        assert_eq!(ibytes(1 << 30), "1.0 GiB");
        assert_eq!([disk(0), disk(2), disk(25), disk(26), disk(53)], ["vda", "vdc", "vdz", "vdaa", "vdbb"]);
    }

    #[test]
    fn metadata_address() {
        for ip in ["169.254.169.254", "::ffff:169.254.169.254", "::169.254.169.254"] {
            assert!(is_metadata(ip.parse().unwrap()), "{ip}");
        }
        for ip in ["169.254.169.253", "::1", "fe80::1"] {
            assert!(!is_metadata(ip.parse().unwrap()), "{ip}");
        }
    }

    #[test]
    fn capabilities() {
        assert_eq!(capability_mask(&strings(&["CAP_CHOWN", "CAP_SETFCAP", "KILL"])).unwrap(), 1 | 1 << 31 | 1 << 5);
        assert_eq!(CAPABILITIES[40], "CHECKPOINT_RESTORE");
        assert_eq!(capability_mask(&strings(&["CAP_ROOT"])).unwrap_err().code, 3);
    }
}
