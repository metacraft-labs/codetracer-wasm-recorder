//! no_hostcalls.rs — a Stylus-contract-shaped program that makes NO host
//! calls, for `test_a_replay_with_nothing_to_compare_is_not_reported_as_conforming`.
//!
//! Its entrypoint returns success without touching `vm_hooks`, so a replay
//! of it against `no_hostcalls_trace.json` (the two framing events and
//! nothing else) compares no host call at all. The test asserts the module
//! imports nothing, so "makes no host calls" holds by construction.
//!
//! Compiled during the test run (`stylus_fixtures_test.go`); nothing
//! compiled is checked in.
#![no_std]

#[no_mangle]
pub extern "C" fn user_entrypoint(_len: usize) -> i32 {
    0
}

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
