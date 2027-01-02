# The socket guard

Every thin main of atoom serves its driver on a UNIX socket, and every one of them guards that socket the same way, in Rust (the crate [`atoom-socket`](../socket/README.md)) and in Go (the module `atoom.id/socket`, the same directory). This page says what the guard does, what the flags are, and what it leaves to the host. The guard is atoom's, so that a consumer such as sluis runs atoom's own programs and writes no host of its own around them.

The guard knows no names. It knows a **uid**, which the kernel reports for each connection, and nothing of who that uid is in any registry: a host that names its callers maps the uid it is handed to a name of its own. The refusal, the flags and the defaults are the same for every driver.

## What it does

1. **Admits only the allowed uids.** For each connection the server reads the peer's credentials from the kernel once (`SO_PEERCRED` on Linux; `LOCAL_PEERCRED`, which is what `getpeereid` answers, on macOS and FreeBSD). Every call on it is checked **before its message is decoded**: a caller whose uid is not in the allowed set is refused with the Connect code `permission_denied` and the [refusal](../common/docs/refusal.md) reason **`caller`**, and the handler never runs. The answer has the shape of the protocol the caller spoke (Connect unary, Connect stream, gRPC), and carries the `Refusal` as an error detail in every shape (in the gRPC shape, in `grpc-status-details-bin`), so no caller parses the message; the guard decides on the request head, and no byte of the body is read, so a refused caller cannot make the server read or decompress a large body. The refusal is logged (reason and uid, and in Rust the procedure; never a payload).
2. **Gives the socket its group and mode.** `--socket-gid` sets the group and `--socket-mode` the mode. The socket is made under a temporary name, given its group and then its mode, and renamed, so it is never reachable at its final name with a wider mode or another group than asked for. A failure leaves no socket behind. The process must be a member of the group; a gid of 0 is refused.
3. **Stamps the version.** Every main with subcommands answers `version`, and every main `--version`, with the version of the build: `<name> <version>` (`store-memory` and `destination-memory`, which have no subcommands, answer `--version` only). The Rust mains take it from `ATOOM_VERSION` at build time, and the version of the workspace without it; the Go mains take it from `-ldflags "-X main.version=..."`, and the module version without it. It is not put on the wire: no call carries it.
4. **Hands the peer to the handler.** A handler that needs the caller reads the peer the guard found: Rust `atoom_socket::peer(ctx.extensions())` (`Peer { uid, gid, pid }`), Go `socket.PeerFromContext(ctx)`. The pid is not known on macOS (`None`, `0`). Only the spool uses it today: its `Emit` names the emitter from the peer (below).
5. **Reads at most 4 MiB of a message.** An admitted call reads at most 4 MiB of one request message, on the wire and again once it is decompressed (gzip), in every shape (Connect unary, Connect GET, Connect stream, gRPC, gRPC-Web); a larger one is answered `resource_exhausted`: a unary call before its handler runs, and in a stream the receive of that message fails, the handler being already running. A message is read as its bytes arrive, so a length announced alone holds no memory. A message announced as gzip that does not inflate is `invalid_argument`; the name of the encoding is matched exactly, as the Connect library matches it, and a gzip Connect GET whose message does not decode is refused, never handed on compressed. The limit is the same in both languages and on both listeners. A host raises or lowers it per block: Rust `ServerConfig::with_read_max_bytes(n)` and `TlsConfig::with_read_max_bytes(n)` (`DEFAULT_READ_MAX_BYTES`), Go `Config.ReadMaxBytes` and `TLSConfig.ReadMaxBytes` (`socket.DefaultReadMaxBytes`). In both languages 0 is the default; in Go a negative value is an error at the start.
6. **Limits each connection.** See [the limits of a connection](#the-limits-of-a-connection).

## The limits of a connection

The same in both languages. A value of 0 is the default; a value out of range is an error at the start.

| setting (Go, `Config` and `TLSConfig`) | Rust (`ServerConfig` and `TlsConfig`) | network listener | UNIX socket | range |
| --- | --- | --- | --- | --- |
| `MaxConcurrentStreams` | `max_concurrent_streams` | 100 | 250, as one connection often carries the calls of many people | 1 to 10000 |
| `MaxReadFrameSize` | `max_frame_size` | 16 KiB | 16 KiB | 16 KiB to 16 MiB - 1 |
| `AnswerTimeout` | `answer_timeout` | 2 minutes | 2 minutes | not negative; Rust: `Duration::MAX`: no limit |
| `ReceiveWindow` | `receive_window` | 1 MiB | not a setting | 65535 bytes to 16 MiB |
| `MaxUnaccepted` | `max_unaccepted` | 64 | no limit | negative: no limit |
| `AcceptTimeout` | `accept_timeout` | 10 s | no limit | Go: negative, Rust: `Duration::MAX`: no limit |

In Rust, `with_connection_limits(streams, frame, answer)` sets the first three and `with_acceptance_limits(places, time)` the last two.

### Connections not accepted yet (network listener)

A connection is **accepted** once a first call on it has passed the authenticator and the host's rule. From then on it is never counted again, and nothing below applies to it. An authenticator that lets an anonymous caller pass makes that caller's connection accepted.

Until then, counted from the moment the connection has its place, its TLS handshake included:

- it is closed after `AcceptTimeout`, whatever it does. The time in which the authenticator and the rule have one of its calls is not counted, up to 30 s of it, so a first check that waits some seconds for a key set succeeds;
- at most 16 of its calls are examined at once, the refused ones included. A further call waits until one is admitted, or until a call that its client gave up, and that came to no verdict (`keys`, or the check ended by the give-up), makes room. So a cold connection with more than 16 callers waits for two rounds of a slow check, not one;
- it ends at its 16th refused call (the answer says to leave, and it is closed a second later);
- at most 256 KiB of it are read, its handshake included; reading then pauses until it is accepted or closed. This is not a setting. A client's first calls may be large uploads or carry long tokens: the first one admitted lets the rest be read;
- at most `MaxUnaccepted` of them have a place at once. When all places are taken, further connections wait in a line, nothing read of them; one not accepted for a while may be closed to make room.

The line, when `MaxUnaccepted` is a limit:

- at most this many connections wait in it: 8 for each place (512 with the default 64), but no more than a quarter of the soft limit of open files of the process, and never fewer than 16. The limit is read once, when the listener starts, and not changed; if it cannot be read (Go), the line holds 8 for each place and at most 256. A Go program raises its soft limit to about the hard limit when it starts, so there the hard limit is what counts;
- `AcceptTimeout` bounds the wait in it: then the connection is closed. Its time for a place starts when it gets the place;
- a burst larger than the places and the line together is partly closed (before, those connections waited in the system). To let more of it in, raise `MaxUnaccepted`, and the limit of open files where that is what bounds the line;
- it is closed with the listener, at a shutdown before the grace period;
- an accept that fails for the moment (`EMFILE`, `ENFILE`, `ENOBUFS`, `ENOMEM`, `ECONNABORTED`, `ECONNRESET`, `EPROTO`, `ENETDOWN`, `ENOPROTOOPT`, `EHOSTDOWN`, `ENONET` (Linux), `EHOSTUNREACH`, `EOPNOTSUPP` or `ENETUNREACH`; in Go also any error that says it is `Temporary()`, as `net/http` asks, so that a host's own listener can say so) is logged at most every 10 s and tried again after 5 ms, doubling to 1 s; any other error ends the server. Both languages do this on the network listener and the UNIX socket. The listener of the metrics differs: in Go it does what `net/http` does, in Rust it tries again after every error.

A program that is open to a wide network needs a limit in front of it as well. Size the places by [the formula below](#memory-and-how-to-size-a-server). In Rust the calls of a connection that is closed are dropped with it.

A client that gives a connection less time than its turn takes (the default `DialTimeout` is 10 s) fails that attempt; raise `MaxUnaccepted` if many clients come at once.

With the default of 64 places, up to 576 new connections at once (64 with a place and 512 in the line) are not closed for their number, where the limit of open files is at least 2048; with a limit of 1024 the line holds 256, so 320. To choose `MaxUnaccepted` for a steady flow, take about the new clients per second times the seconds that a check of the first call may take (at most 10 s, because clients give up then). For a burst, take more than the clients that come at once times the seconds of a check divided by 10 s: 1000 clients with a check of 2 s all succeed with 256 places; the line has room for at most 8 times the places, so clients beyond 9 times the places at once (fewer where the limit of open files is low) do not all get in at the first attempt.

The authenticator is asked before the body of a call, and must not read it.

The log says so at most every 10 s, with how many were closed and the address with the most. A host's own `TLSConfig.Listener` works as before.

Accepted connections have no limit of their number ([memory](#memory-and-how-to-size-a-server)).

### Memory, and how to size a server

The limits bound what **one connection** holds. To size a server, also set a deadline for calls (`DefaultDeadline`; Go has none unless it is set) and limit the number of accepted connections, which these libraries do not do, on the network listener or on a UNIX socket, in either language.

For the request and answer bodies of accepted connections, count about

> connections × streams × (2 × read limit + answer)

(a message is held as it arrives and again once it is decompressed or decoded; "answer" is the largest answer the service writes). The read limit and the number of streams are the settings to lower where this is more than the host has.

For the connections not accepted yet, size `MaxUnaccepted` by about 2 × places × 3 MiB in Go and places × 0.5 MiB in Rust (measured). At the default of 64 places that is about 384 MiB in Go and 32 MiB in Rust.

An example for a machine with 1 GiB and a service whose messages and answers are at most 1 MiB, in Go:

| setting | value | what it bounds |
| --- | --- | --- |
| `ReadMaxBytes` | 1 MiB | one message |
| `MaxConcurrentStreams` | 8 | one accepted connection: 8 × (2 + 1) MiB = 24 MiB |
| `MaxUnaccepted` | 16 | not accepted: 2 × 16 × 3 MiB = 96 MiB |
| `DefaultDeadline` | 30 s | how long a call that stops half way is held |
| connections in all, limited by the host | 16 | accepted: 16 × 24 MiB = 384 MiB |

Together at most about 480 MiB, which leaves the rest for the program and the system. No more connections than the host admits can wait to be accepted, so the places are not set above that number; the default of 64 is for a host that admits more. A host limits the number of connections outside these libraries: in a proxy or load balancer in front of the program, or in the rules of the machine; a Go host can also wrap `TLSConfig.Listener` in a listener of its own that limits them and gives its connections a `NetConn() net.Conn` method (see [the time of an answer](#what-a-client-sees)), and closes what is over the limit, as a connection counts there before it is accepted too. On a UNIX socket only the allowed uids connect.

Two things a host and its handlers do:

- **A handler heeds its context.** A handler that goes on after its client gave the call up keeps its place among the streams of the connection. In Go over HTTP/2, when as many of them run as the connection has streams, the next call waits and is reset after 10 s without reaching its handler.
- **The time of an answer counts for a stream that waits, too.** Over HTTP/2 in Go, a client that sets priorities (RFC 9218) and takes a slow connection's streams one after another can leave the others without progress for `AnswerTimeout`, and they are ended. A host with such clients sets it longer.

### What a client sees

| limit | what the client sees |
| --- | --- |
| streams at once | it is told the number (HTTP/2 `SETTINGS`) and its library decides: a Go client, that of `socket.DialTLS` too, opens one more connection for the further calls, and a client that keeps to one connection waits; a proxy in between has a rule of its own and may refuse. A stream over the number, sent before the client knew, is reset |
| receive window | its upload waits until the handler reads |
| header over 32 KiB (network listener); over HTTP/1.1 about 32 KiB in Go (`net/http` allows 4 KiB more) and 64 KiB in Rust (the size of a buffer: a head somewhat over it, below about 128 KiB, can pass) | HTTP status 431 |
| message over the read limit | `resource_exhausted` |
| time of an answer, of a refusal | the stream is reset or the connection closed |
| 16th refused call, accept time, no place left | the connection is closed |
| a call not examined because its connection had its 16th refused call, or is closed | `unavailable` / `not_examined` (`ReasonNotExamined`, in Rust `REASON_NOT_EXAMINED`), "not examined: try again on a new connection". The reason says nothing about this call: the client tries once more on a new connection. Nothing is logged and the observer is not told |
| head of a request, or preface of an HTTP/2 connection, not complete in time ([below](#what-a-client-sees)) | the connection is closed |
| more than 16 calls, or 256 KiB, before one is admitted | the rest waits |
| idle for 2 minutes (network listener) | `GOAWAY` (HTTP/2), then the connection is closed |

- **The time of a head.** Go gives every request head over HTTP/1.1 10 s. Rust gives 10 s to the first head of a connection, or its HTTP/2 preface, on both listeners. A later head has no time of its own: on the network listener it ends with the idle time, 2 minutes after the last call (or with the accept time, while the connection is not accepted); on the UNIX socket it has no limit.
- **The time of an answer.** It is not a limit of the whole answer. An answer is written in pieces of at most 256 KiB (Go, HTTP/2), 128 KiB (Go, HTTP/1.1) or 16 KiB (Rust), and each piece has `AnswerTimeout` to be taken. So a long stream that is being taken goes on, and so does a call whose handler has nothing to say yet. At the default, readers of 5 KiB and 2.5 KiB a second take a whole answer over HTTP/1.1 and HTTP/2, in Go and Rust. Over HTTP/2 each stream needs about 2.2 KB a second (Go) or 140 bytes a second (Rust), and a connection that takes 100 such streams at once needs 100 times that. Over HTTP/1.1 it also counts in which steps the reader's system takes bytes off the line (about 128 KiB on a loopback address), so keep `AnswerTimeout` well above the time one step takes. For this the network listener sets `TCP_NOTSENT_LOWAT` to 64 KiB (Go: Linux, Android, macOS and iOS; Rust: Linux and Android), which also bounds what the system holds unsent for one connection. What is said here about slow HTTP/1.1 readers holds for the systems where it is set: elsewhere (FreeBSD, Windows, and in Rust macOS) the system's own rule decides when a write goes on, and a reader of a few KB a second may be cut over HTTP/1.1. A listener of the host's own (`TLSConfig.Listener`, Go) has to give connections on which it can be set: the TCP connections themselves, or wrappers with a `NetConn() net.Conn` method that leads to them; a wrapper without it (`netutil.LimitListener`, for one) is logged once and is served without it, so bound the connections below the TLS listener in another way, or pass the TCP connection through; on the UNIX socket (Rust) the HTTP/1.1 buffer is 64 KiB, as on the network listener, so the head of a request is bounded by about 64 KiB there.
- **One answer.** The time is for a piece, not for the whole answer: an answer of 4 MiB that is taken slowly is held for as long as all its pieces take, each up to `AnswerTimeout`.
- **A message that stops half way.** With a deadline (the call's own, or `DefaultDeadline`; `default_deadline` in Rust, 30 s), the server stops reading the request at it and the call ends with `deadline_exceeded`. In Go this ends the reading of a stream too; in Rust the deadline runs until the handler has begun its answer. With no deadline at all (the default in Go), an admitted call is not ended by the server: a host that wants an end sets `DefaultDeadline`.
- **A refused call** (no token, a wrong token, not admitted, a message over the read limit) has 10 seconds in all, from the refusal to the last byte. This is not a setting. What is left of the request's body is given up within the same time.
- **How it ends.** Go ends the stream (HTTP/2) or the connection (HTTP/1.1). Rust ends the **connection**, with the other calls on it: hyper gives no way to end one stream that waits for its client. A connection that takes no byte at all for `AnswerTimeout` is closed in both.
- **Receive window.** The network listener holds at most `ReceiveWindow` of request bodies of one connection before the handler reads them. A host with little memory sets less; an upload over a line with a long round trip then takes longer.
- **What Go answers by itself (Go).** Some requests are answered by `net/http` and never reach the guard (a header too large, a header HTTP/2 does not allow). Such an answer has 10 seconds in all.
- **Idle connections.** The server closes them itself.
- **In process and admin sockets (Go).** `socket.InProcess` has the same limits. A server that a host makes itself gets them with `socket.LimitServer(srv)`, and its own refusals call `socket.LimitRefusal(w, r)` first. The admin socket of `key/yubikeypiv` does.
- **Sizing.** See [memory](#memory-and-how-to-size-a-server).

## A host's own rule, and the observer of refusals

A host that names its callers (a registry of uids, a call graph between them) does not write a guard of its own: it hands its rule to the same guard ([record 0018](decisions/0018-a-hosts-rule-on-the-socket-guard.md)).

- **The rule.** Rust `Allow::check(|peer, procedure| ...)`, Go `socket.AllowFunc(func(p socket.Peer, procedure string) string { ... })`. It is asked for every call, with the whole peer the kernel reported (uid, gid, pid) and the procedure, before the message is decoded. It admits the call (`Ok(())` in Rust, `""` in Go) or names the reason of the refusal: the call is then answered `permission_denied` with a [refusal](../common/docs/refusal.md) of that reason, in the shape of its protocol, and the handler never runs. An empty reason is `caller`. A connection whose credentials cannot be read is refused with `caller` without asking the rule. The procedure is the path the caller sent: it names what was asked, never who asked. The rule runs on the task or goroutine of the request, so it decides from what it is handed and does not block. A nil Go rule admits nobody.
- **The observer.** Rust `ServerConfig::on_refused` (`ServerConfig::new(path).with_on_refused(|r| ...)`), Go `Config.OnRefused`. It is told of every call the guard refuses, whatever refused it (a uid outside the set, or the host's rule), with the reason, the peer (Go `Known` is false when it could not be read) and the procedure; never a byte of the message. It runs before the refusal is answered, on the request's own task or goroutine, so it must not block: a host that writes the refusal somewhere or counts it past a rate hands it to a task of its own. The guard logs every refusal either way.

- **What the handlers learn.** The rule decides and changes nothing. A host whose handlers need what it knows of the caller (the name of the uid) adds it after the guard: in Rust with `ServerConfig::with_interceptor(i)`, an interceptor that runs for the admitted calls only, before the message is decoded, and puts it in the request's extensions; in Go with a middleware around the handler it gives `socket.Serve`, which runs behind the guard, and puts it in the request's context.

What a uid is called, which names may call which service, and how refusals are audited stay the host's: the guard runs the rule, it does not hold one.

## The flags

The same four on every main that serves a socket (`serve`, or the main itself where it has no subcommand):

| Flag | Meaning |
| --- | --- |
| `--allow-uid UID` | A uid that may call the socket. Repeat it for several. **Exactly** these uids are admitted: the uid of the process is not implied by a list, so list it to admit it. |
| `--allow-any-uid` | Do not check the caller's uid: any process that can open the socket may call, and the file mode is the only guard (what every thin main did before the guard). It excludes `--allow-uid`. |
| `--socket-gid GID` | The group of the socket, so that the members of the group can open it. With it the default mode is 0660. Not 0. |
| `--socket-mode MODE` | The mode of the socket, octal, at most 0777. The default is 0600, or 0660 with `--socket-gid`. |

A bad value is a usage error: exit status 2, nothing started.

A main with a **second socket** has a flag of its own for the callers of that socket, which defaults to the callers of `--allow-uid`; the group and the mode are shared:

| Main | First socket (`--allow-uid`) | Second socket |
| --- | --- | --- |
| `index-sqlite` | `--socket`, the write side | `--read-socket`, the read side: `--read-allow-uid UID` |
| `search-sqlite`, `search-postgres` | `--socket`, the write side | `--read-socket`, the read side: `--read-allow-uid UID` |
| `transport-spool` | `DIR/emit.sock`, the emitters | `DIR/receive.sock`, the consumer: `--receive-allow-uid UID` |

## The default, and why

**The default is the uid the process runs as.** This is the secure choice, and it does not change what a thin main did before: its socket was mode 0600, so only its owner could open it, and the owner is the same uid. The one difference is root, which the file mode let through and the guard refuses unless `--allow-uid 0` names it. A consumer that relied on a wider mode (`--socket-mode` on a Go main, a socket in a group) now says who may call, with `--allow-uid`, or says it wants the old behaviour, with `--allow-any-uid`. The conformance kits and the tests run as the uid of the main, so they pass unchanged.

On a system where the credentials cannot be read (anything but Linux, macOS and FreeBSD), a server that checks the uid refuses every call, and only `--allow-any-uid` serves.

## The two walls

The file mode and the group are the first wall: a process that cannot open the socket never reaches the server. The guard is the second: a process that can open it (a member of the group, or root) still has to be an allowed uid. A deployment gives a driver's socket to its owner by setting the group to one the owner is in, the mode to 0660, and `--allow-uid` to the owner's uid. The driver's own uid is then not an allowed caller unless it is listed.

## The emitter of the spool

`transport-spool` needs to know who emits (`<name>@<emitter>`). The thin main gives every message the one `--emitter` name, which it requires. With `--emitter-name UID=NAME` (repeatable) it names its callers from the peer: a message from the uid carries `NAME@EMITTER`, and one from another admitted uid carries `uid<N>@EMITTER`. The emitter is the peer's, never a field of the message; a call with no peer is refused as `caller`. The mapping from a uid to a name is the deployment's, which is why it is a flag and not a registry.

## The network listener (Go)

[Record 0027](decisions/0027-a-network-listener-with-tls-and-workload-identity.md) adds a second listener to the Go module, for a host whose callers run on other machines (a pod of its own on Kubernetes): `socket.ServeTLS(ctx, cfg, path, handler)` beside `socket.Serve`, and `socket.DialTLS(cfg)` beside `socket.Client`. The handler, the deny handlers, the default deadline, the correlation id and `OnRefused` are the ones of the UNIX socket; what changes is who the caller is.

- **TLS 1.3 only**, ALPN `h2` and `http/1.1` (Connect unary, Connect streaming and gRPC). The server certificate and key are PEM files (`TLSConfig.CertFile`, `KeyFile`), read at the start, again every 30 seconds and after a failed handshake; a new pair is taken only when the two match and the certificate is valid now, otherwise the old pair is kept and the failure logged. A rotation needs no restart and drops no connection.
- **The port.** `TLSConfig.Listen` is an address to bind, or `TLSConfig.Listener` a listener that the host already has: a port that systemd opened and handed over (`net.FileListener`), so that the program needs no right to open one, or a listener that the host wraps. The network listener has no bound on the connections it has accepted; a host that wants one wraps the listener, and does better to count for each source address and to close what is over the bound than to stop accepting, since one peer could then keep all others out.
- **Idle connections.** A connection with no request in flight for 2 minutes is closed (an HTTP/1.1 connection between two requests, an HTTP/2 connection with no open stream): a peer that completes the handshake and goes silent, or stays after a refusal, holds no connection longer. A client dials again at its next call. The read limit of a message is the one of the UNIX socket (4 MiB, `TLSConfig.ReadMaxBytes`).
- **Stop.** When the context of `Serve` or `ServeTLS` ends, no new call is taken and the running ones get `ShutdownGrace` (`Config.ShutdownGrace`, `TLSConfig.ShutdownGrace`): 5 seconds when 0, and a negative value is refused at the start. A call that still runs then has its connection closed. What runs the program must give it longer than that.
- **The authenticator.** For every request, after the handshake and before any byte of the body is read, `TLSConfig.Authenticator` (the interface `socket.Authenticator`) reads the headers and the TLS state and returns a `socket.Workload` or an error whose text is a fixed word (`missing`, `malformed`, `signature`, `expired`, ...). An error is answered `unauthenticated` with the reason **`token`**; the word `keys` (no key set to verify with) is answered `unavailable` with the reason **`keys`**, so that the client retries. A call that the authenticator is not asked about, because its connection had its last refused call, is `unavailable` with the reason **`not_examined`** ([what a client sees](#what-a-client-sees)).
- **The caller.** A verified caller is a `socket.Caller` of kind `CallerWorkload` (the workload and the remote address); on the UNIX socket a `Caller` is of kind `CallerUnix` around the `Peer`. `socket.CallerFromContext` reads it in a handler on both listeners. `Peer`, `PeerFromContext` and `AllowFunc` do not change, and `PeerFromContext` is false on the network listener, so a rule written for uids never reads a workload as uid 0. `Workload.String()` is `sa:<namespace>/<name>`, the name a host keys its rules by.
- **The host's rule.** `socket.AllowCaller(rule)` is asked with the `Caller` and the procedure, on both listeners; it admits with `""` or names the reason of a `permission_denied`. It is the only `Allow` that `ServeTLS` takes: `AllowSameUID` (the zero value), `AllowUIDs`, `AllowAnyUID` and `AllowFunc` decide by uid and are refused at the start.
- **The observer.** `Refused` gains `Caller` (on the network listener of kind `CallerWorkload` with the remote address, and with the workload only when the authenticator verified it, a refusal of the host's rule) and `Detail` (the authenticator's word). The guard logs each refusal with the remote address and the detail, never the token or a claim that did not verify; the client is told only the reason.
- **The client.** `socket.DialTLS(socket.DialConfig{Address, ServerName, CAFile, TokenFile, CertFile, KeyFile})` dials `Address` with TLS 1.3 and verifies the server's certificate against `CAFile` (read again every 30 seconds) and against **`ServerName`, a name separate from the dialled address**: a client that dials `seal.<ns>.svc:8443` while the certificate names `seal.<ns>.<zone>` sets `ServerName` to the latter, and a certificate valid only for the dialled host is then refused. Without `ServerName` the certificate must name the host of `Address`. There is no switch that skips the verification. The token file is read at each call (the kubelet replaces it atomically) and sent as `Authorization: Bearer`; a missing or empty file fails the call before anything is sent (`errors.Is(err, socket.ErrTokenFile)`). `CheckToken`, when set, is asked about the token before each request that would carry it; when it returns an error the call fails and nothing is sent, so that a caller can hold a token to the audience it expects ([record 0092](decisions/0092-a-program-opens-its-sealed-keys-once-at-its-start.md)). Only an `https` URL is sent.

### A list of callers (Go)

A host whose callers are a few Kubernetes service accounts does not write the rule: `socket.AllowServiceAccounts(accounts)` makes the `Allow`. Each entry is a namespace, the name of a service account and one or more **words of the host's own choice**; they mean nothing to the socket.

```go
allow, err := socket.AllowServiceAccounts([]socket.ServiceAccount{
	{Namespace: "billing", Name: "api", Words: []string{"writer"}},
	{Namespace: "billing", Name: "report", Words: []string{"reader"}},
})
```

- A caller that is not in the list is refused as `AllowCaller` refuses: `permission_denied`, reason `caller`. The handler of an admitted call reads `socket.WordsFromContext(ctx)`.
- **The list names no procedure.** A listed account reaches every procedure of the handler, and what a word may call is the handler's to decide.
- **Only the workload of a token is matched.** A process on a UNIX socket, a machine and a workload of a SPIFFE certificate are refused, also when their namespace and name read as a listed account. A SPIFFE ID cannot be listed.
- The error is for the start, before anything listens: an empty list; a namespace or a name that is no Kubernetes name, every wildcard among them; the account `default`; an account listed twice; an account with no word; an empty word; a word twice for one account. With an error the returned `Allow` admits nobody, and `ServeTLS` refuses it.
- Two accounts may have the same word: two accounts of one component, or the old and the new name of an account that is being renamed.

### Projected ServiceAccount tokens

`socket/satoken` (standard library only) verifies a projected Kubernetes ServiceAccount token in the process; `socket.TokenAuthenticator(v)` hands it to the listener. `satoken.New(ctx, satoken.Options{Issuer, Audience, JWKSURL, JWKSCAFile, JWKSBearerFile, Skew, MaxLifetime, KeepLastGood, Now, Logger})` checks, in order, and refuses with the word in brackets:

| What | Rule |
| --- | --- |
| Header of the request | `Authorization: Bearer <token>` (`missing` when absent), at most 16 KiB (`malformed`) |
| Shape | three parts of strict base64url (`malformed`) |
| JWS header | one strict JSON object; `alg` `RS256` or `ES256`; `kid` present; `typ` absent or `JWT`; no `crit`, `jku`, `jwk`, `x5u`, `x5c` (`malformed`) |
| Key | the key set has the `kid`, of the header's algorithm, an RSA key of 2048 bits or more (`kid`) |
| Signature | verifies (`signature`) |
| `iss` | the configured issuer, as an exact string (`issuer`) |
| `aud` | a string or an array that holds the configured audience, one per service (`audience`) |
| `exp`, `iat` | both present (`claims`); `now < exp + skew` (`expired`); `iat <= now + skew` (`not_yet_valid`); `exp - iat` at most the longest lifetime, 24 h by default (`lifetime`) |
| `nbf` | when present, `nbf <= now + skew` (`not_yet_valid`) |
| `sub`, `kubernetes.io` | `sub` is `system:serviceaccount:<namespace>:<name>` and agrees with `kubernetes.io`; the namespace, the ServiceAccount's name and uid, and the pod's name and uid are present: the token is bound to a pod (`claims`). The pod's liveness is not checked; the node is carried, not checked |
| `nonce`, `at_hash` | absent: a token that carries either is an ID token, not an access token (`claims`) |

The skew is 60 s by default and at most 5 min. **The key set** comes from the issuer's discovery document (`<issuer>/.well-known/openid-configuration`, whose `issuer` must be the configured one) or from `JWKSURL` (the API server's `/openid/v1/jwks` inside a cluster without egress, with the cluster's CA as `JWKSCAFile` and the pod's own token as `JWKSBearerFile`, sent only to the configured host). Each fetch is https only, 10 s, at most 256 KiB, follows no redirect (a redirect is a failed fetch), and dials no unspecified, multicast or link-local address (the cloud metadata address among them), nor 0.0.0.0/8, 240.0.0.0/4, NAT64, 6to4 or Teredo (a loopback or private address is allowed: the API server inside a cluster); a key set of more than 64 keys is refused. It is fetched at the start in the background; until it is in, every call is `unavailable` / `keys` and `TLSConfig.Ready()` (and `Verifier.Ready()`) is false, for the pod's readiness. It is refreshed every 15 minutes (or at the answer's `max-age` between 5 minutes and 24 hours), and a failed fetch is tried again after 30 seconds; while the set that is held is older than twice its refresh time, the requests make the next try after 1 second, doubled after each one up to 30 seconds. While the issuer was down the pause grows to 30 seconds, so a key that was taken away can still be accepted for up to 30 seconds after the issuer answers again. An unknown `kid` makes one fetch, shared by every request that waits, at most once per 30 seconds; a `kid` still unknown after it is refused. A failed refresh keeps the last good set for 24 hours (`KeepLastGood`), then every call is `unavailable` / `keys`. Revocation is the token's lifetime and the key set: a rotated signing key leaves at the next refresh.

### SPIFFE workload certificates

**A machine** has a certificate of the same trust domain with one URI name, `spiffe://<trust-domain>/host/<name>` ([record 0089](decisions/0089-a-log-of-files-that-never-change-is-copied-in-order.md)). A verifier reads it only when its host says so: `spiffe.Options.Forms` is `spiffe.FormHost`, `spiffe.FormKubernetes` or both, and the zero value is the Kubernetes form alone, so nothing changes for a host that says nothing. With the machine form alone, `Cluster` stays empty. `<name>` is 1 to 63 letters, digits and `-`: one path segment, with no dot and so no `.` or `..`, that can name a directory as it is. The trust domain is checked as for a workload (`issuer`), the whole path is checked (`malformed`, also for a form the host did not accept), and the other checks are those below. The `Workload` of a machine has `Host` and the issuer, no cluster, namespace or ServiceAccount, and its name is `host:<name>`. `socket.TLSFlags` has no flag for it: a host that takes machines makes the verifier itself, as the [receiver](../blob/receiver/README.md) does. The Rust half has no SPIFFE authenticator at all.

The second authenticator of the hook (record 0027): `socket/spiffe` (standard library only, no fetch) verifies the workload certificate a client presents in the handshake, as csi-driver-spiffe issues it, and `socket.SPIFFEAuthenticator(v)` hands it to the listener, which then asks the client for a certificate (it does not require one at the handshake, so that a call without one is refused in the shape of the protocol and told to the observer). `spiffe.New(ctx, spiffe.Options{TrustDomain, Cluster, BundleFile, Now, Logger})` reads the trust bundle file (PEM) at the start and again every 30 seconds. A certificate is accepted when it is valid now (`expired`), chains to the bundle for client authentication with the other certificates the client sent as intermediates (`signature`), and, read only then, is not a CA and has exactly one URI name of the canonical workload name form `spiffe://<trust-domain>/k8s/<cluster>/ns/<namespace>/sa/<sa>` (`malformed`; record 0047: seven path elements, `k8s`, `ns` and `sa` at fixed places, and only that form: the form with no cluster, `spiffe://<trust-domain>/ns/<namespace>/sa/<sa>`, is `malformed`) of the configured trust domain and the configured cluster (`issuer`: another trust domain, or another cluster of this one). `Options.Cluster` is required, and an empty or malformed one is an error at `New`, not a pass; a host that serves several clusters makes one verifier for each. No certificate is `missing`. Every refusal is `unauthenticated` / `token`, as for a token. The `Workload` has the cluster, the namespace, the ServiceAccount and the issuer `spiffe://<trust-domain>`, and its name is the same `sa:<namespace>/<name>`, with no cluster in it: a host's rule does not change when it moves from tokens to certificates, and the name is not ambiguous because a verifier admits one cluster. A rule that must name the cluster reads `Workload.Cluster` (empty for a token). The issuer of the workload certificates is configured to write the canonical name; a certificate with the old form is refused. The client presents its certificate with `DialConfig.CertFile` and `KeyFile` (read again every 30 seconds, at the next connection), with or without a token file.

**The flags** of a host: `socket.TLSFlags` registers `--listen`, `--tls-cert`, `--tls-key`, `--token-issuer`, `--token-audience`, `--token-jwks-url`, `--token-jwks-ca`, `--token-jwks-bearer-file` and `--token-max-lifetime` on a `flag.FlagSet`, and `TLSFlags.Config(ctx)` makes the `TLSConfig` with the verifier. `--spiffe-trust-domain`, `--spiffe-cluster` and `--spiffe-bundle`, given together and with no `--token-*` flag, select the SPIFFE authenticator instead: the configuration selects tokens or certificates, one of them; the host sets `Allow` with `AllowCaller` and names its callers itself (`--caller sa:<ns>/<name>=ROLE`, for example). No environment variable is read.

**The test support**, `socket/sockettest`: `NewIssuer` is a fake issuer on `httptest` (discovery, key set, an RSA and a P-256 key, failing on demand, a required bearer, a `max-age`, a count of fetches) with a minter whose every header field and claim is settable (`Issuer.Claims`, `Issuer.Mint`); `NewCA` is a CA that writes CA files and certificate pairs, `CA.Intermediate` a CA it signs, and `Leaf.IsCA` a leaf that is a CA. A consumer tests its host over the network with no cluster.

The order of the checks of one request:

```text
TLS handshake (TLS 1.3, the server certificate)
 -> the authenticator                       -> unauthenticated, reason "token" (unavailable, reason "keys")
 -> the host's rule on the Caller           -> permission_denied, the rule's reason
 -> the Caller in the context; default deadline; correlation id; the handler
```

## The network listener (Rust)

The Rust half of record 0027, for a Rust host such as sluis's Kubernetes runtime: the same listener, the same token verifier and the same client, with the same refusals, reasons and words as the Go half above.

- **The listener.** `atoom_socket::serve_tls(TlsConfig::new(listen, cert_file, key_file).with_authenticator(a).with_allow(Allow::check_caller(rule)), router, shutdown)` serves a ConnectRPC `Router` on TCP with TLS 1.3 only (rustls with aws-lc-rs), ALPN `h2` and `http/1.1`. The certificate and key are read at the start, every 30 seconds and after a failed handshake (at most once a second); a pair is taken only when the key matches the certificate and the certificate is valid now. The handshake has 10 seconds; on `shutdown` the calls in flight drain for at most five seconds, as on the UNIX socket. A connection with no request in flight for 2 minutes is closed, as in Go: it is asked to close, a call that arrives while the close is announced runs to its end, and the connection is dropped once it has had no call in flight for five seconds. A connection that sends neither the HTTP/2 preface nor a request within 10 seconds of its handshake is dropped, as Go drops it. A message is read up to 4 MiB (`TlsConfig::with_read_max_bytes`).
- **The authenticator.** The trait `atoom_socket::Authenticator` has `authenticate(&headers, &TlsState)`, run on the request head before any byte of the body is read (the UNIX guard is checked at the same place); it returns a `Workload` or a fixed word. `keys` is `unavailable` / `keys` (`REASON_KEYS`), any other word `unauthenticated` / `token` (`REASON_TOKEN`); a call that it is not asked about, because its connection had its last refused call, is `unavailable` / `not_examined` (`REASON_NOT_EXAMINED`). `TlsState` carries the TLS version, the ALPN protocol and the client's certificates, for a later authenticator of workload certificates. `TlsConfig::ready()` is false while the authenticator has no key set.
- **The caller.** `atoom_socket::caller(ctx.extensions())` is a `Caller`: `Caller::Unix(Peer)` on the UNIX socket, `Caller::Workload(Workload)` on the network listener, whose `Display` is `sa:<namespace>/<name>`; `remote(ctx.extensions())` is the client's address. `peer(...)` is `None` on the network listener. `Allow::check_caller(rule)` (`Allow::CheckCaller`) is the host's rule on both listeners and the only `Allow` that `serve_tls` takes; the uid kinds are refused at the start. `Refused` gains `caller`, `remote` and `detail` (the authenticator's word); the guard logs and tells the observer, never the token.
- **The verifier.** `atoom_socket::satoken::Verifier::new(Options::new(issuer, audience))` (with `jwks_url`, `jwks_ca_file`, `jwks_bearer_file`, `skew`, `max_lifetime`, `keep_last_good`) checks the table of [projected ServiceAccount tokens](#projected-serviceaccount-tokens) in the same order with the same words, fetches and refreshes the key set by the same rules (discovery or a key-set URL, https only, 10 s, 256 KiB, no redirect, the same refused addresses, at most 64 keys, `max-age` between 5 minutes and 24 hours, one shared fetch per 30 seconds for an unknown `kid`, the last good set kept for 24 hours, the pauses of 1 to 30 seconds while the set is older than twice its refresh time), and `TokenAuthenticator::new(v)` is its `Authenticator`. The signatures are checked with aws-lc-rs; the JSON reader is strict (a duplicate member is refused).
- **The client.** `atoom_socket::dial_tls(DialConfig::new(address, ca_file, token_file).with_server_name(name))` is a `Client` like the one of `dial`: TLS 1.3 and HTTP/2, the server's certificate verified against the CA file (read again at each connection) and against the server name, separate from the dialled address; the token file is read at each call and sent as `Authorization: Bearer`, and a missing or empty file fails the call with `unavailable` before anything is sent.
- **The flags.** With the feature `cli`, `atoom_socket::cli::TlsArgs` is `--listen`, `--tls-cert`, `--tls-key`, `--token-issuer`, `--token-audience`, `--token-jwks-url`, `--token-jwks-ca`, `--token-jwks-bearer-file` and `--token-max-lifetime`, and `TlsArgs::config()` makes the `TlsConfig` with the verifier.
- **The test support.** With the feature `testing`, `atoom_socket::testing::issuer::Issuer` is the fake issuer (discovery, key set, an RSA and a P-256 key, failing on demand, a required bearer, a `max-age`, a count of fetches, a number of failing or delayed requests, a minter of any header and claim, and a redirect under `/redirect`) and `testing::pki::Ca` a TEST ONLY CA that writes CA files and certificate pairs.

Not in Rust yet: the SPIFFE authenticator and a client certificate in `DialConfig`; the client speaks HTTP/2 only.

## What the guard is not

- **Not an identity.** A uid says which process owner called, not which program or which person. Two programs of one uid are one caller.
- **The UNIX socket is not authentication between hosts.** It is for one machine. Between machines a host serves the network listener ([Go](#the-network-listener-go), [Rust](#the-network-listener-rust)), which is: it verifies a workload's identity before the message is decoded.
- **Not a naming scheme or a call graph.** What a uid is called, and which names may call which service, is the host's (sluis's registry and call graph); the guard decides whether a uid is in the set it was given, or asks the rule the host gave it ([above](#a-hosts-own-rule-and-the-observer-of-refusals)).
- **Not on the admin socket of the card driver.** `yubikeypiv` has a second socket, the admin socket that takes the PIN, with its own rule (`--admin-uid`, default root, mode 0600, Linux only). It is unchanged.

## Using the guard in a host of your own

The libraries do not depend on the guard: a driver's `router()` (Rust) or `Handler()` (Go) is the same value either way. A host that serves it picks the guard up from the socket library:

- Rust: `atoom_socket::serve(cfg, router, shutdown)`, with `ServerConfig { socket, mode, socket_gid, allow, default_deadline, on_refused, .. }` (built with `ServerConfig::new(path)` and the `with_*` methods: `with_allow`, `with_on_refused`, `with_interceptor`); `ServerConfig::new(path)` is mode 0600, no group of its own, `Allow::SameUid`, no observer and no interceptor of the host. `Allow` is `SameUid`, `Uids(Vec<u32>)`, `Any`, `Check` (the host's rule, made by `Allow::check`) or `CheckCaller` (the host's rule on the `Caller`, made by `Allow::check_caller`, the only kind `serve_tls` takes). With the feature `cli`, `atoom_socket::cli::GuardArgs` is the four flags for a `clap` command (flatten it into a derive parser, or `augment_args` a builder command) and `GuardArgs::config(socket)` makes the `ServerConfig`.
- Go: `socket.Serve(ctx, cfg, path, handler)`, with `socket.Config{Socket, Mode, GID, Allow, OnRefused, DefaultDeadline}` and `socket.AllowSameUID()`, `socket.AllowUIDs(...)`, `socket.AllowAnyUID()`, `socket.AllowFunc(rule)`. A host with several services mounts them on its own `http.ServeMux` and serves the mux at `/`. Its signature fits the `Host.Serve` of the key and store drivers. `socket.Flags` registers the four flags on a `flag.FlagSet`.

## How it is tested

The guard is tested where it is written (`socket/src/tests.rs`, `socket/socket_test.go`, the host's rule and the observer in `socket/rule_test.go`, the network listener in `socket/tls_test.go`) over a real socket: the process is its own caller, so "a caller of another uid" is a server told that only another uid may call (the technique of sluis's kit), and the refusal is read back as `permission_denied` with the reason `caller` and the handler is shown not to have run. The group is set to the process's own group, and a group the process is not in is refused and leaves nothing behind (not run as root, which may chown to any group). Each main has a test of its own that proves it wires the flags: the binary (Rust) or `run` (Go) is started with `--allow-uid`, `--socket-gid` and `--socket-mode`, a call is refused or admitted, and a bad flag is a usage error. A real second uid needs root and is not tested. A refused call is shown answered before its body is read (Rust: a request that announces a 4 MiB gzip body and sends 1 KiB of it is answered within 5 seconds, on the UNIX socket and the network listener), and the read limit is shown in every shape, plain and gzip, on both listeners in both languages: 3 MiB is served, 5 MiB is `resource_exhausted`, and a raised limit serves 5 MiB and refuses 9 MiB (`socket/limit_test.go`, `the_*_reads_at_most_4_mib_*` in Rust); Go also holds a gzip Connect GET to the limit and refuses a negative limit at the start. An idle connection is shown closed on the network listener (`socket/idle_test.go`, `an_idle_connection_is_closed`): a silent HTTP/2 connection after its preface, and an HTTP/1.1 connection after a refused request, with the idle limit lowered for the test; in Rust, a call opened on a connection as its idle close is announced runs past the grace period to its answer (`a_call_begun_as_an_idle_connection_closes_runs_to_its_end`, raw HTTP/2 frames), and a connection that sends nothing after its handshake is closed at the preface time. Go's limiter is also tested on its own (`socket/limit_internal_test.go`): a length prefix with no message allocates nothing near the announced size and is an unexpected end, an empty envelope flagged compressed is an empty message and the stream goes on, and an inflated body loses its length header; and over the socket, a gzip body that does not inflate (not gzip, a bad checksum, cut short) is `invalid_argument`, an encoding name connect-go does not know is `unimplemented`, and a gzip Connect GET whose message does not decode is `invalid_argument`.

The network listener is tested over a real TCP listener on the loopback with TLS, with a fake authenticator (`socket/tls_test.go`) and with the token verifier against the fake issuer (`socket/tls_token_test.go`: every row of the token table is refused `unauthenticated` / `token` in the three shapes with its detail and the handler not run, and the listener answers `unavailable` / `keys` before the first key set). With the SPIFFE authenticator (`socket/tls_spiffe_test.go`): a workload certificate reaches the handler as its `Workload`, a client without one, with one of another CA, of another trust domain, of another cluster, of the form with no cluster or with another kind of ID is refused in the three shapes, the host's rule decides on it, a rotated client certificate is presented at the next connection, and the flags select one authenticator; `socket/spiffe` has each rule (a leaf that is a CA; a leaf of an intermediate CA accepted with its intermediate and refused without it, or with a self-signed CA offered as the intermediate; a URI with a userinfo, a fragment, or no authority) and the bundle's reload. `socket/satoken` has the table row by row, the key set's rules (an unknown kid fetched once and then found, a flood of made-up kids making one fetch per 30 seconds, a failed refresh keeping the last set and then answering `keys`, the key-set URL with a CA and a bearer file, a discovery document of another issuer refused) in its own tests. With the fake authenticator: a verified caller reaches the handler with its `Caller` and no peer; an unverified one is `unauthenticated` / `token`, and an authenticator without keys `unavailable` / `keys`, in the Connect unary, Connect stream and gRPC shapes, with the handler shown not to have run and the observer told the detail; the host's rule refuses with its reason; the uid kinds of `Allow` are refused at the start; a rotated server certificate is served without a restart (and a pair that does not match, or is not valid yet, is not taken); a rotated token file is sent at the next call; the client refuses a server whose certificate its CA did not sign, whose name is not the configured server name, or that is valid only for the dialled host when a server name is set. One port kit runs through the network listener: the seal block's kit, against the block served by `ServeTLS` behind the token verifier and a fake issuer, called by a client of `DialTLS` that dials the loopback with a server name the certificate carries (`blocks/seal/network_test.go`). `socket/sockettest` is the test support: a TEST ONLY CA that writes CA files and certificate pairs.

The Rust half has the same cases where the languages allow (`socket/src/net_tests.rs` over a real TCP listener on the loopback: the fake authenticator and the token verifier in the Connect unary, Connect stream and gRPC shapes, the host's rule, the uid kinds refused at the start, a rotated server certificate and a pair that does not match or is not valid yet, a rotated token file, an empty token file, and the client's refusals of another CA, another name and a certificate valid only for the dialled host), and `socket/src/satoken/tests.rs` has the token table and the key set's rules against the fake issuer of `atoom_socket::testing`, with the rules the Go verifier has from `socket/jwks`: a token with `nonce` or `at_hash` refused as `claims`, an RSA key with a missing, empty or zero modulus dropped from the set, a set of more than 64 keys refused, a redirect not followed, and a key endpoint on a refused address not dialled.
