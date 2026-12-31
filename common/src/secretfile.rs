//! A secret that lies in a file, such as a systemd credential or a mounted Secret. The Go twin is the package
//! `atoom.id/common/secretfile`, and both are held to `common/testdata/secretfile.json`.
//!
//! The one rule: the file has at most [`MAX_SECRET`] bytes. Exactly one line end (`\n` or `\r\n`) is cut from its end, if there is
//! one. What is left is the secret: it is not empty and it holds no other line end and no zero byte. Nothing else is changed:
//! spaces are part of it. A caller that knows more about its secret may refuse more, and never changes the bytes.
//!
//! No error holds the path or a byte of the content. A symbolic link is followed. Each call reads the file anew.

use std::io::{self, Read};
use std::path::Path;

/// The most bytes of the file of a secret, its line end among them.
pub const MAX_SECRET: usize = 64 * 1024;

/// Why the file of a secret is refused.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Error {
    /// Nothing is in the file, or a line end alone.
    Empty,
    /// There is another line end, or a zero byte.
    NotOneLine,
    /// The file has more than [`MAX_SECRET`] bytes.
    Large,
    /// The file cannot be read.
    Io(io::ErrorKind),
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Empty => f.write_str("secret file: empty"),
            Self::NotOneLine => f.write_str(
                "secret file: more than one line end, a carriage return alone, or a zero byte",
            ),
            Self::Large => write!(f, "secret file: larger than {MAX_SECRET} bytes"),
            Self::Io(kind) => write!(f, "secret file: {kind}"),
        }
    }
}

impl std::error::Error for Error {}

/// Reads the secret of the file at `path`. It is bytes, as in Go: a caller that needs text checks that it is UTF-8.
///
/// # Errors
///
/// See [`Error`].
pub fn read(path: impl AsRef<Path>) -> Result<Vec<u8>, Error> {
    let io = |e: io::Error| Error::Io(e.kind());
    let file = std::fs::File::open(path).map_err(io)?;
    let mut secret = Vec::new();
    file.take(MAX_SECRET as u64 + 1)
        .read_to_end(&mut secret)
        .map_err(io)?;
    if secret.len() > MAX_SECRET {
        return Err(Error::Large);
    }
    if secret.last() == Some(&b'\n') {
        secret.pop();
        if secret.last() == Some(&b'\r') {
            secret.pop();
        }
    }
    if secret.is_empty() {
        return Err(Error::Empty);
    }
    if secret.iter().any(|b| matches!(b, 0 | b'\r' | b'\n')) {
        return Err(Error::NotOneLine);
    }
    Ok(secret)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The cases that the Go twin reads too.
    #[test]
    fn the_shared_rule() {
        let doc: serde_json::Value =
            serde_json::from_str(include_str!("../testdata/secretfile.json")).unwrap();
        let cases = doc["cases"].as_array().unwrap();
        assert!(!cases.is_empty());
        let dir = std::env::temp_dir().join(format!("atoom-secretfile-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("secret");
        for case in cases {
            let name = case["name"].as_str().unwrap();
            let n = usize::try_from(case["repeat"].as_u64().unwrap_or(1)).unwrap();
            std::fs::write(&path, case["content"].as_str().unwrap().repeat(n)).unwrap();
            let got = read(&path);
            match case["refused"].as_str() {
                Some(kind) => {
                    let refused = match got {
                        Err(Error::Empty) => "empty",
                        Err(Error::NotOneLine) => "not_one_line",
                        Err(Error::Large) => "large",
                        _ => "not refused",
                    };
                    assert_eq!(refused, kind, "{name}");
                }
                None => assert!(
                    got == Ok(case["want"].as_str().unwrap().repeat(n).into_bytes()),
                    "{name}"
                ),
            }
        }
        std::fs::remove_dir_all(&dir).unwrap();
        assert_eq!(read(&path), Err(Error::Io(io::ErrorKind::NotFound)));
    }
}
