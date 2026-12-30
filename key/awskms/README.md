# key/awskms

The AWS KMS key driver of atoom: the [key port](../README.md) over asymmetric keys, and symmetric root keys, that live in AWS KMS and never leave it. A KMS key is found by its alias, or made under it (an asymmetric key only), for each purpose; the driver signs digests, returns public keys, derives ECDH secrets and, for a root, encrypts and decrypts key material under an encryption context by asking KMS, and holds no key material.

| | |
| --- | --- |
| Go module | `atoom.id/key/awskms` (requires the port, the common types, the AWS SDK for Go v2 and the kit for its tests; no other driver) |
| Library | package `awskms`: `New(Options)` takes a KMS client (`API`; `*kms.Client` is one) and returns a `Service`; `Service.Handler()` is the Connect handler to mount in-process or on a server; `Run(ctx, opts, host)` serves it on a server the host provides |
| Program | [`atoom-aws`](../../programs/aws/README.md), an instance with `"driver": "key-awskms"`; settings `purposes` (a file, required), `aliasPrefix`, `createKeys` |
| Who may call | the instance members `allowUids` (without it only the uid of the process may call), `allowAnyUid`, `socketGid`, `socketMode`: the [socket guard](../../docs/socket-guard.md), or `listen` for the network listener |
| Documentation | [docs/layout.md](docs/layout.md) (how the contract maps to KMS), [docs/research](docs/research) |
| Where it came from | [provenance](../../docs/provenance.md#key-awskms) |

It supports `ES384`, `ES256`, `RS256`, `ECDH-P384` and `ROOT` for any purpose the host declares (`Options.Purposes`, or the JSON file that the setting `purposes` of `atoom-aws` names; [the declaration](../docs/key-port.md#the-declaration-of-purposes)). It does **not** attest (KMS cannot say where a key was born): `Capabilities` says `attests: false`, and `Attest` and `VerifyAttestation` answer `unimplemented`, and so do the calls of the PIN release service, which it does not serve.

## The root layer

A purpose declared `ROOT` ([the root layer of the port](../docs/key-port.md#the-root-layer)) is a **symmetric KMS key**: key spec `SYMMETRIC_DEFAULT`, key usage `ENCRYPT_DECRYPT`. A key of another spec or usage under its alias is refused (`failed_precondition`, `algorithm`), never used and never replaced. The four calls are the KMS calls of the same names:

| Port | KMS | Notes |
| --- | --- | --- |
| `Encrypt` | `Encrypt` | 1 to 4096 octets of key material; the blob is KMS's ciphertext, which names the key |
| `Decrypt` | `Decrypt` with `KeyId` | `KeyId` is the root's ARN, so that a blob of another key is refused by KMS |
| `GenerateDataKey` | `GenerateDataKey`, `AES_256` | the data key and its blob |
| `GenerateDataKeyPairWithoutPlaintext` | `GenerateDataKeyPairWithoutPlaintext`, `ECC_NIST_P256` or `ECC_NIST_P384` | the public key and the private key as a blob that `Decrypt` opens to PKCS#8 DER |

- **The context is the KMS `EncryptionContext`**: `domain`, `installation`, `scope`, `purpose` and `generation` (the generation in decimal), and no other key. KMS writes the context in clear in its log and a key policy can condition on each key of it, so the values carry no personal data. A driver refuses an empty domain, installation, scope or purpose, or a value of more than 1024 octets, before it asks KMS (`context`).
- **The driver never makes a root, whatever `Options.CreateKeys` says.** A root is a custody key made by the deployment, with the key policy, the rotation and the deletion window that the deployment decides. A root whose alias or identifier names no key is refused as any absent key is (`not_found`, `absent`), and `CreateKey` is never called for it. `Ensure` of a root only finds it and answers no public key (a symmetric key has none).
- **A blob that does not open is the caller's refusal** (`invalid_argument`, `blob`): KMS answers `InvalidCiphertextException` for a wrong context or a changed blob and `IncorrectKeyException` for a blob of another key, and the driver does not tell them apart.
- **An access denial is its own refusal** (`permission_denied`, `denied`), on the four calls and on every other call of the driver (the lookup of a key with `DescribeKey` included): KMS answers `AccessDeniedException` (the driver takes `AccessDenied` and `NotAuthorized` as the same) when the key policy or IAM does not give the driver's role the call, such as a server that tries to `Encrypt`. It is not `store`, so that a host can alert on a denial (record 0049 asks for an alert on `AccessDenied` on the root) apart from a failure of the service. The journal line `KMS denied the call` has KMS's code, the request id and the caller; the refusal has neither KMS's text nor its code.
- **The request id of KMS.** Every answer of the four calls carries `store_request_id`, the request id that KMS gave the call (the `x-amzn-RequestId` of its answer, which the SDK keeps in the result's metadata), and every refusal that followed an answer of KMS, on any call, carries the same id as the detail `StoreRequestInfo` (read it with `key/requestid`), so that the CloudTrail event of the call can be found. A refusal that the driver makes before it asks KMS (a context, a plaintext, a purpose) carries none. The journal lines `KMS failed` and `KMS denied the call` have it as `request_id`.
- **The split of the minter and the server** is the host's declaration for the port (a purpose with `encrypt` only, a purpose with `decrypt` only) and the key policy's for KMS: the role of the minter has `kms:Encrypt`, `kms:GenerateDataKey` and `kms:GenerateDataKeyPairWithoutPlaintext`, and the role of the server `kms:Decrypt` ([record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)). Both need `kms:DescribeKey` to find the key. The driver reads a root once and keeps its ARN, as for any key.
- **A server that keeps its data keys under the root** ([record 0099](../../docs/decisions/0099-data-keys-under-the-root.md): the `seal` block with `DataKeysUnderRoot`; the declaration's `data_key` and `decrypt`) has `kms:Decrypt` and `kms:GenerateDataKey` on the root and neither `kms:Encrypt` nor `kms:GenerateDataKeyPairWithoutPlaintext`, so it can make a random data key and cannot make a signing pair. The root of the pairs and the root of the data keys may be one KMS key; the minter then has no `kms:Encrypt` and no `kms:GenerateDataKey` on it, or has them only for the domain `token`, so that it cannot write a data key that it knows. Pin each grant to the context: the server decrypts where the domain is `token` or `seal` and generates data keys where it is `seal`; the minter generates key pairs where it is `token`. All grants also take the conditions of [record 0048](../../docs/decisions/0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md) on the installation and on exactly five context keys:

```json
{"Version": "2012-10-17", "Statement": [
  {"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::111122223333:role/server"}, "Action": "kms:Decrypt", "Resource": "*",
   "Condition": {
     "StringEquals": {"kms:EncryptionContext:installation": "site-1", "kms:EncryptionContext:domain": ["token", "seal"]},
     "ForAllValues:StringEquals": {"kms:EncryptionContextKeys": ["domain", "installation", "scope", "purpose", "generation"]},
     "Null": {"kms:EncryptionContext:domain": "false", "kms:EncryptionContext:scope": "false", "kms:EncryptionContext:purpose": "false", "kms:EncryptionContext:generation": "false"}}},
  {"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::111122223333:role/server"}, "Action": "kms:GenerateDataKey", "Resource": "*",
   "Condition": {
     "StringEquals": {"kms:EncryptionContext:installation": "site-1", "kms:EncryptionContext:domain": "seal"},
     "ForAllValues:StringEquals": {"kms:EncryptionContextKeys": ["domain", "installation", "scope", "purpose", "generation"]},
     "Null": {"kms:EncryptionContext:scope": "false", "kms:EncryptionContext:purpose": "false", "kms:EncryptionContext:generation": "false"}}},
  {"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::111122223333:role/minter"}, "Action": "kms:GenerateDataKeyPairWithoutPlaintext", "Resource": "*",
   "Condition": {
     "StringEquals": {"kms:EncryptionContext:installation": "site-1", "kms:EncryptionContext:domain": "token"},
     "ForAllValues:StringEquals": {"kms:EncryptionContextKeys": ["domain", "installation", "scope", "purpose", "generation"]},
     "Null": {"kms:EncryptionContext:scope": "false", "kms:EncryptionContext:purpose": "false", "kms:EncryptionContext:generation": "false"}}}
]}
```

These are the statements of a key policy, beside those that administer the key; `kms:DescribeKey` is granted apart, without a context condition. The policy above is an example and was not run against AWS.
- **Automatic rotation is KMS's**: a blob made under an earlier key version keeps opening. The driver sees no version.
- **A root with `decrypt`, `encrypt` or `data_key`, or any purpose with `agree`, hardens the process** ([record 0055](../../docs/decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md), amending [record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)). The driver holds no key material of its own, but `Decrypt` and `GenerateDataKey` answer working keys in the clear, and `Ecdh` (`DeriveSharedSecret`) answers the raw ECDH shared secret, from which the host derives its keys; both pass through its memory. [`atoom-aws`](../../programs/aws/README.md) calls [`harden.Process`](../../common/harden/doc.go) in `serve` when the declaration holds such a purpose, in the Lambda extension mode too, before it makes the AWS client: non-dumpable, no core file, no debug endpoint, and the memory locked or out of swap. A step that fails ends it with status 1, so a host with swap gives it `RLIMIT_MEMLOCK` unlimited (`LimitMEMLOCK=infinity`) or `CAP_IPC_LOCK`, and on a system other than Linux such a declaration does not start. It logs the report in its start line, and stops serving (status 70) when the watcher of a path without the lock finds swap. A declaration of signing keys only is not hardened, because a signature is not a secret, and neither is a root or an agreement key that allows no operation; `version` never is: the macOS tarball serves those. A host that agrees through KMS (a seal block always does, for its wrapping key) loses the macOS path, as a decrypting root does. **On AWS Lambda such a declaration starts only with `--allow-memory-read-by-same-user`** ([why, and what it means](../../programs/aws/README.md#as-a-lambda-extension)): `prctl` answers `EPERM` to `PR_SET_DUMPABLE` there (measured on 2026-12-25, arm64, `provided.al2023`). A declaration of signing keys only runs without it, because KMS keeps the key.
- **A host that links the library in its own process** (a Lambda function, [below](#in-process-a-lambda-function)) **and serves a root with `decrypt`, `encrypt` or `data_key`, or a purpose with `agree`, hardens its own `main`**: it calls `harden.Process` first, before it opens anything, and does not start when it returns an error. The library never hardens; that is the host's call (record 0049). On AWS Lambda it returns an error; a function that may run there all the same calls `harden.ProcessWith` with the place and the setting of its own installation ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)).

## The lock

The lock of the driver guards the table of the keys it has read, and is never held across a call to KMS. A slow `Decrypt`, `DescribeKey` or `GetPublicKey` of one purpose does not stop a `Sign` (or any call) of another purpose whose key is already read. Two calls that read the same purpose at once both ask KMS, and the one that stores first wins; both return that key (if both make an asymmetric key, the alias is the lock, as in the list below).

## In process (a Lambda function)

There are no sidecars on Lambda, so the function links the library and mounts it on an in-memory transport. No socket, no second process.

```go
cfg, _ := config.LoadDefaultConfig(ctx)
svc, err := awskms.New(awskms.Options{
    KMS:         kms.NewFromConfig(cfg),
    Purposes:    []purpose.Declaration{{Name: "client-assertion", Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}}},
    AliasPrefix: "site/prod",        // alias/site/prod/<purpose>
    KeyIDs:      map[string]string{"client-assertion": keyARN}, // optional: the deployment names the key
})
mux := http.NewServeMux()
mux.Handle(svc.Handler())
client := keyv1alpha1connect.NewKeyStoreServiceClient(inMemoryHTTPClient(mux), "http://key")
```

The role of the function needs `kms:Sign` and `kms:GetPublicKey` on the keys, `kms:DescribeKey` on them and on their aliases, `kms:DeriveSharedSecret` on a key-agreement key, and for a root `kms:Encrypt` and the two `kms:GenerateDataKey*` calls (a minter), `kms:Decrypt` (a server), or `kms:Decrypt` and `kms:GenerateDataKey` (a server with [data keys under the root](#the-root-layer)). With `Options.CreateKeys` it also needs `kms:CreateKey`, `kms:CreateAlias`, `kms:TagResource` and `kms:ScheduleKeyDeletion`; the default is off, so a deployment that makes its keys itself (and holds the key policy) gives the function the first four only.

## What it keeps

- **One KMS key for each purpose the host declared, found by alias.** `alias/<prefix>/<purpose>` (the prefix is `atoom` unless you set it), or the key ID, ARN or alias that `Options.KeyIDs` names for the purpose. The key is read once, by its ARN from then on: an alias that is moved later does not move the driver.
- **A key is never replaced, and a root is never made.** A key under the alias with another spec or usage than the purpose's is refused (`failed_precondition`, `algorithm`); a key that is disabled or pending deletion is refused (`failed_precondition`, `store`). Nothing is made over it.
- **The public key is read once and kept.** `Sign` then costs one KMS call.
- **Two drivers that make a key at once end with one key.** The alias is the lock; the loser schedules its own key for deletion and answers the winner's key.
- **What KMS said stays in the journal.** A refusal carries a code and the word `store` (or `denied` for an access denial, `blob` for a blob that does not open), never KMS's text; it carries KMS's request id as the detail `StoreRequestInfo`.

## Tests

`go test ./...` runs the key kit against the driver through the real AWS SDK client talking to a fake KMS (`internal/kmsfake`, an HTTP server that speaks the KMS JSON protocol with real cryptography behind it), through the Connect handler and again through the UNIX socket of `atoom-aws`. The root cases of the kit run against the driver with the kit's root declaration (`conformance.RootDeclaration`) and root keys that the test makes in the fake as a deployment would; the fake binds the encryption context for real (a wrong context, another key or a changed blob is refused as KMS refuses it) and rotates a key on request (old blobs keep opening). No AWS account and no network are used. What the fake cannot judge (quotas, key policies, the real service's answers to a mistake) is in [docs/research](docs/research/aws-kms-as-a-key-store-2026-11-19.md).

## Binding by name

`awskms.Entry()` is the driver's entry for the registry of [`driver`](../../driver/README.md) ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)): the name `key-awskms`, in process. It makes the KMS client from the SDK's default configuration (credentials and endpoint are the host's environment) and mounts the handler on an in-memory transport. Its settings (`awskms.EntrySettings`, strict: an unknown key is refused naming it): `purposes` (required: the host's declaration), `aliasPrefix`, `keyIds`, `createKeys` and `region`. It makes no call to KMS at start; the first call that needs a key looks it up. It declares the purposes it was given and no attestation.
