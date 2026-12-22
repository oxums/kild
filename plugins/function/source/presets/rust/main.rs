//! Kild's Rust function shim (f/source): the user's crate behind HTTP on $PORT.
//! The build deletes the lines of the handlers that the crate does not have.
mod shim;

fn main() {
    shim::Handlers::default()
        .handle(function::handle) // kild:handle
        .scheduled(function::scheduled) // kild:scheduled
        .queue(function::queue) // kild:queue
        .serve()
}
