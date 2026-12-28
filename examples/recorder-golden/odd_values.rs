// odd_values.rs — recorder-golden fixture for values that are easy to show
// wrongly: parts that cannot be read inside ones that can, two types of one
// name, text outside ASCII, pointers to the pointer's own type, and sequences
// of arrays.

mod here {
    pub struct Spot {
        pub x: i32,
        pub y: i32,
    }
}

mod there {
    pub struct Spot {
        pub lat: i32,
        pub lon: i32,
    }
}

enum Shape {
    Dot,
    Circle(i32),
}

struct Node {
    value: i32,
    next: *mut Node,
}

struct Tree<'a> {
    children: &'a [Tree<'a>],
    mark: char,
}

struct Branch<'a> {
    size: i32,
    children: &'a [Branch<'a>],
}

struct Ops {
    run: fn(&Ops) -> i32,
    mark: char,
}

fn count(ops: &Ops) -> i32 {
    ops.mark as i32
}

#[inline(never)]
fn finish(ok: bool) {
    std::process::exit(if ok { 0 } else { 1 });
}

fn main() {
    let first = here::Spot { x: 1, y: 2 };
    let second = there::Spot { lat: 3, lon: 4 };
    let half = (1i32, Shape::Circle(2));
    let shapes = [Shape::Dot, Shape::Circle(3)];
    let text = "né ✓";
    let floats = (1.0f64, 0.5f32);
    let mut end = Node { value: 1, next: std::ptr::null_mut() };
    end.next = &mut end;
    let none = Node { value: 2, next: std::ptr::null_mut() };
    let tree = Tree { children: &[], mark: 't' };
    let trees: &[Tree] = &[Tree { children: &[], mark: 'u' }];
    let ops = Ops { run: count, mark: 'o' };
    let run = ops.run;
    let leaves = [Branch { size: 1, children: &[] }, Branch { size: 2, children: &[] }];
    let branch = Branch { size: 3, children: &leaves };
    let rows = vec![[1u8, 2, 3, 4], [5, 6, 7, 8]];
    let cells: &[[i32; 2]] = &[[1, 2], [3, 4]];
    let sum = first.x + first.y + second.lat + second.lon + half.0 + end.value + none.value + branch.size;
    let more = rows.len() + cells.len() + text.len() + tree.children.len() + branch.children.len() + leaves[0].children.len() + leaves[1].size as usize;
    let _ = (run(&ops), trees.len(), trees[0].mark, &half.1, &shapes, floats.0, floats.1, none.next, tree.mark);
    finish(sum > 0 && more > 0 && !end.next.is_null());
}
