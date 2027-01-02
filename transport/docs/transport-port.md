# The transport port

`atoom.transport.v1alpha1.TransportService`: a **transport** carries messages from many emitters to one consumer. It is a queue that holds a message until the consumer says it has dealt with it, so that nothing is lost between the moment an emitter hands a message over and the moment the consumer has it. The transport does not look inside a message. What the messages are is the consumer's: the first consumer of this port, the audit writer, is [truvity/audit](https://github.com/truvity/audit)'s, and so is what its payloads hold.

The contract is [transport.proto](../proto/atoom/transport/v1alpha1/transport.proto); this page is its rules in prose, and the conformance kit ([README](../conformance/README.md), [the suite](../conformance/docs/suite.md)) holds every driver to them.

The port has four calls:

| Call | Who | What it does |
| --- | --- | --- |
| `Capabilities` | the emitters | says under which name this caller's messages are delivered, and how large one may be ([below](#capabilities)) |
| `Emit` | the emitters | hands one message to the transport; the answer says the transport has it |
| `Receive` | the consumer | a stream of batches of deliveries, from the oldest message not yet acknowledged |
| `Ack` | the consumer | says that deliveries are done, so that the transport may let them go |

A message is a `Message`: an `id` (its own unique id) and a `payload` (opaque bytes, at least one). The consumer packs what it needs into the payload ([record 0025](../../docs/decisions/0025-generic-blob-transport-and-index.md)). The field numbers are those of the message before it was made generic (1 and 2; 3, which carried `usage`, is reserved), so the bytes a driver kept from before read the same.

## The contract

