//! The rule on unknown names: every place a name can stand, over the contracts of this repository; hostile requests; whole calls
//! through `connectrpc`'s service; and that no server here is made without it.

use std::fs;
use std::future::poll_fn;
use std::path::{Path, PathBuf};
use std::pin::pin;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::Instant;

use atoom_common::atoom::common::v1alpha1::Refusal;
use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, STANDARD_NO_PAD};
use buffa::Message as _;
use connectrpc::client::{ClientTransport, full_body};
use connectrpc::{CompressionRegistry, RequestContext, Response, Router, ServiceStream};
use connectrpc::{handler_fn, streaming_handler_fn};
use hyper::body::Body;

use super::*;
use crate::{Client, InProcessConfig, in_process, in_process_with};

const TRANSACT: &str = "/atoom.store.v1alpha1.ItemService/Transact";
const EXPORT: &str = "/atoom.store.v1alpha1.ItemService/Export";
const APPLY: &str = "/atoom.index.v1alpha2.IndexService/Apply";
const CREATE: &str = "/atoom.largefile.v1alpha1.LargeFileService/Create";
const SEAL: &str = "/atoom.seal.v1alpha1.SealService/Seal";

/// The `field_path` of the refusal of `bytes` as a request of `path`, or `None` when the rule lets it pass.
fn said(rule: &UnknownNames, path: &str, format: CodecFormat, bytes: &[u8]) -> Option<String> {
    let m = rule.method(Some(path)).expect("a method with a rule");
    let payload = Payload::new(bytes.to_vec().into(), format);
    let e = check(m.pool, m.input, &payload).err()?;
    assert_eq!(e.code, ErrorCode::InvalidArgument);
    assert_eq!(refusal::reason(&e).as_deref(), Some(REASON_UNKNOWN_NAME));
    assert_eq!(e.message.as_deref(), Some(REASON_UNKNOWN_NAME));
    Some(refusal::detail(&e).expect("a detail").field_path)
}

fn json(path: &str, body: &str) -> Option<String> {
    said(
        &UnknownNames::default(),
        path,
        CodecFormat::Json,
        body.as_bytes(),
    )
}

fn binary(path: &str, body: &[u8]) -> Option<String> {
    said(&UnknownNames::default(), path, CodecFormat::Proto, body)
}

