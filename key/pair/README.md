# key/pair

Seals a small key for a pair of keys and opens it again: ML-KEM-1024, which is meant to hold against a quantum computer, together with ECDH on P-384, which a card can hold. Whoever wants to open must break both ([record 0081](../../docs/decisions/0081-sealed-files.md), section 2).

| | |
| --- | --- |
| Go module | `atoom.id/key/pair` (the standard library only) |
| Rust crate | `atoom-key-pair` (`aws-lc-rs`, `aws-lc-sys`, `zeroize`) |
| API, Go | `NewPublic`, `ParsePublic`, `Public.Seal`, `Public.Label`; `NewPrivate`, `Private.Open`, `Private.SealTo`, `Private.OpenFrom`, `Agree`, `Software`; `Form`, `FormProven` |
| API, Rust | `Public::{new, parse, seal, label}`; `Private::{new, open, seal_to, open_from}`, `Software`; `FORM`, `FORM_PROVEN` |
| Documentation | [the form, on one page](docs/README.md); [the proven form](docs/proven.md) |
| Test vectors | [testdata/v1](testdata/v1/vectors.json) and [testdata/proven-v1](testdata/proven-v1/vectors.json), for any language |

```go
to, err := pair.NewPublic(mlkem1024, p384)             // two public halves
encapsulated, sealed, err := to.Seal(binding, dataKey) // public keys are enough to seal

own, err := pair.NewPrivate(seed, p384, agree)         // the seed in software, the P-384 half behind a function
dataKey, err := own.Open(ctx, binding, encapsulated, sealed)
```

**When the recipient must know who sealed,** the maker seals with its own pair, and the recipient names it ([record 0097](../../docs/decisions/0097-a-sealed-key-can-prove-who-made-it.md)):

```go
encapsulated, sealed, err := maker.SealTo(ctx, to, binding, dataKey)
dataKey, err := own.OpenFrom(ctx, makerPublic, binding, encapsulated, sealed) // makerPublic: from your configuration, never from the store
```

- **The P-384 private key never comes here.** `Open` asks for one key agreement, which a card, another process or a key in memory answers. The error of that answer comes through (`ErrAgree`), so a card that nobody touched is not taken for a key that does not open (`ErrOpen`).
- **The binding is required.** It says what the key is for, and `Open` gives the key back only with the same octets. Build it from fields with their lengths, so that two uses can never give the same octets.
- **Store the name of the form beside the sealed key** (`Form`), and refuse a name that you do not know. The name says how to read, and never whether to trust: where you need to know the maker, your configuration accepts `FormProven` alone, whatever name is stored.
- **Compare the pair before you use it.** A wrong seed or a wrong card shows in `Private.Public()`, before anything is opened.

In Rust the function that agrees is a closure, `|peer| card.agree(peer)`. Two things differ from Go: the opened key and the ML-KEM key are wiped when they are dropped, and `open` waits for the agreement, so an asynchronous program calls it where it may wait.

**One `unsafe` block.** `aws-lc-rs` takes an expanded ML-KEM key and not the seed. AWS-LC can expand it, but only through its C interface, so [src/seed.rs](src/seed.rs) calls that. It is the only `unsafe` code of the Rust crates here, and a test compares the result with another library.

**Who sealed it.** Public keys are enough to seal, so a key that opens says nothing about its origin. Where the maker has a pair too and the recipient must know who it was, use the [proven form](docs/proven.md): `SealTo` and `OpenFrom`, `seal_to` and `open_from`. Take the maker from what you trust, never from where the sealed key lies, and read [what the proof needs from you](docs/proven.md#what-the-host-must-do) first. In Go the proven form does not work under `GODEBUG=fips140=only`, which allows no nonce but a random one.

What stays out: the package makes no key and keeps none, knows no file, no store and no key port, and does not choose whom to trust as a maker.
