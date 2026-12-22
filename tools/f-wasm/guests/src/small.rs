//! What std would bring: memory and a panic handler.

use core::alloc::{GlobalAlloc, Layout};
use core::arch::wasm32::{memory_grow, memory_size};
use core::cell::UnsafeCell;

// For memcmp, which the compiler calls.
#[link(name = "c")]
unsafe extern "C" {}

/// The host gets memory for what it passes in through this export.
#[unsafe(no_mangle)]
unsafe extern "C" fn cabi_realloc(old: *mut u8, old_len: usize, align: usize, len: usize) -> *mut u8 {
    if len == 0 {
        return align as *mut u8;
    }
    // SAFETY: the component model passes a valid alignment, and as the old
    // piece only what an earlier call returned.
    let at = unsafe {
        let layout = Layout::from_size_align_unchecked(old_len, align);
        if old_len == 0 { HEAP.alloc(Layout::from_size_align_unchecked(len, align)) } else { HEAP.realloc(old, layout, len) }
    };
    if at.is_null() {
        core::arch::wasm32::unreachable()
    }
    at
}

const PAGE: usize = 64 << 10;

/// Hands out memory front to back and takes back only the newest piece: an
/// instance answers one call and is thrown away.
struct Bump(UnsafeCell<(usize, usize)>); // the next free byte, the end of what we have

// SAFETY: a component has one thread.
unsafe impl Sync for Bump {}

#[global_allocator]
static HEAP: Bump = Bump(UnsafeCell::new((0, 0)));

// SAFETY: every piece lies between `next` and `end`, in pages that only this
// allocator grew, and no two overlap.
unsafe impl GlobalAlloc for Bump {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let (next, end) = unsafe { &mut *self.0.get() };
        let place = |next: usize| next.checked_next_multiple_of(layout.align())?.checked_add(layout.size());
        let Some(mut over) = place(*next) else { return core::ptr::null_mut() };
        if over > *end {
            // Another part of the program may have grown the memory meanwhile.
            let have = memory_size(0) * PAGE;
            if have != *end {
                (*next, *end) = (have, have);
                let Some(o) = place(have) else { return core::ptr::null_mut() };
                over = o;
            }
            let pages = (over - *end).div_ceil(PAGE);
            if memory_grow(0, pages) == usize::MAX {
                return core::ptr::null_mut();
            }
            *end += pages * PAGE;
        }
        *next = over;
        (over - layout.size()) as *mut u8
    }

    unsafe fn dealloc(&self, at: *mut u8, layout: Layout) {
        let (next, _) = unsafe { &mut *self.0.get() };
        if at as usize + layout.size() == *next {
            *next = at as usize;
        }
    }
}

#[panic_handler]
fn panic(_info: &core::panic::PanicInfo) -> ! {
    #[cfg(feature = "probe")]
    crate::web::print_error(_info.message().as_str().unwrap_or("panicked"));
    core::arch::wasm32::unreachable()
}
