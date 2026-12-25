fn main() {
    let h = std::thread::Builder::new().name("worker".into()).spawn(|| {
        panic!("queue is gone");
    });
    let _ = h.unwrap().join();
}
