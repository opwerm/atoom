# key/pair

Seals a small key for a pair of keys and opens it again: ML-KEM-1024, which is meant to hold against a quantum computer, together with ECDH on P-384, which a card can hold. Whoever wants to open must break both ([record 0081](../../docs/decisions/0081-sealed-files.md), section 2).

| | |
| --- | --- |
| Go module | `atoom.id/key/pair` (the standard library only) |
| API | `NewPublic`, `ParsePublic`, `Public.Seal`, `Public.Label`; `NewPrivate`, `Private.Open`, `Agree`, `Software`; `Form` |
| Documentation | [the form, on one page](docs/README.md) |
| Test vectors | [testdata/v1/vectors.json](testdata/v1/vectors.json), for any language |

```go
to, err := pair.NewPublic(mlkem1024, p384)             // two public halves
encapsulated, sealed, err := to.Seal(binding, dataKey) // public keys are enough to seal

own, err := pair.NewPrivate(seed, p384, agree)         // the seed in software, the P-384 half behind a function
dataKey, err := own.Open(ctx, binding, encapsulated, sealed)
```

- **The P-384 private key never comes here.** `Open` asks for one key agreement, which a card, another process or a key in memory answers. The error of that answer comes through (`ErrAgree`), so a card that nobody touched is not taken for a key that does not open (`ErrOpen`).
- **The binding is required.** It says what the key is for, and `Open` gives the key back only with the same octets. Build it from fields with their lengths, so that two uses can never give the same octets.
- **Store the name of the form beside the sealed key** (`Form`), and refuse a name that you do not know.
- **Compare the pair before you use it.** A wrong seed or a wrong card shows in `Private.Public()`, before anything is opened.

What stays out: the package makes no key and keeps none, knows no file, no store and no key port, and does not say who sealed something: public keys are enough to seal.
