# Refusals

A Connect error carries a code and, in atoom and its consumers, one detail: a `Refusal`.

```proto
message Refusal {
  string reason = 1;      // from a closed list; never a value
  string field_path = 2;  // the path of the field at fault; never its value
}
```

## Rules

- **The reason is a word from a closed list**, and the list belongs to the contract that refuses (the key port lists its own, the item port its own). The reason is also the message of the error. It never holds a value of the request.
- **The field path names the field at fault**, for example `indexes.0.name`, or is empty when no field is at fault. It never holds the value in the field.
- **The detail travels with the error** between services of one deployment, so the caller can act on the reason without parsing a message.
- **At an edge that faces a public caller the detail is removed.** `Strip` returns the code of the error and a fixed message for that code (the lower-case name of the code, `permission denied`), with no detail, no metadata and nothing of the cause. An error that is not a Connect error becomes `internal`. A public caller learns what to do, never why someone else may do more.
- **A request that cannot be read is refused with no value of it either.** The library under a server would quote what it could not read, so every Go handler is built with `codec.HandlerOptions` (`atoom.id/common/codec`), and `atoom-socket` adds `NoEcho` to every Rust service it makes. The kits send a malformed JSON request and look for its value in the answer.
- **The wire name** of the detail is `atoom.common.v1alpha1.Refusal`. A Connect peer writes that bare name, a gRPC peer the Any type URL (`type.googleapis.com/atoom.common.v1alpha1.Refusal`); both readers accept either, and the value in padded or unpadded base64.

## A name that the contract does not declare

A request that holds a field or an enum value that the contract does not declare is `invalid_argument`, reason `unknown_name`, and the handler does not run ([record 0104](../../docs/decisions/0104-a-request-with-an-unknown-name-is-refused.md)). The `field_path` is the place, never a value:

| What is unknown | JSON | Binary |
| --- | --- | --- |
| a field | the place of the message and the name, `items.1.filtr`; the name only when it is letters, digits and `_`, does not begin with a digit and is at most 64 | the place of the message and the number, `items.1.9` |
| an enum value | the place of the field, `op` | the same |

The key of a map is `*` in a place. Answers are read as before: a client ignores what it does not know.

**Update the server before the caller.** An older server refuses a field that a newer caller sends.

It is on for every contract but `atoom.key.v1alpha1` and `atoom.seal.v1alpha1` (record 0079). In Go:

```go
s.Handler()                           // refuses; key and seal read as before
s.Handler(codec.RefuseUnknown())      // key and seal: switched on
s.Handler(codec.IgnoreUnknown())      // the others: switched off
```

A handler of a host's own is built with `codec.HandlerOptions` (or `codec.CoreHandlerOptions` for a handler of the key or seal contract).

In Rust `serve`, `serve_tls` and `in_process` refuse by themselves; the switches and a host's own contracts are in [what a host adds](../../socket/docs/host.md#unknown-names-in-a-request).

### What is tested

The tests of Go are in `common/codec`.

| Case | What happens | Test |
| --- | --- | --- |
| a field at the top, nested, in a list, in a map's value, in a oneof; a new member of a oneof | refused with its place, in JSON and binary; the handler and the host's interceptor do not run | `TestAnUnknownNameIsRefusedWhereverItStands` |
| an unknown enum word or number, also in a list and a map | refused with the place of the field | `TestAnUnknownNameIsRefusedWhereverItStands`, `TestAnUnknownEnumNumberIsRefused` |
| an unknown name inside an `Any`; many `Any` in one another | refused | `TestAnUnknownNameInsideAnAnyIsRefused` |
| both spellings of a declared name, map keys, `Struct` keys | served | `TestWhatIsDeclaredIsServed` |
| the same request twice | refused twice | `TestAnUnknownNameIsRefusedWhereverItStands` |
| a very long name, control characters, 100,000 unknown names, deep nesting | refused with a short answer | `TestAHostileRequestIsRefusedWithAShortAnswer` |
| a request that cannot be read and has an unknown name | `invalid JSON`, as before | `TestAMalformedRequestWithAnUnknownNameIsInvalidJSON` |
| the switch off | served | `TestTheSwitchOff`, `TestALeftAsideMessageIsAsItWasRead` |
| key and seal, as they are and switched on | served, then refused | `TestTheCoreContractsRefuseOnlyWhenSwitchedOn` |
| a server whose contract lacks what a newer caller sends | refused, over Connect, gRPC-Web; without the field served | `TestAnOlderServerRefusesANewerCaller` |
| the second message of a request stream, a handler that ignores the error | the call ends with the refusal | `TestARefusedStream` |
| an unknown name in an answer | the client ignores it | `TestAClientIgnoresAnUnknownNameInAnAnswer` |
| the observer | told the reason and the place on the server's side | `TestTheObserverIsToldOfAnUnknownName` |
| a handler made without the rule | the test fails | `TestEveryHandlerOfTheRepositoryHasTheRule` |
| the case of the conformance kits | passes a server with the rule, fails one without | `TestCheckUnknownName` |
| the same case, a name inside a nested message and a field in binary | fails a server that leaves either aside | `TestCheckUnknownNameLooksInANestedMessage` |
| a name that begins with a digit | only its place is said | `TestANameThatBeginsWithADigitIsNotRepeated` |
| a refused message | reaches no handler, and the octets of the bytes fields it holds are zeroed; a list element or map value that the reading gave up on, and the buffer of the request, are not | `TestARefusedMessageHoldsNoOctets` |

