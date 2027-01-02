# transport/nats

The NATS JetStream driver of the [transport port](../docs/transport-port.md): the transport contract over one JetStream stream (the log) and one durable consumer. A Go host links it and mounts its handler in its own process, so that its messages reach the consumer with no sidecar ([record 0023](../../docs/decisions/0023-session-to-done-first.md), the owner's decision); the thin main serves both sides on one UNIX socket. It passes the [conformance suite](../conformance/docs/suite.md), the redelivery and duplicate case included.

| | |
| --- | --- |
| Go module | `atoom.id/transport/nats` (requires the port, the common types, [`socket`](../../socket/README.md) and the NATS client `nats.go`; its tests run the NATS server embedded; no other driver) |
| Library | package `nats`: `New(Options)` takes a JetStream context over the host's connection, the stream, the subject, the consumer and the emitter (`Emitter`, or `Identify` for a host that tells its callers apart), and returns a `Service`; `Role: nats.RoleReceive` makes a receive-only driver, which needs neither the subject nor the emitter (below); `Service.Handler()` is the Connect handler to mount in-process or on a server; `Run(ctx, opts, host)` serves it on a server the host provides |
| Thin main | `cmd/nats`: `nats serve --socket PATH --url URL --stream NAME --subject SUBJECT --consumer NAME --emitter NAME [--create] [--ack-wait D] [--creds FILE \| --token-file FILE] [--tls-ca FILE] [--wait-time D]` (`--emitter` has no default: it is the name the consumer knows this sender by), `nats serve --role receive --socket PATH --url URL --stream NAME --consumer NAME [--create [--subject SUBJECT]] ...` (no `--emitter`), `nats version` (and `--version`) |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE`: the [socket guard](../../docs/socket-guard.md) |
| Documentation | [docs/nats.md](docs/nats.md): how the contract maps to JetStream, the redelivery and the consumer's dedup, the permissions |
| Where it came from | [provenance](../../docs/provenance.md#transport-nats) |

## In process

```go
nc, _ := natsgo.Connect(url, natsgo.Token(token)) // the host's connection, with the credentials its deployment gives it
js, _ := jetstream.New(nc)
svc, err := nats.New(nats.Options{
    JetStream: js,
    Stream:    "EXAMPLE",           // the stream of the log
    Subject:   "example.messages",  // the subject the stream captures
    Consumer:  "consumer",          // the consumer's durable consumer
    Emitter:   "example@host",      // the host's name for itself
})
path, h := svc.Handler()
// Mount (path, h) on an in-memory transport (socket.InProcess) and give the client to the emitter.
```

**A host that only consumes** (a writer) states the role and names neither a subject to publish to nor an emitter:

```go
svc, err := nats.New(nats.Options{
    JetStream: js,
    Role:      nats.RoleReceive, // Receive and Ack only; Emit and Capabilities are refused with unimplemented / unsupported
    Stream:    "EXAMPLE",
    Consumer:  "consumer",
})
```

Giving it `Emitter` or `Identify` is refused with `ErrOptions`. `Subject` is optional: with `Create` it is what a stream the driver makes captures, and without it the driver makes the consumer only (a missing stream is then a failure of the backend). The default role, `RoleBoth`, needs and checks what it always did. The thin main's `--role receive` is the same: no `--emitter`, and `--subject` only for `--create`.

**The connection is the host's.** A broker that maps a workload's identity token to a NATS user takes the token as the connection's token (`natsgo.Token`, or `natsgo.TokenHandler` to read a renewed one at each connect; the thin main's `--token-file` does that); a credentials file is `natsgo.UserCredentials` (`--creds`). nats.go closes a connection for good when a server refuses its login twice in a row with the same error; the thin main sets `natsgo.IgnoreAuthErrorAbort` and tries again, and a host that reads a renewed token should set it too.

**Set `natsgo.ReconnectBufSize(-1)` too**, as the thin main does. Without it nats.go keeps up to 8 MB of publishes while it has no connection and sends them after the reconnect, when the calls that made them have long ended: a message whose `Emit` failed would be stored. Below zero it keeps none: a publish or a request made while the connection is away fails at once with `nats.ErrReconnectBufExceeded`, that of your own code on the same connection too (an acknowledgement and a JetStream call included), and you try it again. The driver hands nats.go nothing while it sees no connection, and waits and tries again itself ([what a cut does](docs/nats.md#a-cut-of-the-connection)), but only this option closes the moment between its look and the publish; without it the driver logs one warning. It does not refuse the connection, so that a host that runs today still starts.

The driver takes the JetStream context and knows nothing of how the connection was authorised ([record 0021](../../docs/decisions/0021-drivers-know-no-deployment-shapes.md)).

## What it keeps

- **The order of the publishes, and the stream sequence as the delivery id.** The id is the same for a message that comes again, after a restart of the driver too, and grows with the order.
- **A retry is one message.** An emit publishes with `Nats-Msg-Id` set to the message's id, and JetStream drops a publish of an id it has seen within the stream's duplicate window.
- **What it delivered, until it is acknowledged.** A message whose stream ended comes first on the next stream under its id, with no new pull; one that JetStream delivers again after the ack wait takes the place of the held one and is not delivered twice on a stream. An ack waits for JetStream's answer.
- **Nothing on disk of its own.** The stream's storage is the server's; the held deliveries are in memory, and a restart gets them again from JetStream after the ack wait.
- **What NATS said stays in the journal.** A refusal carries a code and the reason `engine`, never NATS's text. Of failing emits the journal has the first (`NATS failed`) and the first that works again (`NATS works again`), not one line for each call.
- **The thin main does not serve a dead connection.** When nats.go closes its connection for good (an error of the server that it does not know, for one), `nats serve` logs one line, answers the calls under way and exits with status 1, so that its supervisor starts it again; a host with its own connection sets `natsgo.ClosedHandler` for the same.
- **Nothing of an `Emit` is sent after it has ended.** A message that had left before it ended may still be stored: the caller does not know ([the contract](../docs/transport-port.md#the-contract)).

## Telemetry

The thin main sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`go test ./...` runs the driver against a real NATS server with JetStream embedded in the test process (`internal/natstest`), through the Connect handler on an in-memory transport and through the UNIX socket of the thin main (with a token read from a file, and the guard). `just conformance` runs the transport kit against the thin main over the same server run as a process (`internal/natstest/cmd/natsserver`), once with both sides on one socket and once split by role, an emitting main and a `--role receive` main on one stream. No container and no network beyond the loopback.
