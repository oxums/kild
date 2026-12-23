//! What a workload's root looks like: containerd's default spec, as c/container uses it.

use crate::proto::Configure;

// mount(2)'s flags, spelled out so that the list is the same on every system the tests run on.
pub const RDONLY: u64 = 1;
pub const NOSUID: u64 = 2;
pub const NODEV: u64 = 4;
pub const NOEXEC: u64 = 8;
pub const STRICTATIME: u64 = 1 << 24;

// Where kild-init keeps things in its own root.
pub const IMAGE: &str = "/image";
pub const DISK: &str = "/disk";
pub const ROOT: &str = "/workload";
pub const VOLUMES: &str = "/volumes";
pub const FILES: &str = "/files";

/// Where Linux tells its boot id, and the file that is shown there in a VM that was copied (D359).
pub const BOOT_ID: &str = "/proc/sys/kernel/random/boot_id";
pub const BOOT_ID_FILE: &str = "/files/boot_id";

/// A volume's filesystem has the data in this directory: its lost+found is then never seen.
pub const DATA: &str = "data";

/// Where the content of Configure.scratch[i] is.
pub fn scratch(i: usize) -> String {
    format!("{DISK}/scratch/{i}")
}

#[derive(Debug, PartialEq)]
pub struct Mount {
    pub kind: &'static str,
    pub target: &'static str,
    pub flags: u64,
    pub data: String,
}

pub fn filesystems(shm_bytes: u64, nested: bool) -> Vec<Mount> {
    let m = |kind, target, flags, data: &str| Mount { kind, target, flags, data: data.to_owned() };
    let shm = if shm_bytes == 0 { 64 << 20 } else { shm_bytes };
    let mut all = vec![
        m("proc", "/proc", NOSUID | NOEXEC | NODEV, ""),
        m("tmpfs", "/dev", NOSUID | STRICTATIME, "mode=755,size=65536k"),
        m("devpts", "/dev/pts", NOSUID | NOEXEC, "newinstance,ptmxmode=0666,mode=0620,gid=5"),
        m("tmpfs", "/dev/shm", NOSUID | NOEXEC | NODEV, &format!("mode=1777,size={shm}")),
        m("mqueue", "/dev/mqueue", NOSUID | NOEXEC | NODEV, ""),
        m("sysfs", "/sys", NOSUID | NOEXEC | NODEV | if nested { 0 } else { RDONLY }, ""),
        m("tmpfs", "/run", NOSUID | STRICTATIME, "mode=755,size=65536k"),
    ];
    if nested {
        all.push(m("cgroup2", "/sys/fs/cgroup", NOSUID | NOEXEC | NODEV, ""));
    }
    all
}

/// Device nodes: name, major, minor.
pub const DEVICES: [(&str, u32, u32); 6] =
    [("null", 1, 3), ("zero", 1, 5), ("full", 1, 7), ("random", 1, 8), ("urandom", 1, 9), ("tty", 5, 0)];

pub const LINKS: [(&str, &str); 5] = [
    ("/dev/ptmx", "pts/ptmx"),
    ("/dev/fd", "/proc/self/fd"),
    ("/dev/stdin", "/proc/self/fd/0"),
    ("/dev/stdout", "/proc/self/fd/1"),
    ("/dev/stderr", "/proc/self/fd/2"),
];

pub const MASKED: [&str; 11] = [
    "/proc/acpi",
    "/proc/asound",
    "/proc/kcore",
    "/proc/keys",
    "/proc/latency_stats",
    "/proc/timer_list",
    "/proc/timer_stats",
    "/proc/sched_debug",
    "/sys/firmware",
    "/sys/devices/virtual/powercap",
    "/proc/scsi",
];

pub const READ_ONLY: [&str; 5] = ["/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"];

#[derive(Debug, PartialEq)]
pub struct Bind {
    pub source: String,
    pub target: String,
    pub read_only: bool,
    pub is_dir: bool,
}

/// The volumes, the file mounts and the network's files, in c/container's order.
pub fn binds(c: &Configure) -> Vec<Bind> {
    let file = |name: &str, target: &str| Bind {
        source: format!("{FILES}/{name}"),
        target: target.to_owned(),
        read_only: true,
        is_dir: false,
    };
    let mut out: Vec<Bind> = Vec::new();
    for (i, v) in c.volumes.iter().enumerate() {
        let source = format!("{VOLUMES}/{i}/{DATA}");
        out.push(Bind { source, target: v.path.clone(), read_only: v.read_only, is_dir: true });
    }
    out.extend(c.files.iter().enumerate().map(|(i, f)| file(&i.to_string(), &f.path)));
    let scratch =
        |(i, p): (usize, &String)| Bind { source: scratch(i), target: p.clone(), read_only: false, is_dir: true };
    out.extend(c.scratch.iter().enumerate().map(scratch));
    out.push(file("hosts", "/etc/hosts"));
    out.push(file("hostname", "/etc/hostname"));
    if !c.network.resolv_conf.is_empty() {
        out.push(file("resolv.conf", "/etc/resolv.conf"));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::proto::{File, Network, Volume};

    #[test]
    fn default_filesystems() {
        let m = filesystems(1 << 20, false);
        let targets: Vec<_> = m.iter().map(|m| m.target).collect();
        assert_eq!(targets, ["/proc", "/dev", "/dev/pts", "/dev/shm", "/dev/mqueue", "/sys", "/run"]);
        assert!(m[3].data.ends_with("size=1048576") && filesystems(0, false)[3].data.ends_with("size=67108864"));
        assert_eq!(m[5].flags & RDONLY, RDONLY);
        let nested = filesystems(0, true);
        assert!(nested[5].flags & RDONLY == 0 && nested.last().unwrap().target == "/sys/fs/cgroup");
        assert!(m.iter().all(|m| m.flags & NOSUID != 0));
    }

    #[test]
    fn bind_order() {
        let mut c = Configure {
            volumes: vec![
                Volume { path: "/data".into(), ..Default::default() },
                Volume { path: "/ro".into(), read_only: true, ..Default::default() },
            ],
            files: vec![File { path: "/etc/app.conf".into(), ..Default::default() }],
            ..Default::default()
        };
        let list = |c: &Configure| binds(c).into_iter().map(|b| (b.source, b.target, b.read_only)).collect::<Vec<_>>();
        let b = list(&c);
        assert_eq!(b[0], ("/volumes/0/data".into(), "/data".into(), false));
        assert_eq!(b[1], ("/volumes/1/data".into(), "/ro".into(), true));
        assert_eq!(b[2], ("/files/0".into(), "/etc/app.conf".into(), true));
        assert_eq!(b.len(), 5); // hosts and hostname; without a resolv.conf the image's own stays
        c.network = Network { resolv_conf: b"nameserver 10.0.0.1\n".to_vec(), ..Default::default() }.into();
        assert_eq!(list(&c)[5].1, "/etc/resolv.conf");
        c.scratch = vec!["/var/lib/buildkit".into()];
        assert_eq!(list(&c)[3], ("/disk/scratch/0".into(), "/var/lib/buildkit".into(), false));
    }
}
