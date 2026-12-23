//! Prepare: the disks, the network, the user and the files, everything the workload needs before it starts.

use std::fs::{self, File, Permissions};
use std::io::{ErrorKind, Read};
use std::os::unix::fs::{FileExt, MetadataExt, PermissionsExt, chown};
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use crate::boot::{CGROUP, log};
use crate::child::MAX_PASSWD;
use crate::fail::{Fail, Res, Why};
use crate::fill::{self, Job};
use crate::mounts::{self, DATA, DISK, FILES, IMAGE, NODEV, NOSUID, RDONLY, ROOT, VOLUMES};
use crate::proto::{Configure, Limit, Network, Prepared, Volume};
use crate::rules::disk;
use crate::users::{self, User};
use crate::{cgroup, net, paths, sys};

/// Sets everything up and returns the answer, with the workload's user in it. `again`: the VM was a template
/// whose disks are mounted, and `old` is the network it had.
pub fn prepare(c: &Configure, again: bool, old: Option<&Network>) -> Res<(Prepared, User)> {
    network(c, old)?;
    if !again {
        root_filesystem()?;
    } else if !c.volumes.is_empty() {
        return Err(Fail::precondition(
            "a VM that starts from a template has no volumes: its disks are the template's",
        ));
    }
    for i in 0..c.scratch.len() {
        fs::create_dir_all(mounts::scratch(i)).why("write to the writable disk (/dev/vdb)")?;
    }
    for (i, v) in c.volumes.iter().enumerate() {
        mount_volume(i, v)?;
    }
    let user = users::resolve(&c.user, image_file("/etc/passwd")?.as_deref(), image_file("/etc/group")?.as_deref())?;
    let mut done = Prepared { uid: user.uid, gid: user.gid, memory_total: memory_total(), ..Default::default() };
    for (i, v) in c.volumes.iter().enumerate().filter(|(_, v)| v.init && !v.read_only) {
        let at = volume_dir(i);
        let mut r = fill::initialise(&Job {
            image: Path::new(IMAGE),
            path: &v.path,
            volume: &at,
            data: &at.join(DATA),
            no_copy: v.no_copy,
            user: (user.uid, user.gid),
            owner: &v.owner,
            max_bytes: v.copy_max_bytes,
        })
        .map_err(|f| f.during(format!("prepare the new volume {}", v.name)))?;
        r.index = u32::try_from(i).unwrap_or(u32::MAX);
        done.volumes.push(r);
    }
    files(c)?;
    limit(CGROUP, &c.limit)?;
    open_files(c.no_file)?;
    Ok((done, user))
}

fn network(c: &Configure, old: Option<&Network>) -> Res<()> {
    for (key, value) in &c.sysctls {
        fs::write(net::sysctl(key)?, value).why(format!("set the sysctl {key}"))?;
    }
    net::loopback()?;
    if let Some(n) = c.network.as_option() {
        let was = old.map_or(n.mac.as_str(), |o| o.mac.as_str());
        net::configure(n, was).map_err(|f| f.during("set up the VM's network"))?;
    }
    Ok(())
}

/// The image, read-only, under a writable disk.
fn root_filesystem() -> Res<()> {
    let device = |n| format!("/dev/{}", disk(n));
    sys::mount(&device(0), IMAGE, "ext4", RDONLY, "").why("mount the disk with the image's files (/dev/vda)")?;
    sys::mount(&device(1), DISK, "ext4", 0, "discard").why("mount the writable disk (/dev/vdb)")?;
    let (upper, work) = (format!("{DISK}/upper"), format!("{DISK}/work"));
    for d in [&upper, &work] {
        fs::create_dir_all(d).why("write to the writable disk (/dev/vdb)")?;
    }
    // The merged root shows the upper directory's owner and mode: they are the image's.
    let m = fs::metadata(IMAGE).why("read the image's root")?;
    chown(&upper, Some(m.uid()), Some(m.gid())).why("write to the writable disk (/dev/vdb)")?;
    fs::set_permissions(&upper, Permissions::from_mode(m.mode() & 0o7777))
        .why("write to the writable disk (/dev/vdb)")?;
    let layers = format!("lowerdir={IMAGE},upperdir={upper},workdir={work}");
    sys::mount("overlay", ROOT, "overlay", 0, &layers).why("mount the image's files with the writable disk over them")
}

pub fn volume_dir(i: usize) -> PathBuf {
    Path::new(VOLUMES).join(i.to_string())
}

fn volume_device(i: usize) -> String {
    format!("/dev/{}", disk(i + 2))
}

