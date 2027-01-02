# 0104. A request with an unknown name is refused

Status: accepted, 2027-01-02 (the owner's decision). Built in Go and in Rust.

## Context

A server that does not know a field of a request drops it and answers the rest. A misspelled or newer condition is then not applied: a read answers with more rows, a write is made without the condition, and the caller learns nothing. The same holds for an enum value that the server does not declare.

In Go the JSON codec discarded unknown names (as connect-go does), and the binary codec kept unknown fields that nobody looked at.

## Decision

1. **A request with a field or an enum value that the contract does not declare is `invalid_argument`, reason `unknown_name`.** At any depth, in JSON and binary, in unary calls and in every message of a request stream, in a list, a map's value, a oneof and inside an `Any`. Both spellings of a declared name (`time_ms`, `timeMs`) are known. The keys of a map and of a `Struct` are data.
2. **It is on by default** for every contract but `atoom.key.v1alpha1` and `atoom.seal.v1alpha1`, which [0079](0079-the-key-and-seal-contracts-do-not-break.md) holds to "a request that was served is served". A host switches it on for those, and off for the others.
3. **The refusal says the place and never a value.** In JSON the place of the message and the unknown name, but the name only when it is made of letters, digits and `_`, does not begin with a digit and is at most 64 long; else the place alone. In binary the place of the message and the number of the field. For an enum value, the place of the field. A place is the field names of the contract, the index of a list and `*` for the key of a map, joined by dots, and at most 256 bytes. It is in the `field_path` of the [`Refusal`](../../common/docs/refusal.md).
4. **Clients go on ignoring what they do not know in an answer.**
5. **The handler and the host's interceptors do not run** for such a request.

### The order

For one request, from the outside in:

1. The guard of the socket, or the authenticator of the network listener, at the HTTP layer. It answers before a byte of the message is read, so who is asking is settled first, as before. A caller that is not admitted learns nothing of the contract.
2. The codec reads the message.
3. The observer's interceptor (`atoom.id/common/observe`), so that the refusal is counted.
4. The refusal of unknown names.
5. The host's interceptors, and then the handler.

The refusal stands before the host's interceptors because they may decide from the request, and a decision made from a request of which a part was dropped is not the decision that was asked for. An interceptor of a host that authenticates inside the handler runs after it: a caller that it would turn away learns `unknown_name` for a name that it sent itself, and nothing else.

In a request stream the host's interceptor has wrapped the stream before a message is read, and a handler gets the refusal where it receives. The messages before it have reached the handler, which must not commit what it got from a stream that ends in an error, as before. Whatever the handler then returns, the call ends with the refusal.

### How it is built in Go

- `codec.HandlerOptions` has it. `codec.CoreHandlerOptions` is for the handlers of the key and seal contracts. `codec.RefuseUnknown()` switches it on and `codec.IgnoreUnknown()` off.
- connect-go reads a request with a codec before any interceptor, and wraps an error of the codec so that a `Refusal` is lost. So the codec does not fail: for JSON it reads strictly first, and on a failure reads as before and notes the place of the unknown name in the message, under a field number that Protobuf reserves, with a value that only this process knows. The interceptor refuses, or walks the decoded message for unknown fields and enum numbers. The switches are codecs, so the last one wins however a host nests its options.
- The observer is told: `Outcome.Reason` is `unknown_name`, and `Outcome.UnknownField` is the place, on the server's side. The OpenTelemetry library of atoom counts the reason and not the place, because a caller chooses the names.
- `codec.CheckUnknownName` is the case of the conformance kits: a name at the top in JSON, a field in binary, and a name inside a nested message where the service has one. It is in the kits of the ports whose drivers are all in Go, and of the token block. The kits written in Rust have the same case (`atoom_socket::check_unknown_name`). The kits of key and seal have none.

### How it is built in Rust

- `atoom-socket` adds `UnknownNames` to every server it makes (`serve`, `serve_tls`, `in_process`), in the same order: the guard, the observer, the refusal, the host's interceptors. `UnknownNames::accept()` switches it off and `refuse_in_every_contract()` switches it on for key and seal. It reads the message as it came, beside a descriptor set that the build makes with `protoc`.
- A host's own contract is checked when the host gives its descriptor set (`with_contracts`); in Go `HandlerOptions` covers it.
- In process there is no guard, and a host's who-may-call layer is an interceptor: it does not see a refused call. Contracts are public, so learning that a name is unknown gives nothing away.

Where Rust differs from Go: it does not open an `Any`, in JSON or binary, as no contract of atoom has one. In one binary request with several faults it may name another place; it also refuses an extra field of a map entry, and an undeclared enum number that a later one overwrites. A field inside a member of a oneof, or inside a map value, that a later one replaces is refused by Rust only: Go keeps nothing of it. Its observer is told the reason and not the place.

### Limits of the Go half

- A message of a type that the server does not know, inside an `Any` in binary, and bytes of an `Any` that do not read as their type, are not looked into: whoever opens them does. In JSON such a type cannot be read at all. No contract of atoom has an `Any`.
- Extensions of proto2 are not looked into. No contract of atoom has one.
- More than 16 `Any` inside one another are refused.
- A field of a map entry other than the key and the value is dropped by the Protobuf library before anyone sees it. A contract cannot add one.
- A host that registers a codec of its own under `proto` replaces the reading. What that codec keeps as unknown is refused, and the switches of the host do not reach it unless they come after it. A codec of its own under a JSON name drops what it drops.

## Consequences

- **Breaking.** A caller that sends a name the server does not declare, by mistake or because it is newer, is refused. **Update the server before the caller.** A caller sets a new field only when it needs it, or after it has asked `Capabilities`.
- A server that is rolled back after its callers have moved refuses them until it is rolled forward.
- A field removed from a contract is refused from then on: the removal says so in the changelog.
- A host's own service built with `codec.HandlerOptions`, and a Rust server of a contract of atoom, become strict at the update.
- The cost is one walk over the message. It grows in proportion to the request, which the read limit bounds. For a 4 MiB request of ordinary content it added about 13 % in binary. The worst case is a 4 MiB request made of very many empty elements: 2.2 to 2.6 times the time of reading it without the rule (binary 658 against 286 ms, JSON 896 against 404 ms; one run on a busy machine, 2027-01-01). One big value costs nothing.

## Roads not taken

| Road | Why not |
| --- | --- |
| lenient by default, with a switch to strict | nobody would switch |
| strict for the key and seal contracts too | 0079 does not allow it without a new record or a new package, and no fault of security was found |
| a version of the caller in a header | consumers pin one exact version; it adds a check that can be wrong |
| failing in the codec | connect-go wraps the error, so the `Refusal` is lost and the observer is not told |
| the switch as an option that `HandlerOptions` looks for | an option inside another option would be missed |
| refusing only in JSON | a newer caller in binary would be served with less than it asked |
