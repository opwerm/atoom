//! The HTTP client that the exporters send with: HTTP/1.1 over TCP or TLS. It follows no redirect (hyper has none), takes no proxy
//! from the environment, and gives one request the time limit of the settings. Plain `http` goes only to an address that resolves to
//! loopback, unless the main allows more.
//!
//! The library's batch workers are threads with no runtime of their own, so the requests run on a small runtime of this crate, and
//! the library only waits for their answer.

use std::error::Error as StdError;
use std::io;
use std::sync::Arc;

use bytes::Bytes;
use http::{Request, Response, header};
use http_body_util::{BodyExt as _, Full, Limited};
use hyper::client::conn::http1::{SendRequest, handshake};
use hyper_util::rt::TokioIo;
use opentelemetry_http::{HttpClient, HttpError};
use rustls::pki_types::pem::PemObject as _;
use rustls::pki_types::{CertificateDer, PrivateKeyDer, ServerName};
use tokio::net::TcpStream;
use tokio::runtime::Handle;

use crate::Error;
use crate::report::Reporter;
use crate::settings::{File, Target};

/// The most bytes read of a collector's answer.
const ANSWER: usize = 64 << 10;

type Sender = SendRequest<Full<Bytes>>;

#[derive(Debug)]
struct Shared {
    tls: Option<(Arc<rustls::ClientConfig>, ServerName<'static>)>,
    host: String,
    port: u16,
    loopback_only: bool,
    target: Target,
    /// The connection kept for the next request.
    kept: tokio::sync::Mutex<Option<Sender>>,
    reporter: Arc<Reporter>,
    /// The client of logs: its faults are told with the lines they lost.
    logs: bool,
}

/// The client of one signal.
#[derive(Debug)]
pub(crate) struct Client {
    shared: Arc<Shared>,
    runtime: Handle,
}

fn read(file: &File) -> Result<Vec<u8>, Error> {
    // The error of the file system holds the path, which is the value of the variable.
    std::fs::read(&file.path)
        .map_err(|_| Error::new(format!("the file of {} cannot be read", file.variable)))
}

fn certificates(file: &File) -> Result<Vec<CertificateDer<'static>>, Error> {
    let found: Vec<_> = CertificateDer::pem_slice_iter(&read(file)?)
        .filter_map(Result::ok)
        .collect();
    if found.is_empty() {
        return Err(Error::new(format!(
            "the file of {} holds no certificate",
            file.variable
        )));
    }
    Ok(found)
}

fn tls(target: &Target) -> Result<rustls::ClientConfig, Error> {
    let mut roots = rustls::RootCertStore::empty();
    match &target.ca {
        Some(file) => {
            for c in certificates(file)? {
                let _ = roots.add(c);
            }
        }
        None => {
            for c in rustls_native_certs::load_native_certs().certs {
                let _ = roots.add(c);
            }
        }
    }
    if roots.is_empty() {
        return Err(Error::new(
            "https needs certificates to trust, and none are found".to_owned(),
        ));
    }
    let builder = rustls::ClientConfig::builder_with_provider(Arc::new(
        rustls::crypto::aws_lc_rs::default_provider(),
    ))
    .with_safe_default_protocol_versions()
    .map_err(|_| Error::new("TLS cannot be set up".to_owned()))?
    .with_root_certificates(roots);
    let mut config = match &target.identity {
        None => builder.with_no_client_auth(),
        Some((cert, key)) => {
            let refuse = || {
                Error::new(format!(
                    "the files of {} and {} are not a certificate and its key",
                    cert.variable, key.variable
                ))
            };
            let key = PrivateKeyDer::from_pem_slice(&read(key)?).map_err(|_| refuse())?;
            builder
                .with_client_auth_cert(certificates(cert)?, key)
                .map_err(|_| refuse())?
        }
    };
    config.alpn_protocols = vec![b"http/1.1".to_vec()];
    Ok(config)
}

