fn port(s: &str) -> u16 {
    s.parse::<u16>().unwrap()
}

fn main() {
    println!("{}", port("abc"));
}
