# key/service

The key-service key driver of atoom: the root layer of the [key port](../README.md) over a service that offers the seal contract, `atoom.seal.v1alpha1`, which the [`seal` block](../../blocks/seal/README.md) serves. A host keeps its root in that service instead of in a key store of its own: `Encrypt` is `Seal`, `Decrypt` is `Open`, and the five fields of the encryption context are the address. The data key that seals lives in the service and never comes here.

| | |
| --- | --- |
| Go module | `atoom.id/key/service` (requires the port, the common types, [socket](../../socket/README.md) and, of the seal block, the generated client alone) |
| Library | package `service`: `New(Options)` returns a `Service`; `Service.Check(ctx)` holds every root to the key service; `Service.Handler()` is the Connect handler to mount; `Run(ctx, opts, host)` does all three on a server the host provides |
| Program | `atoom-key-service`: `service serve`, `service check` (checks and serves nothing), `service proof` |
| Who may call | `--allow-uid`, `--allow-any-uid`, `--socket-gid`, `--socket-mode` (without them only the uid of the process): the [socket guard](../../docs/socket-guard.md) |
| Binding by name | `service.Entry()`, the name `key-service`, in process ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)) |
| Why it is shaped so | [record 0083](../../docs/decisions/0083-the-root-of-an-installation-without-a-cloud-key-service.md) |

**The key service must never need this root.** Neither the service nor anything it needs in order to start and serve (its store, its key driver, the sign-in it accepts) may keep a secret under a root that this driver holds. Otherwise neither side can start.

## What it serves

`Capabilities` says `store: key-service`, `attests: false` and the algorithm `ROOT`. There is no signing key and no wrapping key here: a declaration of another algorithm stops the start, and `Sign`, `Ecdh` and `PublicKey` are refused. A host that needs both sends those purposes to another driver (`atoom.id/key/route`).

