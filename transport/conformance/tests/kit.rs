//! The kit judges a driver: a driver that is wrong in each way the suite looks for fails the case that looks for it, and a driver that
//! does everything the contract asks passes every case.

#![allow(refining_impl_trait)]
#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use atoom_common::refusal;
use atoom_socket::{ServerConfig, dial};
use atoom_transport::atoom::transport::v1alpha1::{
    AckRequest, AckResponse, CapabilitiesRequest, CapabilitiesResponse, Delivery, EmitRequest,
    EmitResponse, Message, ReceiveRequest, ReceiveResponse, TransportService, TransportServiceExt,
};
use atoom_transport_conformance::{
    Case, empty_name_case, report, require_every_case, transport_suite,
};
use buffa::Message as _;
use connectrpc::error::ErrorCode;
use connectrpc::{
    ConnectError, RequestContext, Response, Router, ServiceRequest, ServiceResult, ServiceStream,
};

/// Lets go of the consumer slot when the stream that holds it is dropped, or `late` after that.
struct Held(Arc<AtomicBool>, Option<Duration>);

impl Drop for Held {
    fn drop(&mut self) {
        let slot = self.0.clone();
        match self.1 {
            None => slot.store(false, Ordering::SeqCst),
            // A driver over a network learns that its consumer went away some time after the consumer dropped the stream.
            Some(late) => {
                std::thread::spawn(move || {
                    std::thread::sleep(late);
                    slot.store(false, Ordering::SeqCst);
                });
            }
        }
    }
}

/// A queue in memory, with a way to be wrong about each rule of the suite.
#[derive(Clone, Default)]
struct Queue {
    items: Arc<Mutex<Vec<(u64, Message)>>>,
    seq: Arc<Mutex<u64>>,
    taken: Arc<AtomicBool>,
    /// Drops a message once it is delivered.
    forgets_on_delivery: bool,
    /// Serves any number of consumers.
    two_consumers: bool,
    /// Takes a message with no id.
    accepts_empty_id: bool,
    /// An acknowledgement removes nothing.
    ack_does_nothing: bool,
    /// Lets go of a dropped consumer only this long after the drop.
    late_release: Option<Duration>,
    /// A message delivered again comes with only part of its payload.
    redelivery_cuts_payload: bool,
    /// Refuses an emit of an id it took before (a producer's retry).
    refuses_a_repeated_id: bool,
    /// Does not have Capabilities.
    no_capabilities: bool,
    /// Capabilities names another emitter than the deliveries carry.
    says_another_name: bool,
    /// Capabilities stores something.
    capabilities_stores: bool,
    /// What the size told by Capabilities is off by.
    size_off: i32,
    /// Capabilities tells no size (0).
    tells_no_size: bool,
    /// The host names every caller by an empty string.
    empty_host_name: bool,
    /// Takes a caller named by an empty string, and delivers under it.
    delivers_empty_name: bool,
    /// This is the consumer's side of a driver with two sockets.
    consumer_side: bool,
    /// The consumer's side answers Capabilities.
    consumer_side_answers: bool,
    delivered: Arc<Mutex<HashSet<u64>>>,
    ids: Arc<Mutex<HashSet<String>>>,
}

/// The most octets of an encoded message the queue takes.
const MAX: usize = 4096;

impl Queue {
    /// The emitter the host names the caller by, with the refusal of an empty one.
    fn emitter(&self) -> Result<&'static str, ConnectError> {
        match (self.empty_host_name, self.delivers_empty_name) {
            (false, _) => Ok("test@kit"),
            (true, true) => Ok(""),
            (true, false) => Err(refusal::new(ErrorCode::PermissionDenied, "caller", "")),
        }
    }

    fn store(&self, m: Message) {
        let mut seq = self.seq.lock().unwrap();
        *seq += 1;
        self.items.lock().unwrap().push((*seq, m));
    }
}

