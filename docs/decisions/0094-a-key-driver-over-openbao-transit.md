# 0094. A key driver over OpenBao's Transit engine

Status: accepted, 2026-12-28 (the owner's decision). Built, in 0.37.0: [`key/openbao`](../../key/openbao/README.md). It adds a driver to the [key port](../../key/README.md) and does not change its calls.

## Context

An installation without a cloud key service has the software driver, whose keys lie in files, or a card. OpenBao's Transit engine keeps keys and does operations with them without giving them out, which is what the key port asks of a store. The question was what Transit can do for each call and algorithm of the port, and whether something basic does not fit.

Measured against OpenBao 2.7.4 in dev mode:

| The port | Transit |
| --- | --- |
| `Sign` `ES256`, `ES384` over the caller's digest | yes: `prehashed`, DER with `marshaling_algorithm: asn1`. It takes a digest of the wrong length |
| `Sign` `RS256` | yes: `signature_algorithm: pkcs1v15` |
| `PublicKey` | yes, PEM, of every version |
| `Ecdh` `ECDH-P384` | **no**: there is no key agreement |
| `Encrypt`, `Decrypt` with the context | yes: `associated_data` of an AEAD key type |
| `GenerateDataKey` | yes: `datakey/plaintext`, with `associated_data` |
| `GenerateDataKeyPairWithoutPlaintext` | **no** call |
| Attestation | no |
| Versions | yes; a signature and a ciphertext name theirs (`vault:vN:`) |
| Not exportable | `exportable` and `allow_plaintext_backup` of a key, false unless switched on |

A parameter that the server does not know is ignored with a warning, not refused.

The port fits. What is missing is one algorithm, which a driver may not serve (`Capabilities` says which it does), and one optional call, for which [record 0048](0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md) names the default.

## Decision

1. **A driver `key/openbao`** serves `ES256`, `ES384`, `RS256` and `ROOT`. It does not list `ECDH-P384` and refuses a declaration of it at the start. It does not build key agreement out of something else.
2. **The pair of `GenerateDataKeyPairWithoutPlaintext` is made in the driver's process**, encrypted under the root with the context, and cleared (0048). The caller still gets no private key. The process did hold it, which a KMS driver's process does not; the duty to harden already covers it ([record 0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)).
3. **The driver never makes, changes or deletes a key.** It checks type and that the key is neither exportable nor open to a plaintext backup, and refuses otherwise. Its policy needs `read` on the keys and `update` on the operations, and no `create`.
4. **No OpenBao library.** The driver calls the HTTP API with the standard library. It needs five calls and a login. The official Go module (`github.com/openbao/openbao/api/v2`) brings about a dozen direct requirements (retries, HCL, JOSE among them) into the module graph of every consumer.
5. **A signing version is pinned for the run** of the process; a root encrypts under the latest version. `key_id` is `<mount>/<key>:v<N>#<hex SHA-256 of the SubjectPublicKeyInfo>` for a signing key and `<mount>/<key>` for a root, whose blobs name the version themselves.
6. **The associated data is a stored form**: the five context members in the port's order, each name and value with a 32-bit big-endian length before it. It does not change ([record 0079](0079-the-key-and-seal-contracts-do-not-break.md)).
7. **Fail closed** where Transit does not: an answer that warns of an ignored parameter is refused, a digest of the wrong length is refused before the call, and a signature is verified against the pinned public key before it is answered.

## Consequences

- The `seal` block declares its wrapping key `ECDH-P384` `agree`, so a host of the block, or of the `token` block with it, cannot run on this driver alone. It routes that purpose to another driver.
- A rotation of a signing key is seen only after a restart, and instances that started on different sides of a rotation sign with different versions until all are restarted. Both versions are public keys with their own `key_id`.
- A key switched to `exportable` while the driver runs is noticed at the next start.
- The token or the login is the whole access to the keys. Who holds it can sign and decrypt while it lives, with the rights of its policy.
- The deployment keeps OpenBao unsealed, backed up and reachable; the driver adds no availability of its own.

## Roads not taken

- **Key agreement in the driver with a private key held in OpenBao's KV engine.** The key would leave the store, which is the one thing the port promises not to happen.
- **The context as Transit's `context`** (key derivation) in place of `associated_data`: it works only with derived keys, and a derived key has another meaning of versions and of the public key.
- **The latest version for every `Sign`.** `PublicKey` and `Sign` could then answer two keys, and a verifier learns of a new key after a signature made with it.
- **Making a missing key**, as `awskms` does on request: it needs a right to write keys, and the type and the export settings of a custody key are the deployment's to decide.
- **A data key pair refused** as unimplemented: a minter on this driver could not mint pairs, and 0048 already says what a driver without the call does.

## Open

- Namespaces, a standby node that redirects, and HashiCorp Vault's Transit are not tried. No Vault support is claimed.
- A way to take a rotated signing key into use without a restart.