| Port | At the key service |
| --- | --- |
| `Encrypt` | `Seal` |
| `Decrypt` | `Open`; opens that wait for a free call go together, up to `--max-batch` in one |
| `GenerateDataKey` | the driver makes the key, then `Seal` |
| `GenerateDataKeyPairWithoutPlaintext` | the driver makes the pair, then `Seal` of the private key (PKCS#8 DER) |
| `Ensure` | `Capabilities`: the service declares the root's seal purpose |

An operation that the host did not declare for a purpose is refused before any call.

## Purposes, scopes and addresses

Each root has a **seal purpose** and a **scope** of the service: the purpose is `--seal-purpose`, the scope is `--scope-prefix` and the root's name, and `--target ROOT=PURPOSE/SCOPE` gives a root its own. No two roots share both. The `key_id` of a root is `<seal purpose>/<scope>`.

The **address** of a blob is six parts: `atoom.key.root.v1`, `domain`, `installation`, `scope`, `purpose`, `generation` (in decimal). The service binds every part with its length, so two contexts never have the same address. The form is part of every stored blob and does not change ([record 0079](../../docs/decisions/0079-the-key-and-seal-contracts-do-not-break.md)). A **blob** is the service's envelope; a plaintext is 1 to 4096 octets.

The check at the start uses the address `atoom.key.root.check.v1`, `<root>`, at the root's purpose and scope. A rule of the service that limits addresses has to allow it.

## Rights

Give each process what its declaration asks for, per seal purpose and scope, and no more.

| Process | Declares | Right at the service |
| --- | --- | --- |
| A minter of key pairs | `encrypt` | `seal` only, for the root of the pairs |
| A server that opens them | `decrypt` | `open` only, for that root |
| A server that makes and opens data keys, the [`seal` block with data keys under the root](../../blocks/seal/docs/seal-block.md#data-keys-under-the-root) among them | `data_key`, `decrypt` | `seal` and `open`, for the root of the data keys |

`data_key` lets the driver make data keys under the root and nothing else: no `Encrypt` and no pair. `encrypt` covers it. The service knows one right for both, `seal`, so what keeps such a process away from the root of the pairs at the service is that the two roots have their own seal purpose and scope.

## The check at the start

`serve` and the entry check before they serve, with the rights of the declaration and no other:

- the service declares each root's seal purpose;
- a root that may seal (`encrypt` or `data_key`) seals a value, and opens it again when it decrypts too;
- a root that only decrypts opens the blob of `--proof ROOT=FILE`, which `service proof --root ROOT --out FILE` made in a process that may seal. Without a proof it asks to open what is not an envelope: that shows the right and not the data key, and the service logs one refusal at each start.

A service that is away, locked or busy ends the start with exit status 75 (`ErrUnavailable` in the library): start it again. A wrong setting or a missing right ends it with 1.

The error of a call of the check names the call that failed (`capabilities`, `seal` or `open`) and how the driver signed in, and for `seal` and `open` also the root and its seal purpose and scope at the service, so that an operator sees which right is missing:

```
service: the root "root-docs": seal with the seal purpose "keys" and the scope "root-docs", signed in with the token of the token file: the call failed: refused (permission_denied, rule)
```

The sign-in is named by its setting: the driver reads no name out of a token or a certificate. The client certificate is named only when an address has TLS, since it goes to no other.

## Addresses

`--address` is repeatable: the addresses of one service. They are `host:port` or `https://host:port` with TLS; without TLS only `http://IP:port` of a loopback address or `unix:/path`. The next address is asked when one gives no connection, no answer in the time of a try, or an answer that is not the service's (`canceled`, a reset stream, a 404 or 5xx of a proxy), or says it is locked or not ready. **A refusal is final**: a missing right or a value that does not open is asked of no other address.

One try takes at most `--try-timeout` (5s). When the caller has a deadline, the try of the last address may take all the time left, and the try of every other one three quarters of it. With a deadline of 2 s and three addresses, the address in use gets 1.5 s; if it uses all of it the second gets 375 ms and the third the 125 ms left.

The driver stays with the address that answered last. It leaves an address when a try waited half a second for it (the whole try, when `--try-timeout` is shorter) and then ran out of time or lost its connection: the next call starts at the next one, also when this caller had no time left to get an answer. A try that a caller's deadline ended sooner says nothing, and the address in use stays.

A 502, 503 or 504 of what stands between the driver and the service is that address saying that it cannot serve: the next one is asked, and the driver stays with whichever then answers. When none does, the refusal is `unavailable`, `store`, and the address in use stays. It is not silence, however long it took.

A connection over HTTP/2 on which nothing is received for half a second is asked with a ping. It is closed when no answer comes: with TLS within half a second more, without TLS (loopback and a UNIX socket) within `--try-timeout`, so there a connection that died without a word is used for that long, and one try waits its full time on it. A call whose connection is lost, by that or in another way, is sent **once more** to the same address on a new connection, within the same try, after any time that the service has named meanwhile; after that it takes the next address. So the service may get one call twice: a second `Seal` gives another envelope that is as good, and `Open` and `Capabilities` change nothing. It counts both against its limits and writes both in its journal.

An HTTP/1.1 connection with TLS is not asked; it is closed when a try on it is given up. A TLS dial, the connect and the handshake, takes at most 10 s, whatever `--try-timeout` is, and goes on when the call that began it has ended. A connection with no call on it is closed after 30 s, and its pings stop.

The driver follows no redirect and reads no proxy setting.

**Limits of the way to the service.**

- What stands between the driver and the service must answer HTTP/2 pings, or speak HTTP/1.1 only. A balancer that works on connections is fine. AWS's Application Load Balancer says in its documentation that it does not support PING frames, so it is not supported here (read, not tried).
- With several addresses, a service that needs more than three quarters of the time a caller has for a call fails that call at every address but the last.

## Sign-in

No token is given in a flag or in the environment. TLS needs `--ca-file`, and `--token-file` (read for every call), `--cert-file` with `--key-file`, or both. A changed CA file or client certificate is taken up without a restart, at a new connection, at most 30 seconds after the change.

A token can end between two reads of its file. So when the service answers `unauthenticated`, the file is read again, and the call is sent once more, one time only, when it holds another token. The same token is not sent twice for this. Calls that were refused at one moment share one read.

## Calls

```sh
service serve --socket /run/atoom/key.sock --address keys.example:8443 --address keys2.example:8443 \
  --ca-file /etc/atoom/keys-ca.pem --token-file /var/run/secrets/tokens/keys \
  --seal-purpose keys --scope-prefix app. --purposes /etc/atoom/purposes.json
```

The other settings are `--server-name`, `--max-calls`, `--max-batch` and `--try-timeout`. The settings of the entry have the same names in camel case.

**Kind to the service.** At most `--max-calls` calls are out at once (8). The defaults fit a service that allows each caller 60 calls a minute and 10 at once; the driver counts what it sends ([below](#counting-the-calls)) and does not hold itself to a number a minute.

- **Gathered opens.** Opens that wait for a free call go together: at most `--max-batch` in one (16; up to 64) and at most 64 KiB of request. `Open` is all or none and its refusal does not name an item, so a gathered call whose answer may be about one item is sent again in halves, from the address that gave that answer. One bad item in a call of 16 costs up to 8 calls more, in a call of 64 up to 12. An answer about the service or the whole call is not asked in halves: locked (which includes `unavailable` with the reason `key` or `keys`), too many, no sign-in, no connection, no answer in time, and `unavailable` without a reason or with `starting`, `policy` or `record`. An answer that may be about one data key (the reason `store`, `unavailable` with `wrap`, `stale`, `denied`, `root` or `recipients`, `failed_precondition` with `blob` or `root`) sends the call again in one part for each key (purpose, scope and generation), not in halves, so the items under a key that the service holds still open. When the whole store or root of the service is away, that costs one call more for each key of the gathered call, at each address the driver asks. A request that the server gives up with an internal error (a reset stream), or says is over its read limit, is one that may be about one item and is halved. At most 1024 opens wait, of all callers together; one more gets `busy`.
- **Too many.** An answer of "too many" (HTTP 429 or `resource_exhausted`; not the one that says a request is over the server's read limit, which has the words `larger than configured max` or `http.MaxBytesReader limit` and no `Retry-After`) is waited for: as long as it names in `Retry-After` (seconds or a date), or else from half a second and doubling, with a random part of up to a quarter on top. A named time of more than a minute ends the call, and so does the sixth answer. The time holds for every caller of that address, and nobody keeps one of the calls while waiting. A new caller whose deadline lies before that time gets `busy` at once, with the time in `Retry-After`; when the service named the time, so does a caller that already waits for it, in the queue or in a gathered call; without a named time such a caller waits until its own deadline. A caller without a deadline can wait as long as the service holds callers back.

## Counting the calls

**In the log**, also of the program, which has no metrics. What is counted is tries: each time the driver sets out to send a request, every further try of a call included, also a try where nothing reached the service (no connection, a token file that cannot be read). The counts are written at the level info, one line for each operation that had any:

```
msg="calls to the key service in one minute" operation=open tries=42 ok=40 too_many=2 failed=0 again=2 since=…
```

`tries` is `ok`, `too_many` (HTTP 429, which is also what `resource_exhausted` arrives as) and `failed` (any other answer, or none) together; add the `tries` of the operations (`seal`, `open`, `capabilities`) to hold them to the service's limit: it is at least what the service counted of this process, and more by the tries that did not reach it. `again` is the part of `tries` made by a call that had tried before: after a wait, a lost connection or a renewed token, or at the next address. The halves of a gathered open that was refused are in `tries` and not in `again`. The counts are of this process alone, over every address. A line holds the tries that ended within a minute of `since`; it is written by the first request after that minute, or when the driver is closed, so the newest minute of a quiet driver is not written yet. When the service says "too many", a warning says so, with the address's number and the wait, once for each wait.

**In the metrics** of a host that links the library and connects an observer ([`atoom.id/common/observe`](../../common/README.md), as [`atoom.id/otel`](../../otel/README.md#the-calls-of-the-ports) does with `Options.Ports`): each try is a client call of `atoom.seal.v1alpha1.SealService` (`Seal`, `Open`, `Capabilities`), in `atoom.rpc.duration.count` by `rpc.method`, `atoom.side="client"` and `atoom.outcome`, and a failed one in `atoom.rpc.errors` by `error.type`. Tries sent again are not apart there. A "too many" of the service is `error.type` `busy` or `resource_exhausted`; a bare HTTP 429 of a proxy or a limiter before it is `unavailable`, and only the log tells it.

## Refusals

| What happened | Code | Reason |
| --- | --- | --- |
| the value does not open (another context, a changed blob) | `invalid_argument` | `blob` |
| the service says it is locked or has no keys | `failed_precondition` | `locked` |
| no address was reached or ready | `unavailable` | `store` |
| no address answered in the time of a try | `unavailable` | `slow` |
| the caller's own deadline ran out | `deadline_exceeded` | `slow` |
| too many calls, and no time to wait | `resource_exhausted` | `busy` |
| the service refuses the caller or the right | `permission_denied` | `denied` |
| the service refuses the purpose, the scope, the call or its size | `failed_precondition` | `store` |
| the token file cannot be read | `unavailable` | `store` |
| an answer that is not one of the contract | `internal` | `store` |

The log line of a failure has the method, the reason, a word for the cause (`locked`, `unreachable`, `timeout`, `tls`, `not_ready`, `busy`, `refused`, `answer`, `token_file`, `too_large`) and the service's code and, when it gave one, reason word. It names the caller when the host does (`Options.Caller`; the program writes the uid at the other end of its socket, as `uid 1000`), and has no `caller` otherwise. With several addresses the one `cause` and reason are those of one answer: a refusal, which is final; else "locked" before any other, and any other before `tls`; among equals, that of the address asked first, so a timeout followed by an address that is not reached gives `slow`. A service that itself answers `deadline_exceeded` gives `slow` too. An address is named by its number in the list, from 0. No refusal holds a token, a value, an address or a path, and no line of the driver does. Package [socket](../../socket/README.md), which holds the TLS connections, writes the path of a CA file or a client certificate that it cannot read again to `slog.Default()`.

## When the service is away

Nothing is kept: no key, no answer. While no address serves, every call is refused as above and a process that is starting does not start. What a host already holds in memory stays with the host. When the service is back, calls work again without a restart.

## The process

Every root passes key material through this process, so the program hardens itself before the first request ([record 0055](../../docs/decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)) and does not start when it cannot. A host that links the library hardens its own `main`.

What the driver sees in memory: every plaintext that is sealed or opened, every data key it makes, the private key of every pair it makes, and its token. It clears the data key of a failed call and the DER of a private key once it is sealed. The buffers of the HTTP and Protobuf libraries hold copies that it cannot clear; the hardening keeps them out of swap and core dumps.

On AWS Lambda a process cannot keep memory from its own user, so it starts there only with `--allow-memory-read-by-same-user` ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)).

## Installation shapes

The program runs in every [shape](../../docs/installation-shapes.md), on Lambda with the setting above: it keeps nothing on disk and needs no cloud, only a key service that it can reach and that is unlocked when it starts. It is not part of the shapes test's measured program.

## Tests

`go test ./...` runs the key kit and the driver's own cases against a stand-in of the service with faults: an address down, slow, locked, refusing or busy, a changed certificate and a broken answer. [`tools/interop`](../../tools/interop) runs the kit and the rights of a minter and a server against a real `seal` block over TLS. [conformance.sh](conformance.sh) runs the kit through the program's socket (h2c and HTTP/1.1) with [`tools/interop/sealservice`](../../tools/interop/sealservice) behind it, a `seal` block over `key/software` and `store/memory`, asked over TLS and over its UNIX socket.
