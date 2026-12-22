//! Who a workload runs as, out of the image's /etc/passwd and /etc/group.

use crate::fail::{Fail, Res};

#[derive(Debug, Clone, PartialEq, Default)]
pub struct User {
    pub uid: u32,
    pub gid: u32,
    pub groups: Vec<u32>,
}

/// An ID. The highest number is refused: to setresuid(2) it means "leave it as it is", which is root.
fn id(s: &str) -> Option<u32> {
    (!s.starts_with('+')).then(|| s.parse().ok()).flatten().filter(|n| *n != u32::MAX)
}

fn entries(file: &str) -> impl Iterator<Item = Vec<&str>> {
    file.lines().map(|l| l.trim().split(':').collect::<Vec<_>>()).filter(|f| f.len() >= 3 && !f[0].starts_with('#'))
}

/// Resolves "", "name", "uid", "name:group" or "uid:gid" as c/container does: a number alone is the user and
/// the group (nothing is looked up), a name brings its group and, as in Docker, the groups that list it.
/// `passwd` and `group` are None when the image has no such file.
pub fn resolve(user: &str, passwd: Option<&str>, group: Option<&str>) -> Res<User> {
    let user = if user.is_empty() { "0:0" } else { user };
    let (name, wanted) = user.split_once(':').map_or((user, None), |(n, g)| (n, Some(g)));
    if name.is_empty() || wanted.is_some_and(|g| g.is_empty() || g.contains(':')) {
        return Err(Fail::invalid(format!("the user {user:?} is not a name, a number, name:group or uid:gid")));
    }
    let missing = |what: &str, name: &str, file: &str, there: bool| {
        let why = if there {
            format!("is not in the image's {file}")
        } else {
            format!("needs {file}, which the image does not have")
        };
        Fail::precondition(format!(
            "the {what} {name:?} {why}. Set the service's user to a number (like 1000:1000), or add it to the image"
        ))
    };
    let mut out = User::default();
    if let Some(uid) = id(name) {
        (out.uid, out.gid) = (uid, uid);
    } else {
        let entry = entries(passwd.unwrap_or_default()).find(|f| f[0] == name && f.len() >= 4);
        let ids = entry.as_ref().and_then(|f| Some((id(f[2])?, id(f[3])?)));
        (out.uid, out.gid) = ids.ok_or_else(|| missing("user", name, "/etc/passwd", passwd.is_some()))?;
        out.groups.push(out.gid);
        if wanted.is_none() {
            let member = |f: &Vec<&str>| f.get(3).is_some_and(|m| m.split(',').any(|m| m == name));
            out.groups.extend(entries(group.unwrap_or_default()).filter(member).filter_map(|f| id(f[2])));
            out.groups.dedup();
        }
    }
    if let Some(wanted) = wanted {
        let find = || entries(group.unwrap_or_default()).find(|f| f[0] == wanted).and_then(|f| id(f[2]));
        out.gid = id(wanted).or_else(find).ok_or_else(|| missing("group", wanted, "/etc/group", group.is_some()))?;
        out.groups = vec![out.gid];
    }
    Ok(out)
}

/// The home directory runc gives a user: "/" when the image does not know it.
pub fn home(uid: u32, passwd: &str) -> String {
    let home = entries(passwd).find(|f| id(f[2]) == Some(uid)).and_then(|f| f.get(5).map(|h| (*h).to_owned()));
    home.unwrap_or_else(|| "/".to_owned())
}

/// A resolved user as the text the child process gets, "uid:gid:group,group", and back.
pub fn pack(u: &User) -> String {
    let groups: Vec<String> = u.groups.iter().map(u32::to_string).collect();
    format!("{}:{}:{}", u.uid, u.gid, groups.join(","))
}

pub fn unpack(s: &str) -> Option<User> {
    let mut parts = s.split(':');
    let (uid, gid) = (id(parts.next()?)?, id(parts.next()?)?);
    let groups = parts.next()?.split(',').filter(|g| !g.is_empty()).map(id).collect::<Option<_>>()?;
    Some(User { uid, gid, groups })
}

#[cfg(test)]
mod tests {
    use super::*;

    const PASSWD: &str = "root:x:0:0:root:/root:/bin/sh\n# note\nbroken\npostgres:x:999:998::/var/lib/postgresql:/bin/sh\nevil:x:4294967295:0::/:\n";
    const GROUP: &str = "root:x:0:\npostgres:x:998:\nssl-cert:x:101:other,postgres\nstaff:x:50:postgresql\n";

    fn ids(user: &str) -> Res<(u32, u32, Vec<u32>)> {
        resolve(user, Some(PASSWD), Some(GROUP)).map(|u| (u.uid, u.gid, u.groups))
    }

    #[test]
    fn resolves_like_c_container() {
        assert_eq!(ids(""), Ok((0, 0, vec![0])));
        assert_eq!(ids("1000"), Ok((1000, 1000, vec![])));
        assert_eq!(ids("1000:7"), Ok((1000, 7, vec![7])));
        assert_eq!(ids("postgres"), Ok((999, 998, vec![998, 101])));
        assert_eq!(ids("postgres:staff"), Ok((999, 50, vec![50])));
        assert_eq!(ids("postgres:12"), Ok((999, 12, vec![12])));
        assert_eq!(ids("5:staff"), Ok((5, 50, vec![50])));
    }

    #[test]
    fn refuses() {
        for (user, part) in
            [("nobody", "is not in the image's /etc/passwd"), ("postgres:none", "is not in the image's /etc/group")]
        {
            let e = ids(user).unwrap_err();
            assert!(e.code == 9 && e.message.contains(part), "{e:?}");
        }
        // The number that means "unchanged" would leave the workload root.
        for user in ["4294967295", "0:4294967295", "evil", "a:b:c", ":1", "1:", "-1", "+1"] {
            assert!(ids(user).is_err(), "{user}");
        }
        assert!(resolve("app", None, None).unwrap_err().message.contains("which the image does not have"));
        assert_eq!(resolve("33", None, None).unwrap().uid, 33);
    }

    #[test]
    fn homes_and_packing() {
        assert_eq!(home(999, PASSWD), "/var/lib/postgresql");
        assert_eq!(home(1, PASSWD), "/");
        for u in ["postgres", "7", "7:8"] {
            let u = resolve(u, Some(PASSWD), Some(GROUP)).unwrap();
            assert_eq!(unpack(&pack(&u)), Some(u));
        }
        assert_eq!(unpack("0"), None);
    }
}
