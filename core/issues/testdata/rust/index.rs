fn pick(v: &[i32], i: usize) -> i32 {
    v[i]
}

fn main() {
    let i = std::env::args().count() + 6;
    println!("{}", pick(&[1, 2, 3], i));
}