impl Client {
    /// Reads the certificate files. It opens no connection.
    pub(crate) fn new(
        target: &Target,
        allow_plain: bool,
        runtime: Handle,
        reporter: Arc<Reporter>,
        logs: bool,
    ) -> Result<Self, Error> {
        let uri = &target.endpoint;
        let https = uri.scheme_str() == Some("https");
        let host = uri
            .host()
            .unwrap_or_default()
            .trim_start_matches('[')
            .trim_end_matches(']')
            .to_owned();
        let tls = if https {
            let name = ServerName::try_from(host.clone())
                .map_err(|_| Error::new("an https address names a host".to_owned()))?;
            Some((Arc::new(tls(target)?), name))
        } else {
            None
        };
        Ok(Self {
            shared: Arc::new(Shared {
                tls,
                port: uri.port_u16().unwrap_or(if https { 443 } else { 80 }),
                host,
                loopback_only: !https && !allow_plain,
                target: target.clone(),
                kept: tokio::sync::Mutex::new(None),
                reporter,
                logs,
            }),
            runtime,
        })
    }
}

impl Shared {
    async fn connect(&self) -> io::Result<Sender> {
        let addresses: Vec<_> = tokio::net::lookup_host((self.host.as_str(), self.port))
            .await?
            .filter(|a| !self.loopback_only || a.ip().is_loopback())
            .collect();
        if addresses.is_empty() {
            return Err(io::Error::other("the address does not resolve to loopback"));
        }
        let tcp = TcpStream::connect(addresses.as_slice()).await?;
        match &self.tls {
            None => start(TokioIo::new(tcp)).await,
            Some((config, name)) => {
                let stream = tokio_rustls::TlsConnector::from(config.clone())
                    .connect(name.clone(), tcp)
                    .await?;
                start(TokioIo::new(stream)).await
            }
        }
    }

    async fn exchange(&self, request: Request<Bytes>) -> Result<Response<Bytes>, HttpError> {
        let (mut parts, body) = request.into_parts();
        if let Some(authority) = parts.uri.authority() {
            parts
                .headers
                .insert(header::HOST, authority.as_str().parse()?);
        }
        parts.uri = parts
            .uri
            .path_and_query()
            .map_or("/", http::uri::PathAndQuery::as_str)
            .parse()?;
        let mut kept = self.kept.lock().await;
        let mut sender = match kept.take() {
            Some(mut sender) => match sender.ready().await {
                Ok(()) => sender,
                Err(_) => self.connect().await?,
            },
            None => self.connect().await?,
        };
        let answer = sender
            .send_request(Request::from_parts(parts, Full::new(body)))
            .await?;
        let (parts, body) = answer.into_parts();
        let body = Limited::new(body, ANSWER).collect().await?.to_bytes();
        *kept = Some(sender);
        Ok(Response::from_parts(parts, body))
    }

    async fn send(&self, request: Request<Bytes>) -> Result<Response<Bytes>, HttpError> {
        match tokio::time::timeout(self.target.timeout, self.exchange(request)).await {
            Ok(Ok(answer)) => {
                if !answer.status().is_success() {
                    self.fault("refused");
                }
                Ok(answer)
            }
            Ok(Err(e)) => {
                self.fault(kind(e.as_ref()));
                // The text of the error stays here: the library gets the kind alone.
                Err("the request to the collector failed".into())
            }
            Err(_) => {
                self.fault("timeout");
                Err("the request to the collector timed out".into())
            }
        }
    }

    fn fault(&self, kind: &'static str) {
        if self.logs {
            self.reporter.logs_fault(kind);
        } else {
            self.reporter.request(kind);
        }
    }
}

/// Speaks HTTP/1.1 on a connection, which a task of the runtime drives.
async fn start<I>(io: I) -> io::Result<Sender>
where
    I: hyper::rt::Read + hyper::rt::Write + Unpin + Send + 'static,
{
    let (sender, connection) = handshake(io).await.map_err(io::Error::other)?;
    tokio::spawn(async move {
        // A fault of the connection shows in the request that runs on it.
        let _ = connection.await;
    });
    Ok(sender)
}

fn kind(e: &(dyn StdError + 'static)) -> &'static str {
    match e.downcast_ref::<io::Error>() {
        Some(e) => {
            let tls = e
                .get_ref()
                .and_then(|inner| inner.downcast_ref::<rustls::Error>());
            match tls {
                Some(rustls::Error::InvalidCertificate(_)) => "certificate",
                _ => "connection",
            }
        }
        None if e.is::<hyper::Error>() => "connection",
        None => "other",
    }
}

#[connectrpc::async_trait]
impl HttpClient for Client {
    async fn send_bytes(&self, request: Request<Bytes>) -> Result<Response<Bytes>, HttpError> {
        let shared = self.shared.clone();
        self.runtime
            .spawn(async move { shared.send(request).await })
            .await?
    }
}
