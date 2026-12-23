//! The guests do without Rust's standard library, which keeps a component at a
//! few dozen kilobytes. A function of your own needs none of this file: use std.
#![no_std]
extern crate alloc;

#[cfg(feature = "component")]
mod component;
#[cfg(feature = "events")]
mod events;
#[cfg(feature = "probe")]
mod probe;
mod small;
#[cfg(feature = "spin")]
mod spin;
#[cfg(feature = "starter")]
mod starter;
#[cfg(feature = "wasi03")]
mod wasi03;
#[cfg(any(feature = "starter", feature = "probe", feature = "events", feature = "spin"))]
#[cfg_attr(any(feature = "events", feature = "spin"), allow(dead_code))]
mod web;
