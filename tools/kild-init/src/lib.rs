//! kild-init: the first process of a Kild microVM, and the server its host talks to (proto/kild/guest/v1).
//!
//! What can be decided without a kernel is portable and tested everywhere; the rest is Linux only.

pub mod cgroup;
pub mod fail;
pub mod frame;
pub mod mounts;
pub mod net;
pub mod paths;
pub mod rules;
pub mod users;

#[cfg(target_os = "linux")]
mod boot;
#[cfg(target_os = "linux")]
mod child;
#[cfg(target_os = "linux")]
mod conn;
#[cfg(target_os = "linux")]
mod dial;
#[cfg(target_os = "linux")]
mod exec;
#[cfg(target_os = "linux")]
mod files;
#[cfg(target_os = "linux")]
mod fill;
#[cfg(target_os = "linux")]
mod output;
#[cfg(target_os = "linux")]
mod renew;
#[cfg(target_os = "linux")]
mod server;
#[cfg(target_os = "linux")]
mod setup;
#[cfg(target_os = "linux")]
mod spawn;
#[cfg(target_os = "linux")]
mod sys;
#[cfg(target_os = "linux")]
mod vm;

#[allow(clippy::all, unused_imports)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/proto.rs"));
}

/// The messages of kild.guest.v1, and those of kild.files.v1 it uses.
pub mod proto {
    pub use super::generated::kild::files::v1 as files;
    pub use super::generated::kild::files::v1::__buffa::oneof::files_request::Op;
    pub use super::generated::kild::guest::v1::__buffa::oneof::{from_guest, open::What, to_guest};
    pub use super::generated::kild::guest::v1::*;
}

/// The name (argv[0]) kild-init gives itself for the process that becomes the workload or an exec.
pub const CHILD: &str = "kild-init-child";

#[cfg(target_os = "linux")]
pub fn run(args: &[String]) -> i32 {
    let arg = |i: usize| args.get(i).map(String::as_str);
    if arg(0) == Some(CHILD) {
        child::main(arg(1).unwrap_or_default());
    }
    // Decided before any argument is read: a VM's init is never the test server below.
    if std::process::id() == 1 {
        boot::init();
    }
    match (arg(1), arg(2), arg(3), arg(4), args.len()) {
        (Some("--version"), None, ..) => {
            println!("kild-init {}", env!("CARGO_PKG_VERSION"));
            0
        }
        (Some("--serve"), Some(socket), None, ..) => boot::serve(socket, None),
        (Some("--serve"), Some(socket), Some("--root"), Some(root), 5) => boot::serve(socket, Some(root)),
        _ => {
            eprintln!(
                "kild-init is the first process of a Kild microVM and does nothing here.\nFor tests: kild-init --serve <unix socket path> [--root <directory>]"
            );
            2
        }
    }
}
