//! The hold of an export (the module `export`), with its times set short, against a real rqlite (`just rqlite-fetch`; without the
//! binary a test prints SKIP and returns, and `ATOOM_REQUIRE_RQLITED=1` turns that into a failure, as in `tests/driver.rs`).

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use atoom_common::refusal::reason as refusal_reason;
use atoom_socket::{InProcessConfig, in_process_with};
use atoom_store::atoom::store::v1alpha1::{ExportRequest, ItemServiceClient, Put, TransactRequest};
use connectrpc::error::ErrorCode;
use tokio::io::{AsyncReadExt as _, AsyncWriteExt as _};

use crate::client::{Level, Rq, Stmt, rows};
use crate::sql::Ns;
use crate::{Driver, export};

/// A one-node rqlited that dies with the test.
struct Node {
    child: Child,
    url: String,
    _dir: tempfile::TempDir,
}

impl Drop for Node {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn free_port() -> u16 {
    let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    l.local_addr().unwrap().port()
}

/// `None`: there is no rqlited here. A start that lost its port to another process is tried again.
async fn node() -> Option<Node> {
    let arch = if cfg!(target_arch = "aarch64") {
        "arm64"
    } else {
        "amd64"
    };
    let bin = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join(format!("../../.cache/rqlite/linux-{arch}/rqlited"));
    if !bin.is_file() {
        assert!(
            std::env::var_os("ATOOM_REQUIRE_RQLITED").is_none(),
            "rqlited is not fetched and the test is required to run: run just rqlite-fetch"
        );
        println!("SKIP: rqlited not fetched; run just rqlite-fetch");
        return None;
    }
    for _ in 0..5 {
        let dir = tempfile::tempdir().unwrap();
        let http = free_port();
        let child = Command::new(&bin)
            .args(["-node-id", "n1", "-http-addr"])
            .arg(format!("127.0.0.1:{http}"))
            .arg("-raft-addr")
            .arg(format!("127.0.0.1:{}", free_port()))
            .arg(dir.path().join("data"))
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("start rqlited");
        let mut node = Node {
            child,
            url: format!("http://127.0.0.1:{http}"),
            _dir: dir,
        };
        let rq = Rq::new(&node.url, None).unwrap();
        for _ in 0..300 {
            if node.child.try_wait().unwrap().is_some() {
                break;
            }
            if rq.is_leader().await.unwrap_or(false) {
                return Some(node);
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    }
    panic!("rqlited did not become the leader of its one-node cluster");
}

/// A driver over `url` whose exports are held for `hold` and renewed every `renew`.
fn driver(url: &str, hold: Duration, renew: Duration) -> Driver {
    let mut d = Driver::new(Rq::new(url, None).unwrap(), Ns::new("durable").unwrap());
    d.export_hold = hold;
    d.export_renew = renew;
    d
}

fn client(d: &Driver) -> atoom_socket::Client {
    // Longer than the test: the default of 30 s would end the slow exports.
    in_process_with(
        d.clone().router(),
        InProcessConfig::new().with_default_deadline(Duration::from_secs(600)),
    )
}

/// Items that are more than the buffers between the driver and a caller hold, of bytes that do not compress.
async fn fill(d: &Driver) {
    let mut x = 0x9e37_79b9_7f4a_7c15_u64;
    let noise: Vec<u8> = (0..(100 << 10))
        .map(|_| {
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            x.to_le_bytes()[0]
        })
        .collect();
    let c = client(d);
    let rpc = ItemServiceClient::new(c.transport(), c.config());
    for i in 0..50 {
        rpc.transact(TransactRequest {
            puts: vec![Put {
                key: format!("big/{i:03}").into_bytes(),
                value: noise.clone(),
                ..Put::default()
            }],
            ..TransactRequest::default()
        })
        .await
        .unwrap();
    }
}

/// The names of the copies and of the rows that hold them.
async fn left(url: &str) -> Vec<String> {
    let rq = Rq::new(url, None).unwrap();
    let out = rq
        .query(
            Level::Linearizable,
            &[Stmt::new(
                "SELECT name FROM sqlite_master WHERE name LIKE 'durable~_export~_%' ESCAPE '~' \
                 UNION ALL SELECT name FROM durable_meta WHERE name LIKE 'export:%'",
                vec![],
            )],
        )
        .await
        .unwrap();
    rows(&out, 0)
        .unwrap()
        .iter()
        .map(|r| r[0].to_string())
        .collect()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_slow_export_keeps_its_hold_past_several_renewals() {
    let Some(node) = node().await else { return };
    let d = driver(&node.url, Duration::from_secs(8), Duration::from_secs(1));
    d.ensure_schema().await.unwrap();
    fill(&d).await;
    let c = client(&d);
    let rpc = ItemServiceClient::new(c.transport(), c.config());
    let mut stream = rpc.export(ExportRequest::default()).await.unwrap();
    stream.message().await.unwrap().unwrap();
    // More than twice the hold: without its renewals the row would be past its time, and the start of another driver would drop the
    // copy under the stream.
    tokio::time::sleep(Duration::from_secs(20)).await;
    d.ensure_schema().await.unwrap();
    assert!(!left(&node.url).await.is_empty(), "the copy is still held");
    let mut second = rpc.export(ExportRequest::default()).await;
    if let Ok(s) = &mut second {
        second = Err(s.message().await.map(|_| ()).expect_err("a second export"));
    }
    assert_eq!(second.err().unwrap().code, ErrorCode::ResourceExhausted);
    let mut ended = false;
    while let Some(m) = stream.message().await.unwrap() {
        let m = m.to_owned_message();
        ended = matches!(
            m.part,
            Some(atoom_store::atoom::store::v1alpha1::export_response::Part::End(_))
        );
    }
    assert!(ended, "a whole export");
    assert_eq!(left(&node.url).await, Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn an_export_that_loses_its_hold_ends_with_a_refusal() {
    let Some(node) = node().await else { return };
    let d = driver(&node.url, Duration::from_secs(8), Duration::from_secs(1));
    d.ensure_schema().await.unwrap();
    fill(&d).await;
    let c = client(&d);
    let rpc = ItemServiceClient::new(c.transport(), c.config());
    let mut stream = rpc.export(ExportRequest::default()).await.unwrap();
    stream.message().await.unwrap().unwrap();
    // The row goes, as when its time passed while this driver could not reach rqlite and another dropped the copy.
    let rq = Rq::new(&node.url, None).unwrap();
    rq.request(
        &[Stmt::new(
            "DELETE FROM durable_meta WHERE name LIKE 'export:%'",
            vec![],
        )],
        false,
    )
    .await
    .unwrap();
    tokio::time::sleep(Duration::from_secs(3)).await;
    let ended = loop {
        match stream.message().await {
            Ok(Some(_)) => {}
            Ok(None) => panic!("an export that lost its hold ended as a whole one"),
            Err(e) => break e,
        }
    };
    assert_eq!(ended.code, ErrorCode::Unavailable);
    assert_eq!(refusal_reason(&ended).as_deref(), Some("engine"));
    assert_eq!(left(&node.url).await, Vec::<String>::new());
}

/// A proxy before rqlited that keeps back the answer of the write that makes a copy, as a copy slower than the driver's request
/// timeout does. With `lose_drops` the statements that drop a copy do not reach rqlited either. Returns its address.
async fn late_copy_proxy(url: &str, lose_drops: bool) -> String {
    let upstream = url.strip_prefix("http://").unwrap().to_owned();
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = format!("http://{}", listener.local_addr().unwrap());
    tokio::spawn(async move {
        while let Ok((client, _)) = listener.accept().await {
            let server = tokio::net::TcpStream::connect(&upstream).await.unwrap();
            tokio::spawn(forward(client, server, lose_drops));
        }
    });
    addr
}

/// Forwards one connection; what a request says decides what its answer does.
async fn forward(client: tokio::net::TcpStream, server: tokio::net::TcpStream, lose_drops: bool) {
    let (mut from_client, mut to_client) = client.into_split();
    let (mut from_server, mut to_server) = server.into_split();
    let late = Arc::new(AtomicBool::new(false));
    let mark = late.clone();
    let requests = tokio::spawn(async move {
        let mut buf = vec![0; 1 << 16];
        while let Ok(n @ 1..) = from_client.read(&mut buf).await {
            let said = String::from_utf8_lossy(&buf[..n]);
            if lose_drops && said.contains("DROP TABLE IF EXISTS durable_export_") {
                break;
            }
            if said.contains("CREATE TABLE durable_export_") {
                mark.store(true, Ordering::SeqCst);
            }
            if to_server.write_all(&buf[..n]).await.is_err() {
                break;
            }
        }
    });
    let mut buf = vec![0; 1 << 16];
    while let Ok(n @ 1..) = from_server.read(&mut buf).await {
        if late.load(Ordering::SeqCst) || requests.is_finished() {
            // The answer never comes; the connection stays until the driver gives it up.
            let _ = requests.await;
            return;
        }
        if to_client.write_all(&buf[..n]).await.is_err() {
            return;
        }
    }
}

/// The write of the copy is applied and its answer does not come within the request timeout: the export is refused before anything
/// is sent, and the copy is dropped. When the drop does not reach rqlite either, the copy stays until the row's time has passed,
/// and the next start of a driver (or the next export, or the sweeper) drops it.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_copy_slower_than_the_request_timeout_is_refused_and_dropped() {
    let Some(node) = node().await else { return };
    let direct = driver(&node.url, export::HELD, export::RENEW);
    direct.ensure_schema().await.unwrap();
    let rpc_of = client(&direct);
    ItemServiceClient::new(rpc_of.transport(), rpc_of.config())
        .transact(TransactRequest {
            puts: vec![Put {
                key: "k".into(),
                ..Put::default()
            }],
            ..TransactRequest::default()
        })
        .await
        .unwrap();
    for lose_drops in [false, true] {
        let proxy = late_copy_proxy(&node.url, lose_drops).await;
        let hold = Duration::from_secs(20);
        let mut rq = Rq::new(&proxy, None).unwrap();
        rq.call_timeout = Duration::from_secs(3);
        let mut slow = Driver::new(rq, Ns::new("durable").unwrap());
        slow.export_hold = hold;
        let began = std::time::Instant::now();
        let c = client(&slow);
        let rpc = ItemServiceClient::new(c.transport(), c.config());
        let refused = match rpc.export(ExportRequest::default()).await {
            Err(e) => e,
            Ok(mut stream) => stream
                .message()
                .await
                .map(|m| m.is_some())
                .expect_err("nothing is sent"),
        };
        assert_eq!(refused.code, ErrorCode::Unavailable);
        assert_eq!(refusal_reason(&refused).as_deref(), Some("engine"));
        if lose_drops {
            assert!(
                !left(&node.url).await.is_empty(),
                "the copy stays for its time"
            );
            tokio::time::sleep(hold.saturating_sub(began.elapsed()) + Duration::from_secs(1)).await;
            direct.ensure_schema().await.unwrap();
        }
        for _ in 0..100 {
            if left(&node.url).await.is_empty() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        assert_eq!(left(&node.url).await, Vec::<String>::new());
    }
}