fn varint(mut v: u64) -> Vec<u8> {
    let mut out = Vec::new();
    while v >= 0x80 {
        out.push((v & 0x7f) as u8 | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
    out
}

/// A field with a varint value.
fn num(number: u64, v: u64) -> Vec<u8> {
    [varint(number << 3), varint(v)].concat()
}

/// A field with a length and bytes: a string, a message, a packed list.
fn len(number: u64, body: &[u8]) -> Vec<u8> {
    [
        varint((number << 3) | 2),
        varint(body.len() as u64),
        body.to_vec(),
    ]
    .concat()
}

#[test]
fn a_name_in_json_is_found_at_every_place() {
    for (path, body, at) in [
        (TRANSACT, r#"{"condition":[]}"#, "condition"),
        (
            TRANSACT,
            r#"{"puts":[{"key":"aw==","valeu":""}]}"#,
            "puts.0.valeu",
        ),
        (
            TRANSACT,
            r#"{"puts":[{},{"key":"aw==","lgo":true}]}"#,
            "puts.1.lgo",
        ),
        (
            TRANSACT,
            r#"{"conditions":[{"key":"aw==","versoin":"1"}]}"#,
            "conditions.0.versoin",
        ),
        (APPLY, r#"{"log":{"scpoe":"a"}}"#, "log.scpoe"),
        (
            APPLY,
            r#"{"rows":[{"columns":{"a key!":{"tex":"a"}}}]}"#,
            "rows.0.columns.*.tex",
        ),
        (CREATE, r#"{"header":{"paht":"a"}}"#, "header.paht"),
        (
            TRANSACT,
            r#"{"puts":[{"expires_At":"2027-01-01T00:00:00Z"}]}"#,
            "puts.0.expires_At",
        ),
        // After a known member, and twice the same member.
        (TRANSACT, r#"{"puts":[],"puts":[{"x_1":1}]}"#, "puts.0.x_1"),
    ] {
        assert_eq!(json(path, body).as_deref(), Some(at), "{body}");
    }
}

#[test]
fn what_the_contract_declares_passes_in_json() {
    for (path, body) in [
        (TRANSACT, "{}"),
        (
            TRANSACT,
            r#"{"puts":[{"expires_at":"2027-01-01T00:00:00Z"}]}"#,
        ),
        (
            TRANSACT,
            r#"{"puts":[{"expiresAt":"2027-01-01T00:00:00Z","log":null}]}"#,
        ),
        (TRANSACT, r#"{"conditions":[{"key":"aw==","absent":true}]}"#),
        // Map keys are data.
        (
            APPLY,
            r#"{"rows":[{"columns":{"no such field":{"text":"a"},"x":{"int":"1"}}}]}"#,
        ),
        (APPLY, r#"{"expectSize":"1","expect_size":1}"#),
        (EXPORT, r#"{"atLeast":"EXPORT_GUARANTEE_SNAPSHOT"}"#),
        (EXPORT, r#"{"at_least":2}"#),
        (EXPORT, r#"{"at_least":null}"#),
        // Not a message the decoder can read: it says so, in its words.
        (TRANSACT, "["),
        (TRANSACT, "17"),
        (TRANSACT, r#"{"puts":7}"#),
        (TRANSACT, ""),
    ] {
        assert_eq!(json(path, body), None, "{body}");
    }
}

#[test]
fn an_enum_value_that_is_not_declared_is_refused() {
    for body in [
        r#"{"at_least":"EXPORT_GUARANTEE_NEVER"}"#,
        r#"{"at_least":"export_guarantee_snapshot"}"#,
        r#"{"at_least":9}"#,
        r#"{"at_least":-1}"#,
        r#"{"at_least":99999999999}"#,
        r#"{"at_least":9.0}"#,
    ] {
        assert_eq!(json(EXPORT, body).as_deref(), Some("at_least"), "{body}");
    }
    assert_eq!(binary(EXPORT, &num(2, 9)).as_deref(), Some("at_least"));
    // A negative number is ten bytes on the wire.
    assert_eq!(
        binary(EXPORT, &num(2, u64::MAX)).as_deref(),
        Some("at_least")
    );
    assert_eq!(binary(EXPORT, &num(2, 2)), None);
}

#[test]
fn a_field_number_in_binary_is_found_at_every_place() {
    let put = |body: &[u8]| len(2, body);
    for (path, body, at) in [
        (TRANSACT, len(9, b""), "9"),
        (TRANSACT, num(9, 1), "9"),
        (TRANSACT, put(&num(99, 1)), "puts.0.99"),
        (
            TRANSACT,
            [put(&len(1, b"a")), num(1, 0), put(&num(12, 1))].concat(),
            "puts.1.12",
        ),
        (TRANSACT, len(1, &num(9, 1)), "conditions.0.9"),
        // A field inside a Timestamp.
        (TRANSACT, put(&len(3, &num(5, 1))), "puts.0.expires_at.5"),
        // The value of a map entry, and a field of the entry itself.
        (
            APPLY,
            len(4, &len(7, &[len(1, b"k"), len(2, &num(7, 1))].concat())),
            "rows.0.columns.*.7",
        ),
        (APPLY, len(4, &len(7, &num(3, 1))), "rows.0.columns.*.3"),
        (CREATE, len(1, &num(9, 0)), "header.9"),
    ] {
        assert_eq!(binary(path, &body).as_deref(), Some(at), "{body:?}");
    }
    // Known fields, map keys, and what is the decoder's to refuse.
    for body in [
        put(&[len(1, b"a"), len(2, b"b"), num(5, 1)].concat()),
        vec![0xff],
        vec![0x0a, 0x7f],
        vec![0x0e],
        num(0, 1),
        num(1, 1),
    ] {
        assert_eq!(binary(TRANSACT, &body), None, "{body:?}");
    }
    assert_eq!(
        binary(
            APPLY,
            &len(
                4,
                &len(7, &[len(1, b"any key"), len(2, &len(1, b"v"))].concat())
            )
        ),
        None
    );
}

#[test]
fn a_name_is_repeated_only_when_it_looks_like_one() {
    let longest = "a".repeat(64);
    assert_eq!(
        json(TRANSACT, &format!(r#"{{"{longest}":1}}"#)),
        Some(longest)
    );
    for name in [
        "a".repeat(65),
        "a".repeat(100_000),
        "a b".to_owned(),
        "a.b".to_owned(),
        "a-b".to_owned(),
        "\u{e9}".to_owned(),
        String::new(),
        // A value in the wrong place, and what would look like the number of a field.
        "1234".to_owned(),
        "9a".to_owned(),
        "\\u0000\\nforged".to_owned(),
        "\\u001b[2J".to_owned(),
    ] {
        assert_eq!(
            json(TRANSACT, &format!(r#"{{"{name}":1}}"#)).as_deref(),
            Some("")
        );
        assert_eq!(
            json(TRANSACT, &format!(r#"{{"puts":[{{"{name}":1}}]}}"#)).as_deref(),
            Some("puts.0")
        );
    }
}

#[test]
fn hostile_requests_are_refused_with_a_short_answer() {
    // 100,000 unknown names: the walk stops at the first.
    let many: Vec<String> = (0..100_000).map(|i| format!(r#""n{i}":1"#)).collect();
    assert_eq!(
        json(TRANSACT, &format!("{{{}}}", many.join(","))).as_deref(),
        Some("n0")
    );
    let many: Vec<u8> = (0..100_000).flat_map(|i| num(20 + i, 1)).collect();
    assert_eq!(binary(TRANSACT, &many).as_deref(), Some("20"));
    // Deep nesting under an unknown name, under a known one, and of lists: no stack is spent on what is not walked.
    let deep = format!("{}{}", "[".repeat(200_000), "]".repeat(200_000));
    assert_eq!(
        json(TRANSACT, &format!(r#"{{"x":{deep}}}"#)).as_deref(),
        Some("x")
    );
    assert_eq!(
        json(TRANSACT, &format!(r#"{{"puts":[{{"log":{deep}}}]}}"#)),
        None
    );
    assert_eq!(json(TRANSACT, &format!(r#"{{"puts":{deep}}}"#)), None);
    assert_eq!(json(TRANSACT, &deep), None);
}

/// A host's contract, with what no contract of atoom has: a recursive message, a list of enums, a method of both ways.
fn host_set() -> Vec<u8> {
    let dir = tempfile::tempdir().expect("a directory");
    let proto = dir.path().join("host.proto");
    fs::write(
        &proto,
        r#"syntax = "proto3";
package host.v1;
enum Colour { COLOUR_NONE = 0; COLOUR_RED = 1; }
message Node { Node child = 1; repeated Colour colours = 2; map<string, Node> by = 3; }
service Tree { rpc Put(Node) returns (Node); rpc Talk(stream Node) returns (stream Node); }
"#,
    )
    .expect("write");
    let out = dir.path().join("host.bin");
    let status = std::process::Command::new(std::env::var_os("PROTOC").unwrap_or("protoc".into()))
        .arg(format!("--descriptor_set_out={}", out.display()))
        .arg("-I")
        .arg(dir.path())
        .arg(&proto)
        .status()
        .expect("protoc");
    assert!(status.success());
    fs::read(out).expect("the set")
}

#[test]
fn a_host_gives_the_descriptions_of_its_own_contracts() {
    let path = "/host.v1.Tree/Put";
    assert!(UnknownNames::default().method(Some(path)).is_none());
    let rule = UnknownNames::default()
        .with_contracts(&host_set())
        .expect("a set");
    let at = |format, body: &[u8]| said(&rule, path, format, body);
    assert_eq!(
        at(CodecFormat::Json, br#"{"by":{"k":{"child":{"x":1}}}}"#).as_deref(),
        Some("by.*.child.x")
    );
    assert_eq!(
        at(CodecFormat::Json, br#"{"colours":["COLOUR_RED","BLUE"]}"#).as_deref(),
        Some("colours.1")
    );
    assert_eq!(
        at(CodecFormat::Proto, &len(2, &[1, 7])).as_deref(),
        Some("colours.1")
    );
    assert_eq!(
        at(CodecFormat::Proto, &num(2, 7)).as_deref(),
        Some("colours.0")
    );
    // Packed and not, before the one that is not declared.
    assert_eq!(
        at(
            CodecFormat::Proto,
            &[len(2, &[1, 0]), num(2, 1), len(2, &[0, 7])].concat()
        )
        .as_deref(),
        Some("colours.4")
    );
    assert_eq!(at(CodecFormat::Proto, &len(2, &[1, 0])), None);
    // A long place is cut at a step, from the outside in, at 256 bytes.
    let deep = format!(
        "{}{}{}",
        r#"{"child":"#.repeat(60),
        r#"{"x":1}"#,
        "}".repeat(60)
    );
    let long = at(CodecFormat::Json, deep.as_bytes()).expect("refused");
    assert_eq!(long, vec!["child"; 42].join("."));
    assert!(long.len() <= 256);
    // Deeper than the decoder reads: refused, without a walk to the end.
    let mut node = Vec::new();
    for _ in 0..10_000 {
        node = len(1, &node);
    }
    let m = rule.method(Some(path)).expect("a method");
    let e = check(
        m.pool,
        m.input,
        &Payload::new(node.into(), CodecFormat::Proto),
    )
    .expect_err("too deep");
    assert_eq!(refusal::reason(&e).as_deref(), Some("schema"));
    assert_eq!(refusal::detail(&e).expect("a detail").field_path, "");
    assert_eq!(e.code, ErrorCode::InvalidArgument);
    assert!(
        rule.method(Some("/host.v1.Tree/Talk"))
            .expect("a method")
            .both_ways
    );
    assert!(UnknownNames::default().with_contracts(b"\xff").is_err());
}

#[test]
fn key_and_seal_are_lenient_until_the_host_says_otherwise() {
    assert!(UnknownNames::default().method(Some(SEAL)).is_none());
    assert!(
        UnknownNames::default()
            .method(Some("/atoom.key.v1alpha1.KeyStoreService/Capabilities"))
            .is_none()
    );
    let every = UnknownNames::refuse_in_every_contract();
    assert_eq!(
        said(&every, SEAL, CodecFormat::Json, br#"{"x":1}"#).as_deref(),
        Some("x")
    );
    assert!(UnknownNames::accept().method(Some(TRANSACT)).is_none());
}

/// A router over the names of real methods, with handlers that count their calls and the messages they got. The messages are
/// `Refusal`, whose decoder ignores what it does not know.
fn router(calls: &Arc<AtomicUsize>, swallow: bool) -> Router {
    let (unary, server, client) = (calls.clone(), calls.clone(), calls.clone());
    Router::new()
        .route(
            "atoom.store.v1alpha1.ItemService",
            "Transact",
            handler_fn(move |_ctx: RequestContext, r: Refusal| {
                unary.fetch_add(1, Ordering::SeqCst);
                async move { Response::ok(r) }
            }),
        )
        .route_server_stream(
            "atoom.store.v1alpha1.ItemService",
            "Export",
            streaming_handler_fn(move |_ctx: RequestContext, _r: Refusal| {
                server.fetch_add(1, Ordering::SeqCst);
                async move {
                    let s: ServiceStream<Refusal> = Box::pin(futures::stream::empty());
                    Response::ok(s)
                }
            }),
        )
        .route_client_stream(
            "atoom.largefile.v1alpha1.LargeFileService",
            "Create",
            connectrpc::client_streaming_handler_fn(
                move |_ctx: RequestContext, mut s: ServiceStream<Refusal>| {
                    let client = client.clone();
                    async move {
                        client.fetch_add(1, Ordering::SeqCst);
                        while let Some(m) = futures::StreamExt::next(&mut s).await {
                            if !swallow {
                                m?;
                            } else if m.is_err() {
                                break;
                            }
                        }
                        Response::ok(Refusal::default())
                    }
                },
            ),
        )
}

/// One envelope of a stream.
fn envelope(flags: u8, body: &[u8]) -> Vec<u8> {
    let mut out = vec![flags];
    out.extend_from_slice(&u32::try_from(body.len()).expect("short").to_be_bytes());
    out.extend_from_slice(body);
    out
}

/// The whole answer of one request, as text: status, headers, body and trailers.
async fn send(client: &Client, path: &str, headers: &[(&str, &str)], body: Vec<u8>) -> String {
    let mut request = http::Request::post(format!("http://in-process{path}"));
    for (k, v) in headers {
        request = request.header(*k, *v);
    }
    let response = client
        .transport()
        .send(request.body(full_body(body.into())).expect("a request"))
        .await
        .expect("an answer");
    let mut answer = format!("{} {:?} ", response.status().as_u16(), response.headers());
    let mut frames = pin!(response.into_body());
    while let Some(frame) = poll_fn(|cx| frames.as_mut().poll_frame(cx)).await {
        match frame.expect("a frame").into_data() {
            Ok(data) => answer.push_str(&String::from_utf8_lossy(&data)),
            Err(trailers) => answer.push_str(&format!("{:?}", trailers.trailers_ref())),
        }
    }
    answer
}

/// The `field_path` in the detail of a Connect answer.
fn field_path(answer: &str) -> String {
    assert!(answer.contains(r#""code":"invalid_argument""#), "{answer}");
    let value = answer
        .split_once(r#""value":""#)
        .and_then(|(_, rest)| rest.split_once('"'))
        .unwrap_or_else(|| panic!("no detail: {answer}"))
        .0;
    let raw = STANDARD_NO_PAD
        .decode(value)
        .or_else(|_| STANDARD.decode(value))
        .expect("base64");
    let detail = Refusal::decode_from_slice(&raw).expect("a Refusal");
    assert_eq!(detail.reason, REASON_UNKNOWN_NAME);
    detail.field_path
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_unary_call_with_an_unknown_name_never_reaches_the_handler() {
    let calls = Arc::new(AtomicUsize::new(0));
    let client = in_process(router(&calls, false));
    let secret = br#"{"puts":[{"valeu":"atoom-made-up-secret"}]}"#.to_vec();
    let gzip = CompressionRegistry::default()
        .compress("gzip", &secret)
        .expect("gzip")
        .to_vec();
    for (headers, body) in [
        (vec![("content-type", "application/json")], secret.clone()),
        (
            vec![
                ("content-type", "application/json"),
                ("content-encoding", "gzip"),
            ],
            gzip,
        ),
    ] {
        // Twice: nothing changed the first time.
        for _ in 0..2 {
            let answer = send(&client, TRANSACT, &headers, body.clone()).await;
            assert_eq!(field_path(&answer), "puts.0.valeu");
            assert!(!answer.contains("secret"), "{answer}");
        }
    }
    let answer = send(
        &client,
        TRANSACT,
        &[("content-type", "application/proto")],
        len(2, &num(12, 1)),
    )
    .await;
    assert!(
        answer.starts_with("400") && answer.contains(r#""unknown_name""#),
        "{answer}"
    );
    let answer = send(
        &client,
        TRANSACT,
        &[("content-type", "application/grpc+proto")],
        envelope(0, &num(9, 1)),
    )
    .await;
    assert!(answer.contains("unknown_name"), "{answer}");
    assert_eq!(calls.load(Ordering::SeqCst), 0);
    let answer = send(
        &client,
        TRANSACT,
        &[("content-type", "application/json")],
        b"{}".to_vec(),
    )
    .await;
    assert!(answer.starts_with("200"), "{answer}");
    assert_eq!(calls.load(Ordering::SeqCst), 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_request_stream_is_refused_at_any_message() {
    let connect = [("content-type", "application/connect+json")];
    let bad = envelope(0, br#"{"header":{"paht":"a"}}"#);
    let good = envelope(0, br#"{"chunk":"aw=="}"#);
    for swallow in [false, true] {
        let calls = Arc::new(AtomicUsize::new(0));
        let client = in_process(router(&calls, swallow));
        let answer = send(&client, CREATE, &connect, bad.clone()).await;
        assert_eq!(field_path(&answer), "header.paht");
        assert_eq!(calls.load(Ordering::SeqCst), 0, "the first message");
        let answer = send(
            &client,
            CREATE,
            &connect,
            [good.clone(), bad.clone()].concat(),
        )
        .await;
        assert_eq!(field_path(&answer), "header.paht");
        assert_eq!(calls.load(Ordering::SeqCst), 1, "the second message");
        let answer = send(
            &client,
            CREATE,
            &connect,
            [good.clone(), good.clone()].concat(),
        )
        .await;
        assert!(!answer.contains("invalid_argument"), "{answer}");
        let answer = send(&client, CREATE, &connect, Vec::new()).await;
        assert!(!answer.contains("invalid_argument"), "{answer}");
    }
    let calls = Arc::new(AtomicUsize::new(0));
    let client = in_process(router(&calls, false));
    let request = envelope(0, br#"{"at_least":"NEVER"}"#);
    let answer = send(&client, EXPORT, &connect, request).await;
    assert_eq!(field_path(&answer), "at_least");
    assert_eq!(calls.load(Ordering::SeqCst), 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn the_switch_turns_it_off_and_the_hosts_layers_come_after() {
    struct Deny;
    #[async_trait]
    impl Interceptor for Deny {
        async fn intercept_unary(
            &self,
            _req: UnaryRequest,
            _next: Next<'_>,
        ) -> Result<UnaryResponse, ConnectError> {
            Err(ConnectError::permission_denied("no"))
        }
    }
    let headers = [("content-type", "application/json")];
    let calls = Arc::new(AtomicUsize::new(0));
    let client = in_process_with(
        router(&calls, false),
        InProcessConfig::new().with_unknown_names(UnknownNames::accept()),
    );
    let answer = send(&client, TRANSACT, &headers, br#"{"x":1}"#.to_vec()).await;
    assert!(answer.starts_with("200"), "{answer}");
    assert_eq!(calls.load(Ordering::SeqCst), 1);
    // A host's layer sees no request that is refused, and every other.
    let client = in_process_with(
        router(&calls, false),
        InProcessConfig::new().with_interceptor(Deny),
    );
    let answer = send(&client, TRANSACT, &headers, br#"{"x":1}"#.to_vec()).await;
    assert!(answer.contains(REASON_UNKNOWN_NAME), "{answer}");
    let answer = send(&client, TRANSACT, &headers, b"{}".to_vec()).await;
    assert!(answer.contains("permission_denied"), "{answer}");
    assert_eq!(calls.load(Ordering::SeqCst), 1);
}

fn repository() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("..")
}

fn files(dir: &Path, extension: &str, out: &mut Vec<PathBuf>) {
    for entry in fs::read_dir(dir).expect("a directory") {
        let path = entry.expect("an entry").path();
        let name = path
            .file_name()
            .unwrap_or_default()
            .to_string_lossy()
            .into_owned();
        if path.is_dir() {
            if !name.starts_with('.')
                && !["target", "testdata", "tests", "node_modules"].contains(&name.as_str())
            {
                files(&path, extension, out);
            }
        } else if path.extension().is_some_and(|x| x == extension) {
            out.push(path);
        }
    }
}

/// Every service of every contract of the repository has its description in the set, so the rule holds for it.
#[test]
fn every_contract_of_the_repository_is_described() {
    let mut protos = Vec::new();
    files(&repository(), "proto", &mut protos);
    let mut services = 0;
    for proto in protos {
        let text = fs::read_to_string(&proto).expect("a proto");
        let package = text
            .lines()
            .find_map(|l| l.strip_prefix("package "))
            .map_or("", |p| p.trim_end_matches(';'));
        for name in text.lines().filter_map(|l| l.strip_prefix("service ")) {
            let name = name.split([' ', '{']).next().unwrap_or_default();
            let full = format!("{package}.{name}");
            assert!(
                CONTRACTS.service_by_name(&full).is_some(),
                "{full} of {} is not described: is its module in buf.yaml?",
                proto.display()
            );
            services += 1;
        }
    }
    assert!(services > 20, "only {services} services found");
}

/// No Rust source of the repository makes a Connect service but the three of this crate, and each of them adds the rule.
#[test]
fn no_service_is_made_without_the_rule() {
    let mut sources = Vec::new();
    files(&repository(), "rs", &mut sources);
    let mut made = Vec::new();
    for source in sources {
        let name = source
            .file_name()
            .unwrap_or_default()
            .to_string_lossy()
            .into_owned();
        if name == "tests.rs" || name.ends_with("_tests.rs") {
            continue;
        }
        let text = fs::read_to_string(&source).expect("a source");
        let code: String = text
            .lines()
            .filter(|l| !l.trim_start().starts_with("//"))
            .collect::<Vec<_>>()
            .join("\n");
        for other in [
            "connectrpc::server::Server",
            "into_axum",
            "connectrpc::Server",
        ] {
            assert!(
                !code.contains(other),
                "{} serves by {other}",
                source.display()
            );
        }
        if code.contains("ConnectRpcService::new(") {
            assert!(
                code.contains(".with_interceptor(cfg.unknown_names)"),
                "{} makes a service without the rule",
                source.display()
            );
            made.push(name);
        }
    }
    made.sort();
    assert_eq!(made, ["client.rs", "net.rs", "server.rs"]);
}

/// The cost of the walk, printed: `cargo test --release -p atoom-socket -- --ignored --nocapture cost`.
#[test]
#[ignore = "a measurement"]
fn cost() {
    let put = r#"{"key":"aGVsbG8gd29ybGQ=","value":"aGVsbG8gd29ybGQgaGVsbG8gd29ybGQ=","expiresAt":"2027-01-01T00:00:00Z","log":true}"#;
    let wire = len(
        2,
        &[
            len(1, b"hello world"),
            len(2, &[7; 24]),
            len(3, &num(1, 1_800_000_000)),
            num(5, 1),
        ]
        .concat(),
    );
    for target in [300usize, 4 << 20] {
        let n = (target / put.len()).max(1);
        let text = format!(r#"{{"puts":[{}]}}"#, vec![put; n].join(","));
        let bytes = wire.repeat((target / wire.len()).max(1));
        for (what, format, body) in [
            ("json", CodecFormat::Json, text.as_bytes()),
            ("binary", CodecFormat::Proto, bytes.as_slice()),
        ] {
            let rule = UnknownNames::default();
            let rounds = if body.len() > 1 << 20 { 20 } else { 20_000 };
            let start = Instant::now();
            for _ in 0..rounds {
                assert_eq!(said(&rule, TRANSACT, format, body), None);
            }
            let walk = start.elapsed() / rounds;
            // For scale: a parse of the same JSON that keeps nothing.
            let start = Instant::now();
            for _ in 0..rounds {
                if format == CodecFormat::Json {
                    let _: serde::de::IgnoredAny = serde_json::from_slice(body).expect("json");
                }
            }
            let parse = start.elapsed() / rounds;
            println!(
                "{what}: {} bytes, walk {walk:?}, bare JSON parse {parse:?}",
                body.len()
            );
        }
    }
}
