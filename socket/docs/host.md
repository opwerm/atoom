# What a host adds

`atoom-socket` is a small host: it serves a router on a socket, behind the [socket guard](../../docs/socket-guard.md): the peer's uid, read from the kernel once per connection, must be in the allowed set, and the group and the mode of the socket are set. A consumer that runs a driver library under its own rules adds, around the same `Router`:

- **Names and a call graph.** The guard decides by uid and knows no names. A consumer that says which uid is which actor, and which actor may call which service (sluis: the registry and the call graph), hands that rule to the guard as `Allow::check` (Go `socket.AllowFunc`): the guard asks it for every call before the message is decoded and refuses with the reason the rule names. A handler that needs the caller's name gets it from the host: a Rust interceptor (`ServerConfig::with_interceptor`) or a Go middleware around the served handler, both behind the guard, maps the `Peer` with the same registry and puts the name in the extensions or the context. The registry and the call graph differ from one consumer to another, so they are not here; the hook that runs them is ([socket guard](../../docs/socket-guard.md#a-hosts-own-rule-and-the-observer-of-refusals)).
- **The audit of refusals.** `ServerConfig::on_refused` (Go `Config.OnRefused`) tells the host of every refused call; how it is recorded, and at what rate, is the host's.
- **A restart back-off.** A program run by systemd that should not restart at the same pace for ever uses [the restart back-off](restart.md).
- **The deadline of a call that carries none.** `ServerConfig::default_deadline` sets it (30 seconds). The deadline of a call that carries one, and its correlation id, are not a host's: the server reads them, and the clients of `atoom_socket::dial` hand them down to the calls a handler makes ([the call context](../../docs/call-context.md)). A host with a server of its own (sluis, until it takes atoom's) sets them around its handlers with `call::scope`.
- **A socket owner.** `ServerConfig::mode` and `socket_gid` set the file mode and the group; the owner of the socket is the uid the process runs as.
- **Its own command line, version stamp and shutdown.**

- **In process, the same list is shorter and the host's rule is an interceptor.** A host that links a driver in its own process ([in process](in-process.md)) has no socket and no peer: it adds its rule of who may call to `in_process_with` as an interceptor, and gives the deadline of a call that carries none with `InProcessConfig::with_default_deadline`.

## Unknown names in a request

`serve`, `serve_tls` and `in_process` refuse a request that holds a field or an enum value the contract does not have: `invalid_argument`, reason `unknown_name` (record 0104). The handler does not run, and the caller learns where the name stands, in `field_path`, and no value. It holds at any depth, in JSON and binary, and for every message of a stream. Map keys are data, both spellings of a field are known (`time_ms`, `timeMs`), and clients go on ignoring what they do not know in an answer.

- **The switch.** `ServerConfig::with_unknown_names(UnknownNames::accept())` turns it off; `TlsConfig` and `InProcessConfig` have the same setting. `atoom.key.v1alpha1` and `atoom.seal.v1alpha1` are lenient until the host asks for `UnknownNames::refuse_in_every_contract()`.
- **A `ConnectRpcService` of your own** adds it, as it adds `NoEcho`: `.with_interceptor(UnknownNames::default())`, after what decides who may call, and before your other layers.
- **The order.** In `serve` and `serve_tls` the socket guard comes first, then this rule, then your interceptors, so they decide nothing from a refused request. In process there is no guard, and your rule of who may call is an interceptor: your who-may-call layer does not see a call that is refused for an unknown name: contracts are public, so learning that a name is unknown gives nothing away.
- **The place.** `field_path` is the field names of the contract joined by `.`, with the index of a list element, `*` for the key of a map, and the number of a field that is unknown in binary: `rows.0.columns.*.7`. It is at most 256 bytes. In JSON it ends in the unknown name only when that is made of letters, digits and `_` and is at most 64 long.
- **A `google.protobuf.Any`** is not opened, in JSON or in binary. No contract of atoom has one; a host whose contract has one checks what it unpacks.
- **A contract of your own** is checked when you give its descriptor set: `UnknownNames::default().with_contracts(&set)?`, where `set` is what `protoc --include_imports --descriptor_set_out` writes. Without it, its calls are not checked.
- **Update the server before the caller.** A server refuses a field that is newer than its contract.
- **A request stream.** The first message of a call that the caller sends before it hears is checked before the handler starts. A later message reaches the handler as an error of its stream: the handler must not commit what it got so far. The call ends with the refusal even if the handler drops that error.

The driver library does not change: its `router()` is the same value either way. That is the host seam: what a consumer adds around a driver is listed in [provenance](../../docs/provenance.md).
