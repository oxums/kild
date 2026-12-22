//! A volume's first content (D71), by the rules of plugins/container/container/volinit.go: while the volume is
//! empty, the image's files at its path are copied into it with their owners and modes; without any there, its
//! root goes to the workload's user. Beyond c/container, hard links stay links and extended attributes come along.
//!
//! Nothing else writes to either side meanwhile (the workload has not started, the image is read-only), so plain
//! paths are safe once the links of the volume's path are resolved.

use std::collections::HashMap;
use std::fs::{self, DirBuilder, File, FileTimes, Metadata, OpenOptions, Permissions};
use std::io;
use std::os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt, PermissionsExt, lchown, symlink};
use std::path::{Path, PathBuf};

use crate::fail::{Fail, Res, Why};
use crate::proto::VolumeInit;
use crate::rules::ibytes;
use crate::{paths, sys};

/// Lies next to the volume's data while it is filled: what is there is then ours and unfinished.
const UNFINISHED: &str = ".kild-init-unfinished";

pub struct Job<'a> {
    pub image: &'a Path,
    /// The volume's path in the workload.
    pub path: &'a str,
    /// Where the volume's filesystem is mounted, and its directory the workload sees.
    pub volume: &'a Path,
    pub data: &'a Path,
    pub no_copy: bool,
    pub user: (u32, u32),
    /// "uid" or "uid:gid": wins over the image's and the user's.
    pub owner: &'a str,
    pub max_bytes: u64,
}

/// Fills an empty volume, once. A run that was cut short starts over.
pub fn initialise(j: &Job) -> Res<VolumeInit> {
    let marker = j.volume.join(UNFINISHED);
    let sync = || File::open(j.volume).and_then(|d| sys::sync_filesystem(&d)).why("write the volume to its disk");
    if marker.exists() {
        for e in fs::read_dir(j.data).why("read the volume")?.flatten() {
            let is_dir = e.file_type().is_ok_and(|t| t.is_dir());
            let gone = if is_dir { fs::remove_dir_all(e.path()) } else { fs::remove_file(e.path()) };
            gone.why("clear an unfinished copy out of the volume")?;
        }
    } else if fs::read_dir(j.data).why("read the volume")?.next().is_some() {
        let m = fs::metadata(j.data).why("read the volume")?;
        let owner = format!("{}:{}", m.uid(), m.gid());
        return Ok(VolumeInit { outcome: "had-data".into(), owner, ..Default::default() });
    }
    File::create(&marker).why("write to the volume")?;
    sync()?;
    let done = fill(j)?;
    sync()?;
    fs::remove_file(&marker).why("write to the volume")?;
    sync()?;
    Ok(done)
}

/// Mount.owner: a user alone is also the group.
fn parse_owner(s: &str) -> Res<Option<(u32, u32)>> {
    if s.is_empty() {
        return Ok(None);
    }
    let (u, g) = s.split_once(':').unwrap_or((s, s));
    match (u.parse(), g.parse()) {
        (Ok(u), Ok(g)) if u != u32::MAX && g != u32::MAX => Ok(Some((u, g))),
        _ => Err(Fail::invalid(format!("volume owner {s:?} must be numeric: uid or uid:gid, like 1000 or 1000:1000"))),
    }
}

/// The image's directory at `path`, with links followed inside the image only.
fn find(image: &Path, path: &str) -> Res<PathBuf> {
    let at = |p: &str| image.join(p.trim_start_matches('/'));
    let p = paths::resolve(&paths::clean(path)?, false, |p| {
        let m = fs::symlink_metadata(at(p))?;
        Ok(if m.is_symlink() { Some(fs::read_link(at(p))?.to_string_lossy().into_owned()) } else { None })
    })?;
    Ok(at(&p))
}