impl TransportService for Queue {
    async fn capabilities(
        &self,
        _ctx: RequestContext,
        _request: ServiceRequest<'_, CapabilitiesRequest>,
    ) -> ServiceResult<CapabilitiesResponse> {
        if self.no_capabilities || (self.consumer_side && !self.consumer_side_answers) {
            return Err(refusal::new(ErrorCode::Unimplemented, "unsupported", ""));
        }
        let name = self.emitter()?;
        if self.capabilities_stores {
            self.store(Message {
                id: "stored-by-capabilities".into(),
                payload: b"x".to_vec(),
                ..Message::default()
            });
        }
        Response::ok(CapabilitiesResponse {
            emitter: if self.says_another_name {
                "other@kit".into()
            } else {
                name.into()
            },
            max_message_bytes: if self.tells_no_size {
                0
            } else {
                u32::try_from(MAX)
                    .unwrap()
                    .saturating_add_signed(self.size_off)
            },
            ..CapabilitiesResponse::default()
        })
    }

    async fn emit(
        &self,
        _ctx: RequestContext,
        request: ServiceRequest<'_, EmitRequest>,
    ) -> ServiceResult<EmitResponse> {
        self.emitter()?;
        let req = request.to_owned_message();
        let m = req
            .message
            .as_option()
            .ok_or_else(|| refusal::new(ErrorCode::InvalidArgument, "schema", "message"))?;
        if m.id.is_empty() && !self.accepts_empty_id {
            return Err(refusal::new(
                ErrorCode::InvalidArgument,
                "schema",
                "message.id",
            ));
        }
        if m.payload.is_empty() {
            return Err(refusal::new(
                ErrorCode::InvalidArgument,
                "schema",
                "message.payload",
            ));
        }
        if !self.ids.lock().unwrap().insert(m.id.clone()) && self.refuses_a_repeated_id {
            return Err(refusal::new(
                ErrorCode::AlreadyExists,
                "taken",
                "message.id",
            ));
        }
        if usize::try_from(m.encoded_len()).unwrap() > MAX {
            return Err(refusal::new(ErrorCode::InvalidArgument, "bound", "message"));
        }
        self.store(m.clone());
        Response::ok(EmitResponse::default())
    }

    async fn receive(
        &self,
        _ctx: RequestContext,
        _request: ServiceRequest<'_, ReceiveRequest>,
    ) -> ServiceResult<ServiceStream<ReceiveResponse>> {
        if !self.two_consumers && self.taken.swap(true, Ordering::SeqCst) {
            return Err(refusal::new(ErrorCode::AlreadyExists, "taken", ""));
        }
        let held = Held(self.taken.clone(), self.late_release);
        let items = self.items.clone();
        let forget = self.forgets_on_delivery;
        let delivered = self.delivered.clone();
        let cut = self.redelivery_cuts_payload;
        let emitter = if self.delivers_empty_name && self.empty_host_name {
            ""
        } else {
            "test@kit"
        };
        // What is queued now in one batch, then whatever is emitted later, polled; the stream holds the consumer slot until it is dropped.
        let stream = futures::stream::unfold((held, 0u64), move |(held, after)| {
            let items = items.clone();
            let delivered = delivered.clone();
            async move {
                loop {
                    let batch: Vec<(u64, Message)> = items
                        .lock()
                        .unwrap()
                        .iter()
                        .filter(|(s, _)| *s > after)
                        .cloned()
                        .collect();
                    if let Some(last) = batch.last().map(|(s, _)| *s) {
                        if forget {
                            items.lock().unwrap().retain(|(s, _)| *s > last);
                        }
                        let resp = ReceiveResponse {
                            deliveries: batch
                                .into_iter()
                                .map(|(s, mut m)| {
                                    if !delivered.lock().unwrap().insert(s) && cut {
                                        m.payload.truncate(1);
                                    }
                                    Delivery {
                                        delivery_id: s,
                                        emitter: emitter.into(),
                                        message: m.into(),
                                        ..Delivery::default()
                                    }
                                })
                                .collect(),
                            ..ReceiveResponse::default()
                        };
                        return Some((Ok::<_, ConnectError>(resp), (held, last)));
                    }
                    tokio::time::sleep(Duration::from_millis(20)).await;
                }
            }
        });
        Response::stream_ok(Box::pin(stream))
    }

