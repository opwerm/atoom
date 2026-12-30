# key/openbao

The OpenBao key driver of atoom: the [key port](../README.md) over keys of [OpenBao](https://openbao.org)'s Transit secrets engine, which OpenBao does not give out. The deployment makes the keys; the driver finds one for each purpose, asks OpenBao to sign digests, to return public keys and, for a root, to encrypt and decrypt key material under the port's context, and holds no private key.

| | |
| --- | --- |
| Go module | `atoom.id/key/openbao` (requires the port, the common types, [socket](../../socket/README.md) and the kit for its tests; no OpenBao library, no other driver) |
| Library | package `openbao`: `New(Options)` returns a `Service`; `Service.Check(ctx)` reads and checks every declared key; `Service.Handler()` is the Connect handler to mount; `Run(ctx, opts, host)` does all three on a server the host provides |
| Program | `atoom-key-openbao`: `openbao serve`, `openbao check` (reads the keys and serves nothing) |
| Who may call | `--allow-uid`, `--allow-any-uid`, `--socket-gid`, `--socket-mode` (without them only the uid of the process): the [socket guard](../../docs/socket-guard.md) |
| Binding by name | `openbao.Entry()`, the name `key-openbao`, in process ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)) |
| Tested with | OpenBao 2.7.4 |
| Why it is shaped so | [record 0094](../../docs/decisions/0094-a-key-driver-over-openbao-transit.md) |

## What it serves

`Capabilities` says `store: openbao`, `attests: false` and the algorithms `ES384`, `ES256`, `RS256` and `ROOT`.

| Port | Transit | Beside [awskms](../awskms/README.md) |
| --- | --- | --- |
| `Sign` `ES256`, `ES384` | `sign/<key>` with the caller's digest (`prehashed`), DER | the same |
| `Sign` `RS256` | `sign/<key>`, `signature_algorithm: pkcs1v15` | the same |
| `PublicKey` | `keys/<key>`, read once and kept | the same |
| `Ensure` | finds the key; **never makes one**, `created` is always false | awskms makes an asymmetric key when told to |
| `Ecdh`, a purpose of `ECDH-P384` | **none**: Transit has no key agreement. A declaration of `ECDH-P384` stops the start; `Ecdh` is refused | awskms: `DeriveSharedSecret` |
| `Encrypt` (root) | `encrypt/<key>` with the context as `associated_data` | `Encrypt` with an `EncryptionContext` |
| `Decrypt` (root) | `decrypt/<key>` | `Decrypt` |
| `GenerateDataKey` | `datakey/plaintext/<key>` | `GenerateDataKey` |
| `GenerateDataKeyPairWithoutPlaintext` | **no call**: the driver makes the pair in its process and encrypts the private key with `encrypt/<key>` ([record 0048](../../docs/decisions/0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md) allows it) | KMS makes the pair; the private key never reaches the process |
| `Attest`, `VerifyAttestation`, the PIN release | `unimplemented` | the same |

Nothing that Transit cannot do is imitated with something weaker.

**The wrapping key of the [`seal` block](../../blocks/seal/README.md) cannot be here.** The block declares an `ECDH-P384` purpose with `agree` for it, so a host of the block sends that purpose to another driver (`atoom.id/key/route`) and may keep the root and the signing keys here.

## The keys

The key of the purpose `p` is `atoom-p` in the mount `transit` (`--mount`, `--key-prefix`, or `--key p=name`). Two purposes share a key only when both are `ROOT` (`Options.KeyNames`); any other sharing is refused at the start. The deployment makes the keys, for example:

```sh
bao secrets enable transit
bao write -f transit/keys/atoom-tokens type=ecdsa-p384      # ES384
bao write -f transit/keys/atoom-assert type=ecdsa-p256      # ES256
bao write -f transit/keys/atoom-rsa    type=rsa-2048        # RS256
bao write -f transit/keys/atoom-root   type=aes256-gcm96    # ROOT
```

At the start (and before a key is first used) the driver reads the key and refuses it, when:

- it is absent (`not_found`, `absent`; the driver never makes it);
- its type is not the purpose's (`failed_precondition`, `algorithm`);
- it is `exportable` or has `allow_plaintext_backup`, or OpenBao does not say that it has neither;
- it is derived, imported or soft-deleted.

`serve` does not start then, and not while OpenBao is sealed or unreachable: the unit that runs it starts it again. Both settings can only be switched on, never off, so a key that passed can turn unfit; the driver checks when it reads a key, which is once in a run.

## The policy

The smallest policy of the driver, for the keys above. Give the token nothing else, and not the `default` policy if you can do without it.

```hcl
path "transit/keys/atoom-tokens" { capabilities = ["read"] }
path "transit/sign/atoom-tokens" { capabilities = ["update"] }

path "transit/keys/atoom-root"              { capabilities = ["read"] }
path "transit/encrypt/atoom-root"           { capabilities = ["update"] } # a minter
path "transit/datakey/plaintext/atoom-root" { capabilities = ["update"] } # a minter
path "transit/decrypt/atoom-root"           { capabilities = ["update"] } # a server
```

**A server that keeps its data keys under the root** ([record 0099](../../docs/decisions/0099-data-keys-under-the-root.md): the `seal` block with `DataKeysUnderRoot`) makes data keys and opens them, and never encrypts what it chose. With one Transit key for the pairs and the data keys (named for both purposes by `Options.KeyNames`, which two `ROOT` purposes may share):