fn fill(j: &Job) -> Res<VolumeInit> {
    let forced = parse_owner(j.owner)?;
    let done = |outcome: &str, (uid, gid): (u32, u32), files, bytes| VolumeInit {
        outcome: outcome.to_owned(),
        owner: format!("{uid}:{gid}"),
        files,
        bytes,
        ..Default::default()
    };
    let source = match find(j.image, j.path) {
        // What is no directory (code 9) is as good as nothing there.
        Err(f) if f.code != 9 => return Err(f.during(format!("look up {} in the image", j.path))),
        found => found.ok().filter(|p| !j.no_copy && p.is_dir()),
    };
    let Some(source) = source else {
        let owner = forced.unwrap_or(j.user);
        lchown(j.data, Some(owner.0), Some(owner.1)).why("give the volume to the workload's user")?;
        return Ok(done("owned", owner, 0, 0));
    };

    let reading = || format!("read {} in the image", j.path);
    let mut size = 0;
    walk(&source, |_, m| {
        size += if m.is_file() { m.size() / m.nlink().max(1) } else { 0 }; // hard links share their bytes
        if j.max_bytes > 0 && size > j.max_bytes {
            return Err(Fail::precondition(format!(
                "the image holds more than {} at {}, above the copy limit (copyUpMaxMiB in the microVM settings). Raise copyUpMaxMiB, or \
                 turn volumes.copy_up off for this project (Settings → Config): the volume then starts empty, owned by the workload's user",
                ibytes(j.max_bytes),
                j.path
            )));
        }
        Ok(())
    })
    .map_err(|f| if f.code == 9 { f } else { f.during(reading()) })?;

    let copying = || format!("copy {} from the image into the volume", j.path);
    let (mut files, mut bytes) = (0, 0);
    let mut dirs: Vec<(PathBuf, PathBuf, Metadata)> = Vec::new(); // a read-only directory must still take its files
    let mut links: HashMap<(u64, u64), PathBuf> = HashMap::new();
    walk(&source, |rel, m| {
        let (from, to) =
            (source.join(rel), if rel.as_os_str().is_empty() { j.data.to_owned() } else { j.data.join(rel) });
        let kind = m.file_type();
        let first = (kind.is_file() && m.nlink() > 1).then(|| links.get(&(m.dev(), m.ino()))).flatten();
        let copy = || -> io::Result<u64> {
            if let Some(first) = first {
                fs::hard_link(first, &to)?;
            } else if kind.is_dir() {
                if to != j.data {
                    DirBuilder::new().mode(0o700).create(&to)?;
                }
            } else if kind.is_symlink() {
                symlink(fs::read_link(&from)?, &to)?;
                give(&from, &to, m, forced)?;
            } else {
                let mut out = OpenOptions::new().write(true).create_new(true).mode(0o600).open(&to)?;
                let n = io::copy(&mut File::open(&from)?, &mut out)?;
                give(&from, &to, m, forced)?;
                return Ok(n);
            }
            Ok(0)
        };
        if !kind.is_dir() && !kind.is_file() && !kind.is_symlink() {
            return Ok(()); // devices, FIFOs, sockets: never data a volume needs
        }
        bytes += copy().why(copying())?;
        files += 1;
        if kind.is_dir() {
            dirs.push((from, to, m.clone()));
        } else if m.nlink() > 1 {
            links.entry((m.dev(), m.ino())).or_insert(to);
        }
        Ok(())
    })?;
    for (from, to, m) in dirs.iter().rev() {
        give(from, to, m, forced).why(copying())?;
    }
    let root = dirs.first().map_or((0, 0), |(.., m)| (m.uid(), m.gid()));
    Ok(done("copied", forced.unwrap_or(root), files, bytes))
}

/// Gives a copy the owner, mode, attributes and times of what it is a copy of, in the order that keeps them:
/// a new owner clears set-ID bits and file capabilities.
fn give(from: &Path, to: &Path, m: &Metadata, owner: Option<(u32, u32)>) -> io::Result<()> {
    let (uid, gid) = owner.unwrap_or((m.uid(), m.gid()));
    lchown(to, Some(uid), Some(gid))?;
    if !m.is_symlink() {
        fs::set_permissions(to, Permissions::from_mode(m.mode() & 0o7777))?;
    }
    let (a, b) = (sys::cstr(from)?, sys::cstr(to)?);
    match sys::xattrs(&a) {
        Ok(all) => {
            for (name, value) in all.iter().filter(|(n, _)| !n.as_bytes().starts_with(b"trusted.")) {
                match sys::set_xattr(&b, name, value) {
                    Err(e) if matches!(e.raw_os_error(), Some(libc::ENOTSUP | libc::EPERM)) => {}
                    r => r?,
                }
            }
        }
        Err(e) if e.raw_os_error() == Some(libc::ENOTSUP) => {}
        Err(e) => return Err(e),
    }
    if !m.is_symlink() {
        let times = FileTimes::new().set_accessed(m.accessed()?).set_modified(m.modified()?);
        File::open(to)?.set_times(times)?;
    }
    Ok(())
}

