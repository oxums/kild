//! Messages on a connection: a 32-bit little-endian length and that many bytes of protobuf.

use std::io::{self, Read};

use buffa::Message;

use crate::proto::Limits;

pub const MAX_FRAME: usize = Limits::LIMITS_MAX_FRAME as usize;
pub const CHUNK: usize = Limits::LIMITS_CHUNK as usize;

#[derive(Debug)]
pub enum ReadError {
    /// The other side is gone, or this one hung up.
    Closed,
    TooLarge(usize),
    Malformed(String),
}

impl From<io::Error> for ReadError {
    fn from(_: io::Error) -> Self {
        Self::Closed
    }
}

pub fn read<M: Message>(r: &mut impl Read) -> Result<M, ReadError> {
    let mut head = [0; 4];
    r.read_exact(&mut head)?;
    let len = u32::from_le_bytes(head) as usize;
    if len > MAX_FRAME {
        return Err(ReadError::TooLarge(len));
    }
    // The buffer grows with what arrives, not with what the length promises.
    let mut body = Vec::with_capacity(len.min(CHUNK + 64));
    r.take(len as u64).read_to_end(&mut body)?;
    if body.len() < len {
        return Err(ReadError::Closed);
    }
    M::decode_from_slice(&body).map_err(|e| ReadError::Malformed(e.to_string()))
}

pub fn encode(m: &impl Message) -> Vec<u8> {
    let body = m.encode_to_vec();
    let mut out = Vec::with_capacity(4 + body.len());
    out.extend_from_slice(&u32::try_from(body.len()).unwrap_or(u32::MAX).to_le_bytes());
    out.extend_from_slice(&body);
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::proto::{Control, Exited, FromGuest, Open, Signal, ToGuest, from_guest, to_guest};

    #[test]
    fn round_trip_and_end() {
        let m = ToGuest { msg: Some(to_guest::Msg::Data(b"hi".to_vec())) };
        let mut two = encode(&m);
        two.extend(encode(&m));
        let mut r = two.as_slice();
        assert_eq!(read::<ToGuest>(&mut r).unwrap(), m);
        assert_eq!(read::<ToGuest>(&mut r).unwrap(), m);
        assert!(matches!(read::<ToGuest>(&mut r), Err(ReadError::Closed)));
    }

    #[test]
    fn limits() {
        let mut big = u32::try_from(MAX_FRAME + 1).unwrap().to_le_bytes().to_vec();
        big.extend([0; 8]);
        assert!(matches!(read::<ToGuest>(&mut big.as_slice()), Err(ReadError::TooLarge(n)) if n == MAX_FRAME + 1));
        // A length that promises 4 MiB and brings nothing.
        let cut = u32::try_from(MAX_FRAME).unwrap().to_le_bytes();
        assert!(matches!(read::<ToGuest>(&mut cut.as_slice()), Err(ReadError::Closed)));
        assert!(matches!(read::<ToGuest>(&mut [2, 0, 0, 0, 0xff, 0xff].as_slice()), Err(ReadError::Malformed(_))));
        assert_eq!(read::<ToGuest>(&mut [0; 4].as_slice()).unwrap(), ToGuest::default());
    }

    /// testdata/golden.json is read by the host's Go tests too: both sides must write these very bytes.
    #[test]
    fn golden() {
        let hex = |b: Vec<u8>| b.iter().map(|b| format!("{b:02x}")).collect::<String>();
        let from = |m: from_guest::Msg| hex(FromGuest { msg: Some(m) }.encode_to_vec());
        let to = |m: to_guest::Msg| hex(ToGuest { msg: Some(m) }.encode_to_vec());
        let all = [
            ("open_control", hex(Open { version: 1, oldest: 1, what: Control {}.into() }.encode_to_vec())),
            ("to_guest_signal", to(Signal { number: 15, all: false }.into())),
            ("to_guest_data", to(to_guest::Msg::Data(b"hi".to_vec()))),
            ("from_guest_exited", from(Exited { code: 137, oom_killed: true, ..Default::default() }.into())),
            ("from_guest_stdout", from(from_guest::Msg::Stdout(b"x\n".to_vec()))),
        ];
        let lines: Vec<String> =
            all.iter().map(|(name, hex)| format!("  {{ \"name\": \"{name}\", \"hex\": \"{hex}\" }}")).collect();
        let want = include_str!("../testdata/golden.json").replace('\r', "");
        assert_eq!(format!("[\n{}\n]\n", lines.join(",\n")), want);
    }
}
