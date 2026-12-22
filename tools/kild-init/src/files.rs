//! The file calls of kild.files.v1 on the workload's root, by the rules of sdk/go/fsroot.
//!
//! Every open goes through openat2 with the workload's root as "/" and without links: they were followed before,
//! one by one, so a path can be compared with /proc, /sys and /dev, and a link the workload puts there meanwhile
//! is an error and not a way out.

use std::collections::BTreeMap;
use std::fs::{self, File, Metadata, Permissions};
use std::io::{self, ErrorKind, Read, Seek, SeekFrom, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::path::Path;

use crate::conn::Conn;
use crate::fail::{Fail, Res, Why};
use crate::frame::{CHUNK, MAX_FRAME};
use crate::paths::{self, base, join, split};
use crate::proto::files::{
    FileInfo, FilesRequest, FilesResponse, ReadFileRequest, ReadFileResponse, WriteFileResponse, WriteStart,
};
use crate::proto::{Done, Op};
use crate::sys;
use crate::vm::Vm;

/// The most entries of one listing, as in fsroot.
const LIST_LIMIT: usize = 10_000;

/// A listing stays well under a message's limit.
const LIST_BYTES: usize = MAX_FRAME / 2;

pub struct Tree {
    root: File,
}

fn follows(f: &File) -> io::Result<Option<String>> {
    Ok(if f.metadata()?.is_symlink() { Some(sys::read_link(f)?) } else { None })
}

fn refuse_special(p: &str) -> Res<()> {
    if paths::special(p) {
        return Err(Fail::denied(format!("{p} is a kernel or device tree: it is listed but never opened")));
    }
    Ok(())
}

fn info(name: &str, path: &str, m: &Metadata) -> FileInfo {
    let t = m.file_type();
    FileInfo {
        name: name.to_owned(),
        size: m.size(),
        mode: m.mode() & 0o7777,
        modified_ms: m.mtime().saturating_mul(1000).saturating_add(m.mtime_nsec() / 1_000_000),
        uid: m.uid(),
        gid: m.gid(),
        is_dir: t.is_dir(),
        is_link: t.is_symlink(),
        special: !(t.is_dir() || t.is_file() || t.is_symlink()) || paths::special(path),
        ..Default::default()
    }
}

/// The path by which this process reaches an open descriptor again, for calls that take no O_PATH descriptor.
fn again(f: &File) -> String {
    format!("/proc/self/fd/{}", f.as_raw_fd())
}

impl Tree {
    pub fn open(vm: &Vm) -> Res<Self> {
        let run = vm.running()?;
        let root = match &vm.plain {
            None => format!("/proc/{}/root", run.pid),
            Some(root) => root.to_string_lossy().into_owned(),
        };
        let root = Self::at(Path::new(&root))?;
        // The number could be another process's by now, had the workload ended meanwhile.
        if crate::spawn::ended(&run.pidfd) {
            return Err(Fail::precondition("the workload is not running"));
        }
        Ok(root)
    }

    fn at(dir: &Path) -> Res<Self> {
        let flags = libc::O_PATH | libc::O_DIRECTORY;
        let open = std::os::unix::fs::OpenOptionsExt::custom_flags(File::options().read(true), flags).open(dir);
        Ok(Self { root: open.why("open the workload's root")? })
    }

    /// Opens what a path stands for without following a link at its end.
    fn look(&self, p: &str) -> io::Result<File> {
        sys::open_in(&self.root, p, libc::O_PATH | libc::O_NOFOLLOW, 0)
    }

    fn resolve(&self, p: &str, keep_last: bool) -> Res<String> {
        paths::resolve(&paths::clean(p)?, keep_last, |p| follows(&self.look(p)?))
    }

    /// The directory a path is in.
    fn parent(&self, p: &str) -> Res<File> {
        let dir = split(p).0;
        sys::open_in(&self.root, dir, libc::O_PATH | libc::O_DIRECTORY, 0).why(format!("open {dir}"))
    }

    fn stat(&self, p: &str, name: &str) -> Res<FileInfo> {
        let m = self.look(p).and_then(|f| f.metadata()).why(format!("stat {p}"))?;
        Ok(info(name, p, &m))
    }

    /// A file of a known, small size.
    pub fn read_small(&self, p: &str, max: u64) -> Res<Vec<u8>> {
        let p = self.resolve(p, false)?;
        let mut out = Vec::new();
        let f = sys::open_in(&self.root, &p, libc::O_RDONLY | libc::O_NONBLOCK, 0);
        f.and_then(|f| f.take(max).read_to_end(&mut out)).why(format!("read {p}"))?;
        Ok(out)
    }

    pub fn run(&self, r: &FilesRequest) -> Res<FilesResponse> {
        let one = |info: FileInfo| FilesResponse { info: info.into(), ..Default::default() };
        match &r.op {
            Some(Op::List(op)) => self.list(&op.path, op.limit as usize),
            Some(Op::Stat(op)) => self.stat(&self.resolve(&op.path, false)?, base(&paths::clean(&op.path)?)).map(one),
            Some(Op::Mkdir(op)) => self.mkdir(&op.path, op.mode & 0o7777, op.parents).map(one),
            Some(Op::Rename(op)) => {
                Ok(self.rename(&op.from, &op.to, op.overwrite)?.map_or_else(FilesResponse::default, one))
            }
            Some(Op::Remove(op)) => self.remove(&op.path, op.recursive).map(|()| FilesResponse::default()),
            Some(Op::Chmod(op)) => {
                let p = self.resolve(&op.path, false)?;
                refuse_special(&p)?;
                let mode = Permissions::from_mode(op.mode & 0o7777);
                self.look(&p).and_then(|f| fs::set_permissions(again(&f), mode)).why(format!("chmod {p}"))?;
                self.stat(&p, base(&p)).map(one)
            }
            None => Err(Fail::invalid("FilesRequest needs an op: list, stat, mkdir, rename, remove or chmod")),
        }
    }

    fn list(&self, path: &str, limit: usize) -> Res<FilesResponse> {
        let p = self.resolve(path, false)?;
        refuse_special(&p)?;
        let limit = if limit == 0 { LIST_LIMIT } else { limit.min(LIST_LIMIT) };
        let dir = sys::open_in(&self.root, &p, libc::O_RDONLY | libc::O_DIRECTORY, 0).why(format!("open {p}"))?;
        // Only the first `limit` names stay in memory, however many the directory has.
        let mut names = BTreeMap::new();
        let mut truncated = false;
        for e in fs::read_dir(again(&dir)).why(format!("read {p}"))? {
            names.insert(e.why(format!("read {p}"))?.file_name(), ());
            if names.len() > limit {
                names.pop_last();
                truncated = true;
            }
        }
        let (mut entries, mut bytes) = (Vec::with_capacity(names.len()), 0);
        for name in names.into_keys() {
            let Some(e) = self.entry(&dir, &p, &name.to_string_lossy()) else { continue }; // it vanished meanwhile
            bytes += 64 + e.name.len() + e.link_target.len();
            if bytes > LIST_BYTES {
                truncated = true;
                break;
            }
            entries.push(e);
        }
        Ok(FilesResponse { entries, truncated, ..Default::default() })
    }

    /// Describes an entry without following it, but says whether a link leads to a directory, so that a browser
    /// can open it.
    fn entry(&self, dir: &File, parent: &str, name: &str) -> Option<FileInfo> {
        let p = join(parent, name);
        let f = sys::open_in(dir, name, libc::O_PATH | libc::O_NOFOLLOW, 0).ok()?;
        let mut i = info(name, &p, &f.metadata().ok()?);
        if i.is_link {
            i.link_target = sys::read_link(&f).unwrap_or_default();
            let to = self.resolve(&p, false).ok().and_then(|p| self.look(&p).ok());
            i.is_dir = to.and_then(|f| f.metadata().ok()).is_some_and(|m| m.is_dir());
        }
        Some(i)
    }

    /// Gives a new file or directory its parent directory's owner, when this process can.
    fn inherit(&self, p: &str) {
        let parent = self.parent(p).ok().and_then(|d| d.metadata().ok());
        if let (Some(m), Ok(f)) = (parent, self.look(p))
            && sys::ids().0 == 0
        {
            let _ = sys::chown_fd(&f, m.uid(), m.gid());
        }
    }

    fn mkdir(&self, path: &str, mode: u32, parents: bool) -> Res<FileInfo> {
        let mut p = self.resolve(path, true)?;
        refuse_special(&p)?;
        if p == "/" {
            return Err(Fail::exists("the root always exists"));
        }
        let make = |p: &str| -> io::Result<()> {
            let dir = sys::open_in(&self.root, split(p).0, libc::O_PATH | libc::O_DIRECTORY, 0)?;
            sys::mkdir_at(&dir, split(p).1, if mode == 0 { 0o755 } else { mode })?;
            self.inherit(p);
            Ok(())
        };
        if parents {
            // One at a time, so that each new directory gets the owner of the one it is in.
            let mut at = "/".to_owned();
            for part in p.split('/').filter(|c| !c.is_empty()) {
                at = self.resolve(&join(&at, part), false)?;
                match make(&at) {
                    Err(e) if e.kind() != ErrorKind::AlreadyExists => return Err(e).why(format!("mkdir {at}")),
                    _ => {}
                }
            }
            p = at;
        } else {
            make(&p).why(format!("mkdir {p}"))?;
        }
        self.stat(&p, base(&p))
    }

    fn rename(&self, from: &str, to: &str, overwrite: bool) -> Res<Option<FileInfo>> {
        let (from, to) = (self.resolve(from, true)?, self.resolve(to, true)?);
        for p in [&from, &to] {
            if p == "/" {
                return Err(Fail::invalid("the root cannot be renamed or replaced"));
            }
            refuse_special(p)?;
        }
        if from == to {
            return Ok(None);
        }
        if to.strip_prefix(&from).is_some_and(|rest| rest.starts_with('/')) {
            return Err(Fail::invalid(format!("cannot move {from} into itself")));
        }
        let (a, b) = (self.parent(&from)?, self.parent(&to)?);
        sys::rename_at((&a, split(&from).1), (&b, split(&to).1), overwrite).map_err(|e| match e.kind() {
            ErrorKind::AlreadyExists if !overwrite => Fail::exists(format!("{to} already exists")),
            _ => Fail::io(&e, format!("rename {from} to {to}")),
        })?;
        Ok(self.entry(&b, split(&to).0, split(&to).1))
    }

    fn remove(&self, path: &str, recursive: bool) -> Res<()> {
        let p = self.resolve(path, true)?;
        if p == "/" {
            return Err(Fail::invalid("the root cannot be removed; remove what is inside it"));
        }
        refuse_special(&p)?;
        let is_dir = self.look(&p).and_then(|f| f.metadata()).why(format!("remove {p}"))?.is_dir();
        let dir = self.parent(&p)?;
        let r = if is_dir && recursive {
            // std opens each directory below without following links.
            fs::remove_dir_all(format!("{}/{}", again(&dir), split(&p).1))
        } else {
            sys::unlink_at(&dir, split(&p).1, is_dir)
        };
        match r {
            Err(e) if e.kind() == ErrorKind::DirectoryNotEmpty && !recursive => {
                Err(Fail::precondition(format!("{p} is not empty: remove it recursively")))
            }
            r => r.why(format!("remove {p}")),
        }
    }

    pub fn read(&self, conn: &Conn, r: &ReadFileRequest) -> Res<()> {
        let p = self.resolve(&r.path, false)?;
        refuse_special(&p)?;
        let m = self.look(&p).and_then(|f| f.metadata()).why(format!("open {p}"))?;
        if m.is_dir() {
            return Err(Fail::precondition(format!("{p} is a directory")));
        }
        if !m.is_file() {
            let why = "is not a regular file (a device, socket or pipe): it is never opened";
            return Err(Fail::denied(format!("{p} {why}")));
        }
        // O_NONBLOCK: a pipe the workload puts there now does not hold this thread.
        let flags = libc::O_RDONLY | libc::O_NONBLOCK | libc::O_NOCTTY;
        let mut f = sys::open_in(&self.root, &p, flags, 0).why(format!("open {p}"))?;
        if r.offset > 0 {
            f.seek(SeekFrom::Start(r.offset.unsigned_abs())).why(format!("read {p}"))?;
        }
        let mut left = if r.length > 0 { r.length.unsigned_abs() } else { u64::MAX };
        let mut first = Some(info(base(&p), &p, &m));
        loop {
            let mut data = Vec::with_capacity(CHUNK.min(usize::try_from(left).unwrap_or(CHUNK)));
            (&mut f).take(left.min(CHUNK as u64)).read_to_end(&mut data).why(format!("read {p}"))?;
            left -= data.len() as u64;
            let end = data.len() < CHUNK || left == 0;
            if !data.is_empty() || first.is_some() {
                let m = ReadFileResponse { info: first.take().into(), data, ..Default::default() };
                if conn.send(m).is_err() {
                    return Ok(());
                }
            }
            if end {
                if conn.send(Done {}).is_ok() {
                    conn.finish();
                    conn.wait_hang_up();
                }
                return Ok(());
            }
        }
    }

    pub fn write(&self, conn: &Conn, version: u32, w: &WriteStart) -> Res<()> {
        let p = self.resolve(&w.path, false)?;
        if p == "/" {
            return Err(Fail::precondition("the root is a directory"));
        }
        refuse_special(&p)?;
        let existed = match self.look(&p).and_then(|f| f.metadata()) {
            Ok(m) if !m.is_file() => return Err(Fail::precondition(format!("{p} is not a regular file"))),
            found => found.is_ok(),
        };
        let mut flags = libc::O_WRONLY | libc::O_CREAT | libc::O_NONBLOCK | libc::O_NOCTTY;
        if w.exclusive {
            flags |= libc::O_EXCL;
        }
        if w.truncate {
            flags |= libc::O_TRUNC;
        }
        let mode = if w.mode & 0o7777 == 0 { 0o644 } else { w.mode & 0o7777 };
        let mut f = sys::open_in(&self.root, &p, flags, mode).why(format!("open {p}"))?;
        if !existed {
            self.inherit(&p);
        }
        if w.offset > 0 {
            f.seek(SeekFrom::Start(w.offset.unsigned_abs())).why(format!("write {p}"))?;
        }
        if conn.send(Vm::opened(version)).is_err() {
            return Ok(());
        }
        conn.upload(|d| f.write_all(&d).why(format!("write {p}")))?;
        drop(f);
        let done = WriteFileResponse { info: self.stat(&p, base(&p))?.into(), ..Default::default() };
        let _ = conn.send(done);
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::proto::files::{ChmodOp, ListOp, MkdirOp, RemoveOp, RenameOp, StatOp};
    use std::os::unix::fs::symlink;

    fn tree(name: &str) -> (std::path::PathBuf, Tree) {
        let d = std::env::temp_dir().join(format!("kild-init-files-{name}-{}", std::process::id()));
        let _ = fs::remove_dir_all(&d);
        fs::create_dir_all(d.join("etc")).unwrap();
        let t = Tree::at(&d).unwrap();
        (d, t)
    }

    fn run(t: &Tree, op: impl Into<Op>) -> Res<FilesResponse> {
        t.run(&FilesRequest { op: Some(op.into()), ..Default::default() })
    }

    #[test]
    fn links_stay_inside() {
        let (d, t) = tree("links");
        fs::write(d.join("etc/a"), "in").unwrap();
        symlink("/etc", d.join("abs")).unwrap();
        symlink("../../../../../../etc/a", d.join("up")).unwrap();
        symlink("/loop", d.join("loop")).unwrap();
        let stat = |p: &str| run(&t, StatOp { path: p.into(), ..Default::default() });
        assert_eq!(stat("/abs/a").unwrap().info.size, 2);
        assert_eq!(stat("/up").unwrap().info.name, "up");
        assert_eq!(stat("/up").unwrap().info.size, 2);
        assert_eq!(stat("/abs/passwd").unwrap_err().code, 5);
        assert_eq!(stat("/loop").unwrap_err().code, 9);
        assert_eq!(stat("/etc/a/b").unwrap_err().code, 9);
        assert_eq!(t.read_small("/up", 10).unwrap(), b"in");

        let list = run(&t, ListOp { path: "/".into(), ..Default::default() }).unwrap();
        let names: Vec<_> = list.entries.iter().map(|e| (e.name.as_str(), e.is_link, e.is_dir)).collect();
        assert_eq!(names, [("abs", true, true), ("etc", false, true), ("loop", true, false), ("up", true, false)]);
        let list = run(&t, ListOp { path: "/".into(), limit: 2, ..Default::default() }).unwrap();
        assert!(list.truncated && list.entries.len() == 2 && list.entries[0].name == "abs");
        fs::remove_dir_all(d).unwrap();
    }

    #[test]
    fn changes_and_their_errors() {
        let (d, t) = tree("ops");
        let mkdir = |p: &str, parents| run(&t, MkdirOp { path: p.into(), parents, mode: 0o700, ..Default::default() });
        assert_eq!(mkdir("/a/b", false).unwrap_err().code, 5);
        assert_eq!(mkdir("/a/b/c", true).unwrap().info.mode, 0o700);
        assert_eq!(mkdir("/a/b", false).unwrap_err().code, 6);
        assert!(mkdir("/a/b", true).is_ok());
        assert_eq!(mkdir("/", true).unwrap_err().code, 6);
        assert_eq!(mkdir("/proc/x", false).unwrap_err().code, 7);

        fs::write(d.join("f"), "x").unwrap();
        fs::write(d.join("g"), "y").unwrap();
        let mv = |from: &str, to: &str, overwrite| {
            run(&t, RenameOp { from: from.into(), to: to.into(), overwrite, ..Default::default() })
        };
        assert_eq!(mv("/f", "/g", false).unwrap_err(), Fail::exists("/g already exists"));
        assert_eq!(mv("/f", "/g", true).unwrap().info.name, "g");
        assert_eq!(mv("/a", "/a/b/c/d", false).unwrap_err().code, 3);
        assert_eq!(mv("/none", "/x", false).unwrap_err().code, 5);
        assert!(!mv("/g", "/g", false).unwrap().info.is_set());

        assert_eq!(
            run(&t, ChmodOp { path: "/g".into(), mode: 0o4711, ..Default::default() }).unwrap().info.mode,
            0o4711
        );
        let rm = |p: &str, recursive| run(&t, RemoveOp { path: p.into(), recursive, ..Default::default() });
        assert_eq!(rm("/a", false).unwrap_err(), Fail::precondition("/a is not empty: remove it recursively"));
        symlink("/etc", d.join("a/link")).unwrap();
        assert!(rm("/a", true).is_ok() && !d.join("a").exists() && d.join("etc").exists());
        assert_eq!(rm("/a", true).unwrap_err().code, 5);
        assert_eq!(rm("/", true).unwrap_err().code, 3);
        assert!(rm("/g", false).is_ok());
        assert_eq!(t.run(&FilesRequest::default()).unwrap_err().code, 3);
        fs::remove_dir_all(d).unwrap();
    }
}