/// Visits `root` (as "") and everything below it, a directory before what is in it. Links are not followed.
fn walk(root: &Path, mut visit: impl FnMut(&Path, &Metadata) -> Res<()>) -> Res<()> {
    let mut todo = vec![PathBuf::new()];
    while let Some(rel) = todo.pop() {
        let at = root.join(&rel);
        let m = fs::symlink_metadata(&at).why(format!("read {}", rel.display()))?;
        visit(&rel, &m)?;
        if m.is_dir() {
            for e in fs::read_dir(&at).why(format!("read {}", rel.display()))? {
                todo.push(rel.join(e.why(format!("read {}", rel.display()))?.file_name()));
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    struct Dirs(PathBuf);

    impl Dirs {
        fn new(name: &str) -> Self {
            let d = std::env::temp_dir().join(format!("kild-init-{name}-{}", std::process::id()));
            let _ = fs::remove_dir_all(&d);
            fs::create_dir_all(d.join("image/opt/app/sub")).unwrap();
            fs::create_dir_all(d.join("vol/data")).unwrap();
            Self(d)
        }

        fn run(&self, change: impl FnOnce(&mut Job)) -> Res<VolumeInit> {
            let (image, volume, data) = (self.0.join("image"), self.0.join("vol"), self.0.join("vol/data"));
            let mut j = Job {
                image: &image,
                path: "/app",
                volume: &volume,
                data: &data,
                no_copy: false,
                user: sys::ids(),
                owner: "",
                max_bytes: 0,
            };
            change(&mut j);
            initialise(&j)
        }
    }

    impl Drop for Dirs {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    #[test]
    fn copies_once_and_keeps_everything() {
        let d = Dirs::new("copy");
        let app = d.0.join("image/opt/app");
        symlink("/opt/app", d.0.join("image/app")).unwrap(); // absolute: inside the image, not on this machine
        fs::write(app.join("a"), "hello").unwrap();
        fs::set_permissions(app.join("a"), Permissions::from_mode(0o4751)).unwrap();
        fs::hard_link(app.join("a"), app.join("sub/b")).unwrap();
        symlink("../../../etc/passwd", app.join("link")).unwrap();
        let old = std::time::UNIX_EPOCH + std::time::Duration::from_secs(1_000_000);
        File::open(app.join("a")).unwrap().set_times(FileTimes::new().set_modified(old)).unwrap();
        fs::set_permissions(app.join("sub"), Permissions::from_mode(0o500)).unwrap();

        let r = d.run(|_| {}).unwrap();
        let (uid, gid) = sys::ids();
        assert_eq!((r.outcome.as_str(), r.files, r.bytes, r.owner), ("copied", 5, 5, format!("{uid}:{gid}")));
        let data = d.0.join("vol/data");
        let a = fs::metadata(data.join("a")).unwrap();
        assert_eq!((a.mode() & 0o7777, a.modified().unwrap(), a.nlink()), (0o4751, old, 2));
        assert_eq!(fs::metadata(data.join("sub/b")).unwrap().ino(), a.ino());
        assert_eq!(fs::metadata(data.join("sub")).unwrap().mode() & 0o777, 0o500);
        assert_eq!(fs::read_link(data.join("link")).unwrap(), Path::new("../../../etc/passwd"));
        assert!(!d.0.join("vol").join(UNFINISHED).exists());

        fs::write(data.join("a2"), "mine").unwrap();
        assert_eq!(d.run(|_| {}).unwrap().outcome, "had-data");
        assert!(data.join("a2").exists());
        for p in [app.join("sub"), data.join("sub")] {
            fs::set_permissions(p, Permissions::from_mode(0o700)).unwrap(); // so that they can be removed
        }
    }

    #[test]
    fn starts_over_after_a_crash() {
        let d = Dirs::new("crash");
        fs::rename(d.0.join("image/opt/app"), d.0.join("image/app")).unwrap();
        fs::write(d.0.join("image/app/a"), "whole").unwrap();
        fs::write(d.0.join("vol").join(UNFINISHED), "").unwrap();
        fs::write(d.0.join("vol/data/a"), "wh").unwrap();
        symlink("/etc", d.0.join("vol/data/sub")).unwrap(); // another image's: never written through
        assert_eq!(d.run(|_| {}).unwrap().outcome, "copied");
        assert_eq!(fs::read(d.0.join("vol/data/a")).unwrap(), b"whole");
        assert!(!fs::symlink_metadata(d.0.join("vol/data/sub")).unwrap().is_symlink());
    }

    #[test]
    fn owned_without_files_and_limits() {
        let d = Dirs::new("owned");
        assert_eq!(d.run(|_| {}).unwrap().outcome, "owned"); // /app is not in the image
        assert_eq!(d.run(|j| (j.path, j.no_copy) = ("/opt/app", true)).unwrap().outcome, "owned");
        fs::write(d.0.join("image/opt/file"), "x").unwrap();
        assert_eq!(d.run(|j| j.path = "/opt/file/below").unwrap().outcome, "owned");
        assert_eq!(d.run(|j| j.owner = "app").unwrap_err().code, 3);
        fs::write(d.0.join("image/opt/app/big"), vec![0; 2048]).unwrap();
        let e = d.run(|j| (j.path, j.max_bytes) = ("/opt/app", 1024)).unwrap_err();
        assert!(e.message.contains("more than 1.0 KiB at /opt/app"), "{e:?}");
        assert_eq!(d.run(|j| j.path = "/opt/app").unwrap().outcome, "copied"); // the failed run left it unfinished
    }

    #[test]
    fn owners() {
        assert_eq!(parse_owner("").unwrap(), None);
        assert_eq!(parse_owner("5").unwrap(), Some((5, 5)));
        assert_eq!(parse_owner("5:6").unwrap(), Some((5, 6)));
        for bad in ["a", "1:", "4294967295", "1:4294967295", "-1"] {
            assert!(parse_owner(bad).is_err(), "{bad}");
        }
    }
}
