// wide_integers.rs — recorder-golden fixture for u64 values at and above
// 2^63, which no i64 holds, in each place the recorder reads an integer
// from: a local, an argument, a return value, a struct field, a Vec
// element, and the limbs of a multi-word unsigned integer.

/// The shape of the `ruint` crate's type, which the recorder reads as one
/// number.
#[derive(Clone, Copy)]
struct Uint<const BITS: usize, const LIMBS: usize> {
    limbs: [u64; LIMBS],
}

struct Pair {
    low: u64,
    high: u64,
}

#[inline(never)]
fn pass_max(max_arg: u64) -> u64 {
    max_arg
}

#[inline(never)]
fn pass_above(above_arg: u64) -> u64 {
    above_arg
}

#[inline(never)]
fn pass_below(below_arg: u64) -> u64 {
    below_arg
}

#[inline(never)]
fn pass_pair(pair_arg: Pair) -> u64 {
    pair_arg.low ^ pair_arg.high
}

#[inline(never)]
fn pass_vec(vec_arg: Vec<u64>) -> usize {
    vec_arg.len()
}

#[inline(never)]
fn pass_wide(wide_arg: Uint<256, 4>) -> u64 {
    wide_arg.limbs[0]
}

fn main() {
    let max: u64 = u64::MAX;
    let above: u64 = 1 << 63;
    let below: u64 = (1 << 63) - 1;
    let minus: i64 = -1;
    let wide = Uint::<256, 4> { limbs: [u64::MAX, 1, 0, 1 << 63] };
    let mut sum = pass_max(max) ^ pass_above(above) ^ pass_below(below);
    sum ^= pass_pair(Pair { low: above, high: max });
    sum ^= pass_vec(vec![max, above, below]) as u64;
    sum ^= pass_wide(wide);
    std::process::exit(if sum != 0 && minus < 0 { 0 } else { 1 });
}
