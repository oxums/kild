//! The files of a cgroup v2 directory, read as core/telemetry/cgroup reads them on the host.

use crate::proto::{Limit, StatsReply};

/// One value of a "key value" file (memory.stat, memory.events); 0 when it is missing.
pub fn keyed(file: &str, key: &str) -> u64 {
    file.lines()
        .filter_map(|l| l.trim().split_once(' '))
        .find(|(k, _)| *k == key)
        .and_then(|(_, v)| v.trim().parse().ok())
        .unwrap_or(0)
}

/// A one-number file; "max" is 0 (no limit).
pub fn single(file: &str) -> u64 {
    file.trim().parse().unwrap_or(0)
}

/// avg10 of the "some" line of a pressure file.
pub fn pressure(file: &str) -> f64 {
    file.lines()
        .find_map(|l| l.strip_prefix("some "))
        .and_then(|l| l.split_whitespace().find_map(|f| f.strip_prefix("avg10=")))
        .and_then(|v| v.parse().ok())
        .unwrap_or(0.0)
}

/// The statistics of a cgroup; `read` gives a file's text ("" when it is missing).
pub fn stats(read: impl Fn(&str) -> String) -> StatsReply {
    let (current, events) = (single(&read("memory.current")), read("memory.events"));
    let inactive = keyed(&read("memory.stat"), "inactive_file");
    StatsReply {
        memory_bytes: if inactive < current { current - inactive } else { current },
        memory_limit_bytes: single(&read("memory.max")),
        pids: u32::try_from(single(&read("pids.current"))).unwrap_or(u32::MAX),
        oom_kills: keyed(&events, "oom_kill"),
        memory_high_bytes: single(&read("memory.high")),
        memory_high_events: keyed(&events, "high"),
        memory_pressure: pressure(&read("memory.pressure")),
        ..Default::default()
    }
}

/// What to write for a limit: (file, value).
pub fn limits(l: &Limit) -> Vec<(&'static str, String)> {
    let or_max = |n: u64| if n == 0 { "max".to_owned() } else { n.to_string() };
    vec![
        ("memory.max", or_max(l.memory_bytes)),
        ("memory.swap.max", "0".to_owned()),
        ("memory.high", or_max(l.memory_high_bytes)),
        ("memory.oom.group", u8::from(l.oom_group).to_string()),
        ("pids.max", or_max(l.pids.into())),
    ]
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_what_the_host_reads() {
        let s = stats(|f| {
            match f {
                "memory.current" => "300\n",
                "memory.stat" => "anon 10\ninactive_file 100\n",
                "memory.max" => "max\n",
                "memory.high" => "4096\n",
                "memory.events" => "low 0\nhigh 7\noom 1\noom_kill 2\noom_group_kill 9\n",
                "memory.pressure" => "some avg10=2.50 avg60=1.00 avg300=0.10 total=9\nfull avg10=1.00 total=1\n",
                "pids.current" => "3\n",
                _ => "",
            }
            .to_owned()
        });
        assert_eq!((s.memory_bytes, s.memory_limit_bytes, s.pids, s.oom_kills), (200, 0, 3, 2));
        assert_eq!((s.memory_high_bytes, s.memory_high_events, s.memory_pressure), (4096, 7, 2.5));
        assert_eq!(stats(|_| String::new()), StatsReply::default());
    }

    #[test]
    fn writes_limits() {
        let w = limits(&Limit { memory_bytes: 1 << 20, oom_group: true, ..Default::default() });
        assert!(w.contains(&("memory.max", "1048576".into())) && w.contains(&("memory.oom.group", "1".into())));
        assert!(w.contains(&("memory.high", "max".into())) && w.contains(&("pids.max", "max".into())));
        assert!(w.contains(&("memory.swap.max", "0".into())));
    }
}