fn mount_volume(i: usize, v: &Volume) -> Res<()> {
    let (at, device) = (volume_dir(i), volume_device(i));
    check_ext4(&device, v)?;
    fs::create_dir_all(&at).why("make a mount point")?;
    let flags = NOSUID | NODEV | if v.read_only { RDONLY } else { 0 };
    let target = at.to_string_lossy();
    sys::mount(&device, &target, "ext4", flags, "discard,errors=remount-ro").map_err(|e| match e.raw_os_error() {
        Some(libc::EROFS | libc::EACCES) if v.read_only => Fail::precondition(format!(
            "the volume {} was not closed cleanly the last time it was written to, and it cannot be repaired read-only. \
             Start a service that has it mounted writable once, then start this one again",
            v.name
        )),
        Some(libc::EROFS | libc::EACCES) => Fail::precondition(format!(
            "the disk of the volume {} is attached read-only, and the service wants to write to it",
            v.name
        )),
        _ => damaged(v, &crate::fail::text(&e)),
    })?;
    let data = at.join(DATA);
    if v.read_only {
        if !data.is_dir() {
            // Nothing was ever written to it: an empty directory in its place.
            sys::mount("tmpfs", &target, "tmpfs", NOSUID | NODEV, "size=64k,mode=755")
                .why("stand in for an empty volume")?;
            return fs::create_dir(&data).why("stand in for an empty volume");
        }
        return Ok(());
    }
    if let Err(f) = grow(i) {
        log(&format!("the volume {} keeps its old size: {}", v.name, f.message)); // it works all the same
    }
    match fs::create_dir(&data) {
        Err(e) if e.kind() != ErrorKind::AlreadyExists => Err(e).why(format!("write to the volume {}", v.name)),
        _ => Ok(()),
    }
}

fn damaged(v: &Volume, why: &str) -> Fail {
    Fail::precondition(format!(
        "the filesystem of the volume {} is damaged ({why}), so it was not mounted and nothing in it was changed. \
         Restore a backup of the volume, then start the service again. Without a backup: stop the service, copy the \
         volume's disk file to another machine or into a virtual one, and repair the copy there with `e2fsck -f`. Never \
         run that on the node itself: the disk's content comes from the service, and may be made to attack the program",
        v.name
    ))
}

/// Refuses a disk that is no ext4, or one the kernel marked as having errors: it would mount that and go on.
fn check_ext4(device: &str, v: &Volume) -> Res<()> {
    let mut sb = [0; 1024];
    let read = File::open(device).and_then(|f| f.read_exact_at(&mut sb, 1024));
    read.why(format!("read the disk of the volume {} ({device})", v.name))?;
    let u16_at = |i: usize| u16::from_le_bytes([sb[i], sb[i + 1]]);
    const MAGIC: u16 = 0xEF53;
    const ERRORS: u16 = 2;
    if u16_at(0x38) != MAGIC {
        return Err(damaged(v, "there is no ext4 on its disk"));
    }
    if u16_at(0x3a) & ERRORS != 0 {
        return Err(damaged(v, "the kernel found errors in it earlier"));
    }
    Ok(())
}

/// Grows a volume's filesystem to its device and returns its new size.
pub fn grow(i: usize) -> Res<u64> {
    let device = File::open(volume_device(i)).why("open the volume's disk")?;
    let mount = File::open(volume_dir(i)).why("open the volume")?;
    let block = mount.metadata().why("read the volume")?.blksize().max(1024);
    let size = sys::device_size(&device).why("read the size of the volume's disk")?;
    sys::resize_ext4(&mount, size / block).why(format!("grow the filesystem to {}", crate::rules::ibytes(size)))?;
    Ok(size / block * block)
}