The tests of Rust are in `socket/src/unknown/tests.rs`, and those of the thin mains beside the drivers.

| Case | What happens | Test |
| --- | --- | --- |
| a field at the top, nested, in a list, in a map's value, in a oneof; both spellings; map keys | refused with its place, or served when declared | `a_name_in_json_is_found_at_every_place`, `what_the_contract_declares_passes_in_json`, `a_field_number_in_binary_is_found_at_every_place` |
| an unknown enum word or number | refused with the place of the field | `an_enum_value_that_is_not_declared_is_refused` |
| a name that does not look like one | only the place is said | `a_name_is_repeated_only_when_it_looks_like_one` |
| 100,000 unknown names, deep nesting | refused with a short answer | `hostile_requests_are_refused_with_a_short_answer` |
| a host's own contract, a list of enums, a long place | refused once the descriptor set is given | `a_host_gives_the_descriptions_of_its_own_contracts` |
| key and seal, as they are and switched on | served, then refused | `key_and_seal_are_lenient_until_the_host_says_otherwise` |
| a unary call, compressed too, and over gRPC | the handler does not run | `a_unary_call_with_an_unknown_name_never_reaches_the_handler` |
| a later message of a request stream, a handler that ignores the error | the call ends with the refusal | `a_request_stream_is_refused_at_any_message` |
| the switch off; a host's interceptor | served; the interceptor sees no refused call | `the_switch_turns_it_off_and_the_hosts_layers_come_after` |
| a contract with no description, a service made without the rule | the test fails | `every_contract_of_the_repository_is_described`, `no_service_is_made_without_the_rule` |
| a thin main over a real socket | refused, and nothing is written | `a_request_with_an_unknown_name_is_refused_and_writes_nothing` (`blob/fs`), `a_request_with_an_unknown_name_is_refused` (`destination/dir`) |

## Go

```go
import "atoom.id/common/refusal"

err := refusal.New(connect.CodeInvalidArgument, "digest", "request.digest") // code, reason, field path

reason, ok := refusal.Reason(err)    // sees through fmt.Errorf("...: %w", err)
path, ok := refusal.FieldPath(err)
edge := refusal.Strip(err)           // the code and a fixed message, no detail
```

## Rust

```rust
use atoom_common::refusal;
use connectrpc::error::ErrorCode;

let err = refusal::new(ErrorCode::InvalidArgument, "digest", "request.digest");
let reason: Option<String> = refusal::reason(&err);
let detail = refusal::detail(&err); // the whole Refusal, with the field path
```

## IndexEntry

`IndexEntry` is one declared index of an item, computed by the writer: the name of the declared index and the value to match under it. The [store port](../../store/docs/store-port.md) and its consumers use it.

## Compatibility

The package is `v1alpha1`. The field numbers are those of sluis's `sluis.type.v2alpha1` messages, so the bytes of a message did not change with the move; the full name did, and the full name is the wire name of the detail and part of the RPC path of any service that mentions it. The tests of both languages pin the full names and the bytes.