- **An emit that was answered is kept.** `blocking` asks for the answer only once the message is durable; a driver for which every accepted message is durable (the spool) answers the same either way.
- **An emit without a good answer is unknown, not "not sent".** The transport may have the message, and it may still get it later. That is so for `deadline_exceeded`, `canceled`, `unavailable`, `internal`, `unknown` and a connection that broke: the answer may have been lost, or the request may still be on its way to the backend. The way on is to emit again under the same id, which the consumer counts once (below). A caller that must not count something that did not happen sends a second message that takes the first one back, or emits only after the thing happened. Only these answers say that nothing was stored, each given before the message reaches the backend: `invalid_argument`, `permission_denied`, `unauthenticated` (a host's own check), `resource_exhausted` (a request over the server's read limit) and `unimplemented`.
- **The emitter is named by the driver, never by the message.** A delivery carries `emitter`: who the driver took the caller to be, from the peer credentials of the socket or from the host's own naming. A driver does not take the name from a field the caller sends.
- **The name is never empty.** A driver never delivers an empty emitter name. A host that names a caller by an empty string has not named it: the call is refused like that of an unknown caller (`permission_denied`/`caller`), and nothing is stored.
- **The name arrives unchanged, or the call is refused.** A driver carries the name as it is or refuses the caller (`invalid_argument`/`schema` at `emitter`), on `Emit` and on `Capabilities` alike, and nothing is stored. What a driver cannot carry is its backend's: the spool carries every name; `nats` and `sqs` say what they refuse ([nats](../nats/docs/nats.md), [sqs](../sqs/docs/sqs.md)).
- **Ordered.** A stream delivers the messages in the order they were emitted, and the `delivery_id`s of the deliveries increase with that order. An id is what the consumer acknowledges.
- **At least once.** A message that was delivered and not acknowledged comes again, under the same id, to the next `Receive` (after the consumer restarted, or the driver did). A message that was acknowledged does not come again. An id the driver does not know is ignored, so a repeated acknowledgement is harmless.
- **One consumer.** While a `Receive` stream is open, another `Receive` is refused with `already_exists`: two consumers would split the order between them. A driver learns that a consumer went away when it sees the stream end, which is some time after the consumer dropped it (the cancel travels the connection, and the driver's side of the stream ends on its own task). A consumer that opens a new stream right after dropping one may therefore be refused with `already_exists` for that while; it opens another (as after any stream that ends on an error). The refusal comes either as the answer to the call or as the first message of the stream: a Connect server stream is answered before its handler has run, so a driver's refusal is the stream's end-of-stream error, and a consumer looks at both.
- **One message, by the id.** A message may come more than once: again after its consumer went away, and twice when an emitter emitted it twice under one id (a retry after an answer it did not get). Every delivery of an id carries the same payload, so a consumer that keeps one message for each id (the audit writer's dedup) counts a message once. A driver accepts an emit of an id it has seen (it may keep both or drop the second: JetStream and SQS FIFO drop it within their windows). The kit's case `a_redelivered_or_repeated_message_is_one_message` holds every driver to it (the owner's decision, [record 0022](../../docs/decisions/0022-the-blocks-order-after-0-7-0.md)).
- **A window.** A driver may hold back later messages until the consumer acknowledges earlier ones (an SQS FIFO queue hands out nothing of a group while part of it is in flight). A consumer acknowledges what it is done with as it goes, on a timer rather than waiting for a full batch; the kit acknowledges as it takes where it emits on an open stream.
- **Never drops.** A driver that is full refuses the emit with `unavailable`; it does not drop an earlier message and does not drop the new one silently. Whether a producer may then drop, count or block is the producer's rule, not the transport's.
- **A stream** that ends on an error tells the consumer to open another; a fresh stream starts from the oldest message not yet acknowledged.

## Capabilities

Every driver offers `Emit`, `Receive` and `Ack`; a driver may serve them on separate servers, and answers `unimplemented` / `unsupported` to a call that its server does not serve.

`Capabilities` tells a sender, before its first message, what an `Emit` of this caller would meet:

| Field | What it says |
| --- | --- |
| `emitter` | exactly the `Delivery.emitter` that this caller's messages get now; never empty |
| `max_message_bytes` | the driver's bound on the Protobuf encoding of `Message` (id and payload); 0: not told |

- **The same caller, the same refusals.** The driver names and checks the caller as on `Emit`: `permission_denied`/`caller`, and `invalid_argument` at `emitter` (`bound`, or `schema` for a name it cannot carry). The answer is for the process that asks: a helper that asks for another process gets its own name, and a host that names callers by a token is asked with the credentials of the `Emit`.
- **Nothing is sent or stored**, and the backend is not called. The transport does not judge the name: whether the consumer takes it is the consumer's rule.
- **It holds for now.** A driver started again may answer otherwise, so it is an early check and not a promise. The size is what the driver accepts: a backend set lower still refuses.
- **It is optional.** A driver without the call answers `unimplemented`, which a client reads by the code, and goes on without. It belongs to the emit side: a server of the consumer's side answers `unimplemented`.

| Driver | `max_message_bytes` |
| --- | --- |
| spool | 1 MiB; less when the bound of its directory holds no message that large |
| nats | `Options.MessageMax`, 768 KiB by default |
| sqs | `Options.MessageMax`, 196 401 octets by default |

Open: a driver that cannot keep the order (a queue with several partitions) or the single consumer would need to declare it. Whether that becomes part of `Capabilities` is decided with the first such driver.

## Refusals

Every refusal is a Connect error with the `Refusal` detail of [common](../../common/docs/refusal.md): a reason from a closed list and the path of the field at fault, never a value.

| Code | Reason | When |
| --- | --- | --- |
| `invalid_argument` | `schema` | an emit with no message, an empty id or an empty payload; the field is `message`, `message.id` or `message.payload`; a caller whose name the driver cannot carry unchanged; the field is `emitter` |
| `invalid_argument` | `bound` | a message or an emitter name over the driver's limit; more ids in one `Ack` than the driver takes |
| `permission_denied` | `caller` | the host could not tell who the caller is, or named it by an empty string |
| `already_exists` | `taken` | `Receive` while another stream is open |
| `unavailable` | `engine` | the bound is full, the disk failed, or an earlier failure left the files uncertain; the message is the reason only |
| `unimplemented` | `unsupported` | a call that this server does not serve (a spool serves `Emit` and `Capabilities` on one server, `Receive` and `Ack` on another) |

## Drivers

| Driver | Backend | Where it fits |
| --- | --- | --- |
| [transport/spool](../spool/README.md) | a local directory of fsync'd segment files, bounded | a host with a disk, where a message must survive the consumer being down |
| [transport/sqs](../sqs/README.md) (Go) | an Amazon SQS FIFO queue | Lambda (step B9): a Go driver that the function mounts in process, so a function on Lambda needs no spool sidecar as an extension ([record 0022](../../docs/decisions/0022-the-blocks-order-after-0-7-0.md)). SQS delivers at least once, and the kit's redelivery and duplicate case holds it to one message by id; a FIFO group gives it a window of one receive |
| [transport/nats](../nats/README.md) (Go) | a NATS JetStream stream and a durable consumer | a cluster that runs NATS: a Go driver a host mounts in process, so that its messages need no sidecar (step B9, [record 0023](../../docs/decisions/0023-session-to-done-first.md)); the delivery id is the stream sequence, a retry is dropped by `Nats-Msg-Id`, the connection and its credentials are the host's; a host that only consumes states the receive-only role and names no subject or emitter, and its `Emit` and `Capabilities` are `unimplemented` / `unsupported` |

## The call context

Every call carries the deadline and the correlation id of the request it is part of, `Receive` included. The rules are on [the call context](../../docs/call-context.md). A Rust client: `TransportServiceClient` over `atoom_socket::dial`; a Go client: `transportv1alpha1connect.NewTransportServiceClient(hc, url, call.ClientOptions()...)`.

## A driver of your own

Serve `TransportService` (Go: implement `transportv1alpha1connect.TransportServiceHandler`; Rust: implement the `TransportService` trait of the crate `atoom-transport`), serve it on a socket or mount it in a process, and run the kit against it: `transport-conformance --emit-socket PATH --receive-socket PATH` (the same path twice for a driver that serves both sides on one socket). A driver passes the suite or it is not a driver. The kit speaks the contract only, so the driver may be written in any language.
