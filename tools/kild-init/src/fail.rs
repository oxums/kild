//! The error every request answers with: a Connect code's number and a text for a person.

use std::fmt::Display;
use std::io::{self, ErrorKind};

#[derive(Debug, Clone, PartialEq)]
pub struct Fail {
    pub code: u32,
    pub message: String,
}

pub type Res<T> = Result<T, Fail>;

macro_rules! codes {
    ($($name:ident = $code:literal),*) => {
        impl Fail {
            $(pub fn $name(message: impl Into<String>) -> Self {
                Self { code: $code, message: message.into() }
            })*
        }
    };
}
codes!(
    invalid = 3,
    not_found = 5,
    exists = 6,
    denied = 7,
    exhausted = 8,
    precondition = 9,
    internal = 13,
    unavailable = 14
);

impl Fail {
    /// An I/O error and what was being done, with fsroot.Err's codes.
    pub fn io(e: &io::Error, what: impl Display) -> Self {
        let message = format!("{what}: {}", text(e));
        match e.kind() {
            ErrorKind::NotFound => Self::not_found(message),
            ErrorKind::AlreadyExists => Self::exists(message),
            ErrorKind::PermissionDenied => Self::denied(message),
            ErrorKind::DirectoryNotEmpty
            | ErrorKind::NotADirectory
            | ErrorKind::IsADirectory
            | ErrorKind::CrossesDevices => Self::precondition(message),
            ErrorKind::StorageFull | ErrorKind::QuotaExceeded => {
                Self::exhausted(message + ": the disk or the volume's quota is full")
            }
            _ => Self::internal(message),
        }
    }

    /// Puts what was being done in front of the text.
    pub fn during(mut self, what: impl Display) -> Self {
        self.message = format!("{what}: {}", self.message);
        self
    }
}

/// An error in the words Go uses ("no such file or directory"): c/container's explainCreate reads them.
pub fn text(e: &io::Error) -> String {
    let s = e.to_string();
    let s = s.split(" (os error ").next().unwrap_or_default();
    let mut c = s.chars();
    c.next().map_or(String::new(), |first| first.to_lowercase().chain(c).collect())
}

pub trait Why<T> {
    /// Fail::io for a result.
    fn why(self, what: impl Display) -> Res<T>;
}

impl<T> Why<T> for io::Result<T> {
    fn why(self, what: impl Display) -> Res<T> {
        self.map_err(|e| Fail::io(&e, what))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn io_errors_keep_their_meaning() {
        let e = Err::<(), _>(io::Error::from(ErrorKind::NotFound)).why("open /x").unwrap_err();
        assert_eq!(e.code, 5);
        assert!(e.message.starts_with("open /x: "));
        assert_eq!(Err::<(), _>(io::Error::from(ErrorKind::DirectoryNotEmpty)).why("").unwrap_err().code, 9);
        assert_eq!(Err::<(), _>(io::Error::from(ErrorKind::StorageFull)).why("").unwrap_err().code, 8);
        assert_eq!(Err::<(), _>(io::Error::other("Odd")).why("x").unwrap_err(), Fail::internal("x: odd"));
    }
}
