// aggregates.rs — recorder-golden fixture for values made of others, for
// 128-bit integers, and for types the recorder cannot read (`char`, an enum
// with contents). Each must be recorded as what it is or as not available,
// never as something else, and none may stop the recording.

#[derive(Clone, Copy)]
struct Point {
    x: i32,
    y: i32,
}

struct Line {
    from: Point,
    to: Point,
    name: &'static str,
}

struct Marked {
    mark: char,
    size: i32,
}

struct Nothing;

enum Shape {
    Dot,
    Circle(i32),
}

#[inline(never)]
fn mirror(point_arg: Point) -> Point {
    Point { x: point_arg.y, y: point_arg.x }
}

#[inline(never)]
fn stretch(line_arg: Line) -> Line {
    Line { from: line_arg.to, to: line_arg.from, name: line_arg.name }
}

#[inline(never)]
fn negate(wide_arg: u128) -> i128 {
    -(wide_arg as i128)
}

#[inline(never)]
fn next(char_arg: char) -> char {
    ((char_arg as u8) + 1) as char
}

#[inline(never)]
fn finish(ok: bool) {
    std::process::exit(if ok { 0 } else { 1 });
}

fn main() {
    let point = Point { x: 3, y: 4 };
    let line = Line { from: point, to: Point { x: -1, y: 0 }, name: "edge" };
    let marked = Marked { mark: 'm', size: 5 };
    let nothing = Nothing;
    let list = vec![7u32, 8, 9];
    let long = vec![1u8; 500];
    let pair = (5i32, u64::MAX);
    let wide: u128 = 1 << 100;
    let small: u128 = 6;
    let minus: i128 = -5;
    let letter = 'k';
    let shape = Shape::Circle(2);
    let turned = mirror(point);
    let stretched = stretch(Line { from: point, to: turned, name: "long" });
    let negated = negate(wide);
    let after = next(letter);
    let total = turned.x + line.to.x + marked.size + pair.0 + list.len() as i32 + long.len() as i32;
    let ok = total > 0 && negated < 0 && minus < 0 && small > 0 && after == 'l' && marked.mark == 'm';
    let _ = (&nothing, stretched.name, stretched.to.x, stretched.from.y, &shape, Shape::Dot, line.from.x, line.name);
    finish(ok);
}
