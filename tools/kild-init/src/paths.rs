//! Paths inside a root directory that is not ours, resolved as a chroot would.

use std::io::{self, ErrorKind};

use crate::fail::{Fail, Res, Why};

/// How many symbolic links one lookup follows, as Linux's MAXSYMLINKS.
const MAX_LINKS: usize = 40;

/// The absolute, cleaned form of a path: "/a/b". ".." stops at the root.
pub fn clean(p: &str) -> Res<String> {
    if p.contains('\0') {
        return Err(Fail::invalid("the path contains a NUL byte"));
    }
    let mut out: Vec<&str> = Vec::new();
    for part in p.split('/') {
        match part {
            "" | "." => {}
            ".." => drop(out.pop()),
            _ => out.push(part),
        }
    }
    Ok(format!("/{}", out.join("/")))
}

/// The directory and the last component of a cleaned path: ("/a", "b"), and ("/", "") for the root.
pub fn split(p: &str) -> (&str, &str) {
    let (dir, name) = p.rsplit_once('/').unwrap_or(("", p));
    (if dir.is_empty() { "/" } else { dir }, name)
}

pub fn base(p: &str) -> &str {
    match split(p).1 {
        "" => "/",
        name => name,
    }
}

pub fn join(dir: &str, name: &str) -> String {
    format!("{}/{name}", dir.trim_end_matches('/'))
}

/// The trees of a workload's root that are listed but never opened.
pub fn special(p: &str) -> bool {
    ["/proc", "/sys", "/dev"]
        .iter()
        .any(|s| p.strip_prefix(s).is_some_and(|rest| rest.is_empty() || rest.starts_with('/')))
}

/// Follows the symbolic links of `p` (all, or all but the last component with `keep_last`) and returns a path
/// with none left. An absolute target starts again at the root, so the result never leaves it. `link` says
/// where a link leads, and None for what is no link. The part that does not exist stays as it is.
pub fn resolve(p: &str, keep_last: bool, mut link: impl FnMut(&str) -> io::Result<Option<String>>) -> Res<String> {
    let mut todo: Vec<String> = p.split('/').rev().map(str::to_owned).collect();
    let mut done = "/".to_owned();
    let mut links = 0;
    while let Some(part) = todo.pop() {
        match part.as_str() {
            "" | "." => continue,
            ".." => {
                done = split(&done).0.to_owned();
                continue;
            }
            _ => {}
        }
        let next = join(&done, &part);
        if keep_last && todo.iter().all(|t| t.is_empty() || t == ".") {
            return Ok(next);
        }
        match link(&next) {
            Ok(None) => done = next,
            Err(e) if e.kind() == ErrorKind::NotFound => done = next,
            Err(e) => return Err(e).why(format!("open {next}")),
            Ok(Some(to)) => {
                links += 1;
                if links > MAX_LINKS {
                    return Err(Fail::precondition(format!("{p}: too many levels of symbolic links")));
                }
                if to.starts_with('/') {
                    "/".clone_into(&mut done);
                }
                todo.extend(to.split('/').rev().map(str::to_owned));
            }
        }
    }
    Ok(done)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cleans() {
        for (p, want) in [("", "/"), ("/", "/"), ("a//b/./c/", "/a/b/c"), ("/../../etc", "/etc"), ("/a/../b", "/b")] {
            assert_eq!(clean(p).unwrap(), want);
        }
        assert_eq!(clean("a\0b").unwrap_err().code, 3);
        assert_eq!((split("/a/b"), split("/a"), split("/")), (("/a", "b"), ("/", "a"), ("/", "")));
        assert_eq!((base("/a/b"), base("/"), join("/", "x"), join("/a", "x")), ("b", "/", "/x".into(), "/a/x".into()));
    }

    #[test]
    fn special_trees() {
        assert!(special("/proc") && special("/sys/kernel") && special("/dev/null"));
        assert!(!special("/process") && !special("/etc/proc") && !special("/"));
    }

    fn tree(p: &str) -> io::Result<Option<String>> {
        Ok(match p {
            "/etc/localtime" => Some("/usr/share/zoneinfo/UTC".into()),
            "/var/run" => Some("../run".into()),
            "/up" => Some("../../../etc".into()),
            "/loop" => Some("/loop".into()),
            "/dangling" => Some("/not/there".into()),
            "/file/x" => return Err(ErrorKind::NotADirectory.into()),
            p if p.starts_with("/not") => return Err(ErrorKind::NotFound.into()),
            _ => None,
        })
    }

    #[test]
    fn stays_inside() {
        let r = |p: &str| resolve(p, false, tree);
        assert_eq!(r("/etc/localtime").unwrap(), "/usr/share/zoneinfo/UTC");
        assert_eq!(r("/var/run/app.pid").unwrap(), "/run/app.pid");
        assert_eq!(r("/up/passwd").unwrap(), "/etc/passwd");
        assert_eq!(r("/dangling/a/b").unwrap(), "/not/there/a/b");
        assert_eq!(r("/").unwrap(), "/");
        assert_eq!(r("/loop").unwrap_err().code, 9);
        assert_eq!(r("/file/x").unwrap_err().code, 9);
        assert_eq!(resolve("/etc/localtime", true, tree).unwrap(), "/etc/localtime");
        assert_eq!(resolve("/var/run/", true, tree).unwrap(), "/var/run");
        assert_eq!(resolve("/var/run/x", true, tree).unwrap(), "/run/x");
    }
}