/// The size of a volume's disk once it differs from `old`. The host changes it first and says so then, but the
/// two take different ways into the VM: it is waited for shortly.
pub fn new_device_size(i: usize, old: u64) -> u64 {
    let end = Instant::now() + Duration::from_secs(2);
    loop {
        let size = File::open(volume_device(i)).and_then(|f| sys::device_size(&f)).unwrap_or(0);
        if size != old || Instant::now() > end {
            return size;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

pub fn device_size(i: usize) -> u64 {
    File::open(volume_device(i)).and_then(|f| sys::device_size(&f)).unwrap_or(0)
}

/// A file of the image, None when it has none. Links in the image stay in the image.
fn image_file(path: &str) -> Res<Option<String>> {
    let at = |p: &str| Path::new(IMAGE).join(p.trim_start_matches('/'));
    let p = paths::resolve(path, false, |p| {
        let m = fs::symlink_metadata(at(p))?;
        Ok(if m.is_symlink() { Some(fs::read_link(at(p))?.to_string_lossy().into_owned()) } else { None })
    })?;
    if !at(&p).is_file() {
        return Ok(None);
    }
    let mut text = Vec::new();
    File::open(at(&p))
        .and_then(|f| f.take(MAX_PASSWD).read_to_end(&mut text))
        .why(format!("read the image's {path}"))?;
    Ok(Some(String::from_utf8_lossy(&text).into_owned()))
}

/// The files that are mounted into the workload. The contents of Configure.files are in place already.
fn files(c: &Configure) -> Res<()> {
    let dir = Path::new(FILES);
    for (i, f) in c.files.iter().enumerate() {
        let (p, mode) = (dir.join(i.to_string()), if f.mode & 0o7777 == 0 { 0o644 } else { f.mode & 0o7777 });
        chown(&p, Some(f.uid), Some(f.gid)).why(format!("give {} its owner", f.path))?;
        fs::set_permissions(&p, Permissions::from_mode(mode)).why(format!("give {} its mode", f.path))?;
    }
    names(&c.hostname, c.network.as_option())
}

/// Writes who the workload is and whom it asks for names. In place: a workload that runs has these very files mounted.
pub fn names(hostname: &str, network: Option<&Network>) -> Res<()> {
    let dir = Path::new(FILES);
    let mut hosts = network.map_or_else(Default::default, |n| n.hosts.clone());
    if hosts.is_empty() {
        let name = hostname;
        hosts = format!("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n127.0.1.1\t{name}\n").into();
    }
    fs::write("/etc/hosts", &hosts).why("write /etc/hosts")?; // for kild-init's own lookups (dial)
    fs::write(dir.join("hosts"), &hosts).why("write /etc/hosts")?;
    fs::write(dir.join("hostname"), format!("{hostname}\n")).why("write /etc/hostname")?;
    let resolv_conf = network.map_or_else(Default::default, |n| n.resolv_conf.clone());
    fs::write(dir.join("resolv.conf"), resolv_conf).why("write /etc/resolv.conf")
}

/// A cgroup with the workload's limits: when it runs out of memory, the VM and kild-init do not.
pub fn limit(dir: &str, l: &Limit) -> Res<()> {
    fs::create_dir_all(dir).why("make the workload's cgroup")?;
    for (file, value) in cgroup::limits(l) {
        match fs::write(format!("{dir}/{file}"), &value) {
            // A kernel without swap has no file for its limit.
            Err(e) if file == "memory.swap.max" && e.kind() == ErrorKind::NotFound => {}
            r => r.why(format!("set {file} to {value}"))?,
        }
    }
    Ok(())
}

/// No process may have a higher limit of open files than the kernel's own, which is 1048576 at first. The host's
/// is often higher, so that the setting allows more.
fn open_files(wanted: u64) -> Res<()> {
    const MOST: &str = "/proc/sys/fs/nr_open";
    let most = fs::read_to_string(MOST).why("read the kernel's limit of open files")?;
    if most.trim().parse::<u64>().is_ok_and(|most| wanted > most) {
        fs::write(MOST, wanted.to_string())
            .why(format!("allow {wanted} open files (noFile in the c/microvm settings)"))?;
    }
    Ok(())
}

fn memory_total() -> u64 {
    let text = fs::read_to_string("/proc/meminfo").unwrap_or_default();
    let line = text.lines().find_map(|l| l.strip_prefix("MemTotal:")).unwrap_or_default();
    line.trim().trim_end_matches("kB").trim().parse::<u64>().unwrap_or(0) * 1024
}

/// Writes every volume to its disk and unmounts it, until `end`. Returns what went wrong, for a person.
pub fn unmount(names: Vec<String>, end: Instant) -> String {
    let (tell, told) = std::sync::mpsc::channel();
    let count = names.len();
    // In a thread of its own: a disk that does not answer must not keep the VM from ending.
    let run = move || {
        for (i, name) in names.iter().enumerate() {
            let _ =
                tell.send(unmount_one(i, end).map_err(|f| format!("the volume {name} did not unmount: {}", f.message)));
        }
    };
    if std::thread::Builder::new().spawn(run).is_err() {
        return "the volumes were not unmounted: no thread could be started".to_owned();
    }
    let mut wrong = Vec::new();
    for _ in 0..count {
        match told.recv_timeout(end.saturating_duration_since(Instant::now())) {
            Ok(Ok(())) => {}
            Ok(Err(why)) => wrong.push(why),
            Err(_) => {
                wrong.push(
                    "the volumes were not all unmounted in time (stop timeout): their disks did not answer".to_owned(),
                );
                break;
            }
        }
    }
    wrong.join("; ")
}

fn unmount_one(i: usize, end: Instant) -> Res<()> {
    let at = volume_dir(i);
    // First, so that the data is on the disk even when something still holds the mount.
    File::open(&at).and_then(|d| sys::sync_filesystem(&d)).why("write it to its disk")?;
    loop {
        match sys::umount(&at.to_string_lossy(), 0) {
            Err(e) if e.raw_os_error() == Some(libc::EBUSY) && Instant::now() < end => {
                std::thread::sleep(Duration::from_millis(20));
            }
            r => return r.why("its data is on the disk, but it is still in use"),
        }
    }
}