```hcl
# The server: the root of the data keys (data_key, decrypt) and of the pairs (decrypt).
path "transit/keys/atoom-root"              { capabilities = ["read"] }
path "transit/datakey/plaintext/atoom-root" { capabilities = ["update"] }
path "transit/decrypt/atoom-root"           { capabilities = ["update"] }

# The minter: seals signing pairs.
path "transit/keys/atoom-root"    { capabilities = ["read"] }
path "transit/encrypt/atoom-root" { capabilities = ["update"] }
```

The two parts go to the two tokens, never both to one. **An OpenBao policy does not see the context**, so over one key a minter that was broken into could write a data key that it knows. Two Transit keys prevent that: the minter encrypts under the key of the pairs only, and the server has `datakey/plaintext` on the key of the data keys only.

**Never give `create` on `transit/encrypt/*`.** With it, Transit makes a missing key when somebody encrypts under its name. Without it the call is refused. The driver needs no right to write, change or delete a key.

## Sign-in

No token is given in a flag or in the environment.

- `--token-file` names a file with the token, for example the sink of an OpenBao agent. It is read for every request.
- `--jwt-file` and `--role` (`--auth-mount`, `kubernetes` unless set) log in with a JWT, which is the [Kubernetes](https://openbao.org/docs/auth/kubernetes/) auth method with the service account token, or the [JWT](https://openbao.org/docs/auth/jwt/) method. The token is kept in memory for two thirds of its lease, and a new one is taken after a `403`.

`--address` is `https`; plain `http` only to a loopback IP address. `--ca-file` names the certificate authority of the server. The driver follows no redirect and reads no proxy setting: give it the address of the active node, or of a load balancer in front of it. It sends no namespace.

## Calls

```sh
openbao serve --socket /run/atoom/key.sock --address https://bao.example:8200 \
  --ca-file /etc/atoom/bao-ca.pem --jwt-file /var/run/secrets/kubernetes.io/serviceaccount/token --role atoom \
  --purposes /etc/atoom/purposes.json
```

- **The context of a root** is the `associated_data`: `domain`, `installation`, `scope`, `purpose` and `generation` (in decimal), in this order, each as a 32-bit big-endian length and the name, then a length and the value. The form is part of every stored blob and does not change ([record 0079](../../docs/decisions/0079-the-key-and-seal-contracts-do-not-break.md)).
- **A blob** is Transit's ciphertext, `vault:v<N>:...`, at most 8 KiB. A plaintext is 1 to 4096 octets.
- **Refusals.** `403` and a failed login: `permission_denied`, `denied`. Sealed, standby, rate limited, unreachable, a token file that cannot be read: `unavailable`. A wrong context, a changed blob, or a version below `min_decryption_version`: `invalid_argument`, `blob`. No refusal and no log line carries OpenBao's text, a path, a token or a value. A refusal after an answer carries the request id of OpenBao, which its audit log has too.
- **An answer with an ignored parameter is refused.** A server that does not know `associated_data` would encrypt without it and only warn.
- **The digest must have the length of the algorithm.** Transit does not check it for ECDSA, so the driver does, and it verifies every signature against the key's public key before it answers.
- **Bounds.** An answer is at most 1 MiB; a request has 10 seconds (`Options.Timeout`) and ends with its caller.

## Versions and rotation

The `key_id` of a signing key is `<mount>/<key>:v<N>#<SHA-256 of the public key>`, of a root `<mount>/<key>`.

- **A signing key stays at the version that the driver read first.** `Sign` asks for that version and `PublicKey` answers it. A rotation in OpenBao takes effect when the driver starts again, so restart all instances of an installation together, after the verifiers know the new key. Do not set automatic rotation on a signing key.
- **A root may rotate at any time.** New blobs use the latest version; old ones open while `min_decryption_version` allows their version. A blob is kept as long as its data: do not raise that setting over blobs that exist, and do not trim versions.

## The process

A root with `encrypt`, `data_key` or `decrypt` means working keys pass through this process, so the program hardens itself before the first request ([record 0055](../../docs/decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)) and does not start when it cannot. Signing keys alone bring no key material and need no hardening. A host that links the library and serves such a root hardens its own `main`.

On AWS Lambda a process cannot keep memory from its own user, so a root starts there only with `--allow-memory-read-by-same-user` ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)).

## Installation shapes

The program runs in every [shape](../../docs/installation-shapes.md): it keeps nothing on disk and needs no cloud, only an OpenBao that it can reach and that is unsealed when it starts. It is not part of the shapes test's measured program.

## Tests

`go test ./...` runs the key kit and the driver's own cases against a fake server with real cryptography. [conformance.sh](conformance.sh) starts an OpenBao in dev mode in a container, on a loopback port, and runs the kit through the program's socket (h2c and HTTP/1.1) with the smallest policy, then the live cases (unfit keys, rotation, JWT login, sealed), and the [`seal` block](../../blocks/seal/README.md) over this driver ([tools/interop](../../tools/interop/sealopenbao_test.go): the block's kit with data keys under the root, wrapped signing pairs, restarts, an OpenBao that is away, a token that ends). It is skipped without Docker, and fails then when `ATOOM_REQUIRE_OPENBAO` is set.
