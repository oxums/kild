//! `main` is C's and not Rust's: Rust's runtime aborts when a standard descriptor is closed and /dev/null is
//! missing, and a VM's first process starts just so when its initramfs has no /dev/console.
#![cfg_attr(target_os = "linux", no_main)]

#[cfg(target_os = "linux")]
#[unsafe(no_mangle)]
extern "C" fn main(argc: libc::c_int, argv: *const *const libc::c_char) -> libc::c_int {
    let args: Vec<String> = (0..usize::try_from(argc).unwrap_or(0))
        // SAFETY: the C runtime passes argc valid strings.
        .map(|i| unsafe { std::ffi::CStr::from_ptr(*argv.add(i)) }.to_string_lossy().into_owned())
        .collect();
    std::panic::catch_unwind(|| kild_init::run(&args)).unwrap_or(101)
}

#[cfg(not(target_os = "linux"))]
fn main() {
    eprintln!("kild-init runs inside a Linux microVM only");
    std::process::exit(1);
}
