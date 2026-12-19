//! counter_substituted.rs — the SUBSTITUTED binary of
//! `test_a_substituted_binary_fails_host_trace_conformance`.
//!
//! It is `counter.rs` with one deliberate difference, marked SUBSTITUTION
//! below: it counts in the neighbouring storage slot (the calldata word with
//! its lowest bit flipped). It makes the same host calls, in the same order,
//! with the same names, and returns the same result, so a replay that
//! compared only hook names would serve it `counter_trace.json`'s recorded
//! values and call it conforming. Only the arguments tell the two apart.
//!
//! The rest of this header is counter.rs's own:
//!
//! counter.rs — a Stylus-contract-shaped program for the host-trace
//! conformance tests in `cmd/wazero/stylus_conformance_test.go`.
//!
//! It adds one to the storage word whose slot is the calldata, the way a
//! Stylus counter does, through the raw `vm_hooks` imports (no SDK, so the
//! host calls it makes are exactly the ones written here):
//!
//!   read_args -> storage_load_bytes32 -> storage_cache_bytes32
//!             -> storage_flush_cache -> write_result
//!
//! `testdata/stylus/counter_trace.json` is the host trace of this
//! program, in the layout Nitro's tracer records. `counter_substituted.rs`
//! is the same program with one deliberate difference.
//!
//! Compiled during the test run (`stylus_fixtures_test.go`); nothing
//! compiled is checked in.
#![no_std]

use core::ptr::addr_of_mut;

#[link(wasm_import_module = "vm_hooks")]
extern "C" {
    fn read_args(dest: *mut u8);
    fn write_result(data: *const u8, len: usize);
    fn storage_load_bytes32(key: *const u8, dest: *mut u8);
    fn storage_cache_bytes32(key: *const u8, value: *const u8);
    fn storage_flush_cache(clear: u32);
}

static mut SLOT: [u8; 32] = [0; 32];
static mut VALUE: [u8; 32] = [0; 32];

#[no_mangle]
pub extern "C" fn user_entrypoint(len: usize) -> i32 {
    if len != 32 {
        return 1;
    }
    unsafe {
        let slot = addr_of_mut!(SLOT) as *mut u8;
        let value = addr_of_mut!(VALUE) as *mut u8;
        read_args(slot);
        // SUBSTITUTION: the neighbouring slot.
        *slot.add(31) ^= 1;
        storage_load_bytes32(slot, value);
        increment(value);
        storage_cache_bytes32(slot, value);
        storage_flush_cache(0);
        write_result(value, 32);
    }
    0
}

/// Adds one to a 32-byte big-endian word in place.
unsafe fn increment(word: *mut u8) {
    let mut i = 32;
    while i > 0 {
        i -= 1;
        let byte = word.add(i);
        *byte = (*byte).wrapping_add(1);
        if *byte != 0 {
            return;
        }
    }
}

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
