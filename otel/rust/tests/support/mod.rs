//! A TEST ONLY collector: it records what it is sent, and answers as the test asks.

// Each test binary uses its own part of it.
#![allow(dead_code)]

use std::io::{Read, Write};
use std::net::TcpListener;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, PoisonError};

use rustls::pki_types::pem::PemObject as _;
use rustls::pki_types::{CertificateDer, PrivateKeyDer};

/// How the collector answers.
#[derive(Clone)]
pub enum Answer {
    Status(u16),
    Redirect(String),
    /// It reads and never answers.
    Silent,
}

/// A request: its path, and its head and body.
#[derive(Clone)]
pub struct Sent {
    pub path: String,
    pub bytes: Vec<u8>,
}

pub struct Collector {
    pub port: u16,
    sent: Arc<Mutex<Vec<Sent>>>,
    connections: Arc<AtomicUsize>,
}

impl Collector {
    pub fn new(answer: Answer) -> Self {
        Self::start(answer, None)
    }

    /// With TLS, by this certificate and key, PEM.
    pub fn tls(cert: &str, key: &str) -> Self {
        let certs = CertificateDer::pem_slice_iter(cert.as_bytes())
            .map(Result::unwrap)
            .collect();
        let key = PrivateKeyDer::from_pem_slice(key.as_bytes()).unwrap();
        let config = rustls::ServerConfig::builder_with_provider(Arc::new(
            rustls::crypto::aws_lc_rs::default_provider(),
        ))
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_no_client_auth()
        .with_single_cert(certs, key)
        .unwrap();
        Self::start(Answer::Status(200), Some(Arc::new(config)))
    }

    fn start(answer: Answer, tls: Option<Arc<rustls::ServerConfig>>) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let sent = Arc::new(Mutex::new(Vec::new()));
        let connections = Arc::new(AtomicUsize::new(0));
        let (into, count) = (sent.clone(), connections.clone());
        // The threads live as long as the test's process.
        std::thread::spawn(move || {
            for stream in listener.incoming().map_while(Result::ok) {
                count.fetch_add(1, Ordering::SeqCst);
                let (answer, into, tls) = (answer.clone(), into.clone(), tls.clone());
                std::thread::spawn(move || match tls {
                    None => serve(stream, &answer, &into),
                    Some(config) => {
                        let tls = rustls::ServerConnection::new(config).unwrap();
                        serve(rustls::StreamOwned::new(tls, stream), &answer, &into);
                    }
                });
            }
        });
        Self {
            port,
            sent,
            connections,
        }
    }

    pub fn sent(&self) -> Vec<Sent> {
        self.sent
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .clone()
    }

    pub fn connections(&self) -> usize {
        self.connections.load(Ordering::SeqCst)
    }

    /// Whether the text is anywhere in what was sent.
    pub fn holds(&self, text: &str) -> bool {
        self.sent()
            .iter()
            .any(|s| s.bytes.windows(text.len()).any(|w| w == text.as_bytes()))
    }
}

fn serve<S: Read + Write>(mut stream: S, answer: &Answer, into: &Mutex<Vec<Sent>>) {
    let mut bytes = Vec::new();
    let mut chunk = [0; 4096];
    loop {
        let request = loop {
            if let Some(n) = whole(&bytes) {
                break bytes.drain(..n).collect::<Vec<u8>>();
            }
            match stream.read(&mut chunk) {
                Ok(0) | Err(_) => return,
                Ok(n) => bytes.extend_from_slice(&chunk[..n]),
            }
        };
        let line = String::from_utf8_lossy(&request);
        let path = line
            .split_whitespace()
            .nth(1)
            .unwrap_or_default()
            .to_owned();
        into.lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push(Sent {
                path,
                bytes: request,
            });
        let head = match answer {
            Answer::Status(status) => format!("HTTP/1.1 {status} x\r\n"),
            Answer::Redirect(to) => format!("HTTP/1.1 307 x\r\nlocation: {to}\r\n"),
            Answer::Silent => {
                while matches!(stream.read(&mut chunk), Ok(n) if n > 0) {}
                return;
            }
        };
        let answer = format!("{head}content-length: 0\r\n\r\n");
        if stream.write_all(answer.as_bytes()).is_err() || stream.flush().is_err() {
            return;
        }
    }
}

/// The length of the first whole request in `bytes`.
fn whole(bytes: &[u8]) -> Option<usize> {
    let head = bytes.windows(4).position(|w| w == b"\r\n\r\n")? + 4;
    let length: usize = String::from_utf8_lossy(&bytes[..head])
        .lines()
        .find_map(|l| {
            let (name, value) = l.split_once(':')?;
            name.eq_ignore_ascii_case("content-length")
                .then(|| value.trim().parse().ok())?
        })
        .unwrap_or(0);
    (bytes.len() >= head + length).then_some(head + length)
}