    async fn ack(
        &self,
        _ctx: RequestContext,
        request: ServiceRequest<'_, AckRequest>,
    ) -> ServiceResult<AckResponse> {
        if !self.ack_does_nothing {
            let ids: Vec<u64> = request.delivery_ids.iter().copied().collect();
            self.items.lock().unwrap().retain(|(s, _)| !ids.contains(s));
        }
        Response::ok(AckResponse::default())
    }
}

/// A queue served on a socket, until it is stopped.
struct Served {
    socket: PathBuf,
    stop: tokio::sync::oneshot::Sender<()>,
    server: tokio::task::JoinHandle<()>,
    _dir: tempfile::TempDir,
}

impl Served {
    async fn start(queue: Queue) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("transport.sock");
        let router: Router = Arc::new(queue).register(Router::new());
        let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
        let path = socket.clone();
        let server = tokio::spawn(async move {
            atoom_socket::serve(ServerConfig::new(path), router, async {
                let _ = stopped.await;
            })
            .await
            .unwrap();
        });
        for _ in 0..200 {
            if Path::new(&socket).exists() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        Self {
            socket,
            stop,
            server,
            _dir: dir,
        }
    }

    async fn down(self) {
        let _ = self.stop.send(());
        self.server.await.unwrap();
    }
}

async fn judge(queue: Queue) -> Vec<Case> {
    let s = Served::start(queue).await;
    // One socket for both sides: the contract does not ask for two.
    let cases = transport_suite(dial(&s.socket), dial(&s.socket)).await;
    s.down().await;
    cases
}

/// The suite against a driver with two sockets over the one queue.
async fn judge_split(queue: Queue) -> Vec<Case> {
    let consumer = Queue {
        consumer_side: true,
        ..queue.clone()
    };
    let (e, r) = (Served::start(queue).await, Served::start(consumer).await);
    let cases = transport_suite(dial(&e.socket), dial(&r.socket)).await;
    e.down().await;
    r.down().await;
    cases
}

async fn judge_empty_name(queue: Queue) -> Case {
    let s = Served::start(queue).await;
    let case = empty_name_case(dial(&s.socket), dial(&s.socket)).await;
    s.down().await;
    case
}

fn failed(cases: &[Case]) -> Vec<&'static str> {
    cases.iter().filter(|c| !c.passed).map(|c| c.name).collect()
}

#[tokio::test]
async fn a_driver_that_does_what_the_contract_asks_passes_every_case() {
    let cases = judge(Queue::default()).await;
    let mut out = Vec::new();
    let verdict = report(&cases, &mut out);
    assert!(verdict.is_ok(), "{}", String::from_utf8_lossy(&out));
    assert_eq!(cases.len(), 10);
    assert!(cases.iter().all(|c| !c.skipped), "{cases:?}");
}

#[tokio::test]
async fn a_driver_with_two_sockets_must_refuse_capabilities_on_the_consumers() {
    let cases = judge_split(Queue::default()).await;
    assert!(failed(&cases).is_empty(), "{cases:?}");
    assert_eq!(cases.len(), 11);
    let cases = judge_split(Queue {
        consumer_side_answers: true,
        ..Queue::default()
    })
    .await;
    assert_eq!(failed(&cases), ["the_consumer_side_refuses"], "{cases:?}");
}

/// A driver without the call passes, with the cases of it skipped.
#[tokio::test]
async fn a_driver_without_capabilities_passes_with_its_cases_skipped() {
    let cases = judge(Queue {
        no_capabilities: true,
        ..Queue::default()
    })
    .await;
    let mut out = Vec::new();
    assert!(
        report(&cases, &mut out).is_ok(),
        "{}",
        String::from_utf8_lossy(&out)
    );
    let skipped: Vec<_> = cases.iter().filter(|c| c.skipped).map(|c| c.name).collect();
    assert_eq!(
        skipped,
        [
            "capabilities_names_the_emitter_of_a_delivery",
            "capabilities_stores_nothing",
            "the_size_told_is_accepted"
        ]
    );
}

/// A size of 0 is "not told", which the port allows: it passes also where the driver is required to have the call.
#[tokio::test]
async fn a_driver_that_tells_no_size_passes_where_capabilities_is_required() {
    let mut cases = judge(Queue {
        tells_no_size: true,
        ..Queue::default()
    })
    .await;
    require_every_case(&mut cases);
    assert!(failed(&cases).is_empty(), "{cases:?}");
}

#[tokio::test]
async fn an_empty_name_is_refused_and_a_driver_that_delivers_one_fails() {
    let host = Queue {
        empty_host_name: true,
        ..Queue::default()
    };
    let case = judge_empty_name(host.clone()).await;
    assert!(case.passed, "{case:?}");
    let case = judge_empty_name(Queue {
        delivers_empty_name: true,
        ..host
    })
    .await;
    assert!(!case.passed, "{case:?}");
}

/// A driver learns that a consumer went away only after it dropped the stream, and refuses the next `Receive` until then: the refusal
/// comes as the first message of the stream (the CI flake of 2026-11-24/25 on macOS against the spool). The kit opens again.
#[tokio::test]
async fn a_driver_that_lets_go_of_a_consumer_late_passes_every_case() {
    let cases = judge(Queue {
        late_release: Some(Duration::from_millis(300)),
        ..Queue::default()
    })
    .await;
    let mut out = Vec::new();
    let verdict = report(&cases, &mut out);
    assert!(verdict.is_ok(), "{}", String::from_utf8_lossy(&out));
}

#[tokio::test]
async fn each_wrong_driver_fails_the_case_that_looks_for_it() {
    for (queue, case) in [
        (
            Queue {
                forgets_on_delivery: true,
                ..Queue::default()
            },
            "unacknowledged_messages_come_again",
        ),
        (
            Queue {
                two_consumers: true,
                ..Queue::default()
            },
            "a_second_consumer_is_refused",
        ),
        (
            Queue {
                accepts_empty_id: true,
                ..Queue::default()
            },
            "malformed_emits",
        ),
        (
            Queue {
                ack_does_nothing: true,
                ..Queue::default()
            },
            "acknowledged_messages_do_not_come_again",
        ),
        (
            Queue {
                redelivery_cuts_payload: true,
                ..Queue::default()
            },
            "a_redelivered_or_repeated_message_is_one_message",
        ),
        (
            Queue {
                refuses_a_repeated_id: true,
                ..Queue::default()
            },
            "a_redelivered_or_repeated_message_is_one_message",
        ),
        (
            Queue {
                forgets_on_delivery: true,
                ..Queue::default()
            },
            "a_redelivered_or_repeated_message_is_one_message",
        ),
        (
            Queue {
                says_another_name: true,
                ..Queue::default()
            },
            "capabilities_names_the_emitter_of_a_delivery",
        ),
        (
            Queue {
                capabilities_stores: true,
                ..Queue::default()
            },
            "capabilities_stores_nothing",
        ),
        (
            Queue {
                size_off: 1,
                ..Queue::default()
            },
            "the_size_told_is_accepted",
        ),
        (
            Queue {
                size_off: -1,
                ..Queue::default()
            },
            "the_size_told_is_accepted",
        ),
    ] {
        let cases = judge(queue).await;
        assert!(
            failed(&cases).contains(&case),
            "{case} did not fail: {cases:?}"
        );
    }
}
