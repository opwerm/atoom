# key/software

The software key driver of atoom: the [key port](../README.md) over keys held in files, one PKCS#8 file for each purpose that the host declares, in a state directory that only the driver's user can reach.

| | |
| --- | --- |
| Go module | `atoom.id/key/software` (requires the port, the common types, and the kit for its tests; no other driver) |
| Library | package `software`: `New(Options)` (with `Options.Purposes`, the host's declaration, and `Options.LabRoot`, the lab root) returns a `Service`; `Service.Handler()` is the Connect handler to mount in-process or on a server; `Run(ctx, opts, host)` serves it on a server the host provides; `Check(dir, purposes)`, `CheckOptions(opts)`; `AddRootVersion(dir, purposes, name)` makes or rotates a lab root; `Options.Keys` with `NewKey` and `NextRootVersion`: keys that the host keeps sealed |
| Thin main | `cmd/software`: `software serve --socket PATH --state-dir DIR --purposes FILE [--lab-root]` (a socket of mode 0600 that admits this process's uid), `software serve --socket PATH --settings FILE --purposes FILE`, `software check --state-dir DIR --purposes FILE [--lab-root]`, `software root-version --state-dir DIR --purposes FILE --purpose NAME`, `software seal-key` and `software seal-root-version` ([sealed keys](#sealed-keys-and-the-thin-main)), `software version` |
| Guard flags | `--allow-uid UID` (repeatable; without it only this process's uid may call), `--allow-any-uid`, `--socket-gid GID`, `--socket-mode MODE`: the [socket guard](../../docs/socket-guard.md) |
| Documentation | [docs/](docs/): [the software store](docs/software-store.md), [a key in a file](docs/a-key-in-a-file.md), [research](docs/research) |
| Where it came from | [provenance](../../docs/provenance.md#key-software) |

A software key can be read by anyone who can read its volume. That is the accepted risk of a local installation, a CI run or a smoke installation: the volume is the boundary, so the driver adds no passphrase, no import and no export of its own; a host that wants a key locked with a passphrase uses the package [`lockedfile`](#a-key-in-a-file-that-only-a-passphrase-opens) and gives the opened key to the driver. It supports `ES384`, `ES256`, `RS256` and `ECDH-P384` for any purpose the host declares, and does not attest. With its lab root on it also serves `ROOT` (below).

## Keys that the host keeps sealed

With `Options.Keys` the driver takes the keys themselves and no directory, so no key lies readable on a disk. The host keeps each key sealed, by a key service, a card or a TPM, and opens it once at its start ([record 0082](../../docs/decisions/0082-encryption-that-a-host-does-not-notice.md), section 1; [record 0083](../../docs/decisions/0083-the-root-of-an-installation-without-a-cloud-key-service.md), way B). For a key service that speaks `atoom.seal.v1alpha1`, the library [`key/sealed`](../sealed/README.md) does the call, the waiting and the checks ([record 0092](../../docs/decisions/0092-a-program-opens-its-sealed-keys-once-at-its-start.md)), and [the example](example_sealed_test.go) is such a host. `Identify(algorithm, octets)` says what opened octets are.

```go
// Once, in a step of its own:
k, err := software.NewKey(purpose.ECDHP384)
// seal k.Octets and store the result; put k.KeyID in the settings; clear(k.Octets)

// At each start: open the sealed octets, then
svc, err := software.New(software.Options{Purposes: declaration, Keys: map[string]software.Key{
	"wrap": {Octets: opened, KeyID: settings.WrapKeyID},
}})
clear(opened)
```

- **The driver makes no key here.** Every declared purpose needs its key, or the start is refused. So a store of sealed keys that was lost is not replaced by new keys that open nothing.
- **It takes only the key that the host expects.** `KeyID` is the `key_id` that the port returns, and for a root `RootVersion` is its newest version. An older key put back in the place of the new one is refused. Keep both apart from the sealed octets: whoever can change the two together is not noticed.
- **A root works too,** and needs no `LabRoot`. `NextRootVersion` gives the set with one version more, to seal in the place of the old one. The rules of record 0049 for a process that holds a root stay the host's.
- **The key service is away at a start:** the host waits, is not ready, and asks again. A refusal of the service is not "away": the host stops and says so. The driver sees neither.
- **The keys are in the memory of the process** as long as it runs, and Go does not wipe them. The host hardens itself first ([`common/harden`](../../common/harden/doc.go)).
- **A key that ever lay in a readable file is better replaced than sealed:** a copy of the file may exist.

The octets are those of the files in a state directory. The registry entry has no such option: it takes its settings from a file, which is no place for an open key. The thin main takes a file of [settings for sealed keys](#sealed-keys-and-the-thin-main), which holds no key.

## A key in a file that only a passphrase opens

Package [`lockedfile`](lockedfile/lockedfile.go) keeps one key in a file that a passphrase locks ([record 0102](../../docs/decisions/0102-a-key-in-a-file-that-a-passphrase-locks.md)). It is for the host's own process; no socket and no thin main has it. Only a program that imports it links age.

```go
// Every call zeroes the slice that it gets, so each call gets its own copy.
defer clear(passphrase)

// Once.
k, err := lockedfile.Create(path, purpose.ES384, slices.Clone(passphrase), lockedfile.Options{})
// keep k.KeyID in the settings, apart from the file; clear(k.Octets)
// (with errors.Is(err, lockedfile.ErrNotSynced) the file is there: keep k.KeyID too)

// Once, before you rely on the key: Create does not read the file back.
k, err = lockedfile.Open(path, purpose.ES384, k.KeyID, slices.Clone(passphrase), lockedfile.Options{})

// At each later start, with the key id from your settings:
k, err = lockedfile.Open(path, purpose.ES384, settings.KeyID, slices.Clone(passphrase), lockedfile.Options{})
// give k to Options.Keys, then clear(k.Octets)
```

- **The directory must not be writable by others.** Whoever can write it can remove the file or put another in its place.
- **One slice, one call.** `Create` and `Open` copy the slice and zero it at once. A second use is refused (`ErrForm`), and two calls must not share a slice at the same time.
- **The passphrase** of a new file has no control character, no line end among them (`ErrForm`): cut the newline off what you read from a terminal or a file. `Open` takes a passphrase with control characters, for a file that another age program made; only a slice of zeros is refused.
- **`ErrNotSynced`** comes with the key: the file is written and opens, but its directory could not be synced, so it may not survive a power cut. A file system without hard links cannot hold the file: `Create` fails and leaves nothing.
- **A copy of the file can be guessed at for ever.** There is no lock-out and no delay. Only the passphrase and the scrypt cost stand in the way, and 15 characters of common words are still weak.
- **The file is an age file.** Plain `age -d` opens it with the passphrase and writes the private key (PKCS#8, DER) in the open to where you send it. Keep the `key_id` beside your settings: `Open` needs it.
- **One key, one file, never changed.** A new key is a new file. The file holds no algorithm: the host names it, and a P-384 key opens as `ES384` and as `ECDH-P384`. A root key set is refused.
- **Memory:** one call at cost 18, 19 or 20 takes 256 MiB, 512 MiB or 1 GiB. [Times measured](docs/a-key-in-a-file.md#time-and-memory).
- **A process that locks its memory** (`common/harden`, path `mlocked`) with a finite `RLIMIT_MEMLOCK` gets `ErrMemory` when scrypt and 128 MiB of room for the Go heap do not fit under the limit. It is a check before the step, not a promise: other work may take the memory meanwhile. Memory that an earlier call left to the Go heap counts as used, so a host that opens twice sizes the limit for two. A memory limit of a cgroup is not checked, and neither is a process that has `CAP_IPC_LOCK` only inside a user namespace.
- **What is not wiped:** copies of the passphrase (age takes a string, and nobody wipes what age and scrypt copy), and the private keys that Go parses from the octets, in the package and in the driver.
- **No cancel.** scrypt cannot be stopped once it runs.

## The lab root: development and lab hosts only

`--lab-root` (`Options.LabRoot`, the entry setting `labRoot`) turns on the root layer of the port ([the root layer](../docs/key-port.md#the-root-layer)) over a root key set in a file of the state directory: driver (b) of [record 0048](../../docs/decisions/0048-a-root-layer-encrypt-and-decrypt-with-an-encryption-context.md). It exists so that a host on the software key socket can run a consumer of the root layer (a minter and a server of wrapped keys, the seal and token blocks) and so that the kit's root cases run in CI without a key service. It is off by default: without it a `ROOT` purpose refuses the start and the four calls answer `unimplemented`, as before.

**It is for development and lab hosts only** ([record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md), "Where each root runs"). The root key set is a file, as copyable as any key file of this driver: whoever can read the state directory can open every blob of the root. Nothing seals it to hardware, so it makes no non-extractable claim and `Capabilities` says nothing of the kind. A host that issues production tokens never turns it on, and a host that must not use it does not mount it (record 0021: the driver knows no deployment shape and refuses none by name). It is a wrapped-key source, so no anchor purpose may take it (record 0049's hard rule, which the blocks enforce when a purpose is declared). The thin main hardens its process before it reads the key set (record 0049); a host that links the library calls `common/harden` itself.

- **What it takes to turn it on.** Three separate acts, none of them a default and none an environment variable: the host passes the option (`--lab-root`, `Options.LabRoot` or `labRoot`), declares a `ROOT` purpose, and runs `root-version` to make the root. Without the option a `ROOT` purpose refuses the start, and so does a state directory that holds a root key set. With it the driver warns at every start. Nothing stops a host that passes all three on a production machine: that is the host's rule to keep (record 0021).
- **Making and rotating the root.** A driver never makes a root. `software root-version --state-dir DIR --purposes FILE --purpose NAME` (`software.AddRootVersion`) makes the root key set of a `ROOT` purpose of the declaration with its version 1, or adds the next version, and prints it. A running driver serves the set it read at its start: a new version is used for new blobs from the next start, and every older version keeps opening its blobs. The `key_id` of a root is the same across its versions.
- **The minter and the server.** Two processes over the same state directory, one started with the root declared `encrypt` only, the other `decrypt` only, are the split of record 0049; a host that serves the library on one socket of its own makes the same split with a per-procedure rule of the socket guard (record 0018; the thin main's guard flags admit callers by uid only).
- **A server with data keys under the root** ([record 0099](../../docs/decisions/0099-data-keys-under-the-root.md)) is a root declared `data_key` and `decrypt`: the driver serves it `GenerateDataKey` and `Decrypt`, and refuses `Encrypt` and the key pair call (`purpose`). The same root may carry the signing pairs under its own purpose.
- **The details** (the file, the blob, the subkey and what it refuses) are in [the software store](docs/software-store.md#the-lab-root). The answers carry no `store_request_id`: the driver calls no key service.

## In process

```go
svc, err := software.New(software.Options{StateDir: "/var/lib/keys", Purposes: []purpose.Declaration{
	{Name: "client-assertion", Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}},
}})
if err != nil { /* a *software.Problems error names what the driver refuses (the state directory, the key file of a purpose), never a path; the log has the paths */ }
mux := http.NewServeMux()
mux.Handle(svc.Handler()) // or mount it on an in-memory transport
client := keyv1alpha1connect.NewKeyStoreServiceClient(httpClient, baseURL)
```

## The purposes are the host's

The driver holds a key for the purposes in `Options.Purposes` and for no other name: a name, an algorithm and the operations allowed ([the declaration](../docs/key-port.md#the-declaration-of-purposes)). The thin main reads the same list as the JSON file of `--purposes`. A host that wants the reference set of a key service passes `purpose.Reference()`.

## Where it runs is the host's choice

The driver knows nothing of the installation it runs in: it has no environment, no production floor and no warning for one ([record 0021](../../docs/decisions/0021-drivers-know-no-deployment-shapes.md)). Whether keys in files are acceptable somewhere is a policy of the host, and a host that must not use them there does not mount this driver there; the choice and its risk are the host's.

## What stays in the host

The names of the callers (the registry that says which uid is which actor), the call graph, the command line of a larger system and its logging of callers. `Options.Caller` names the caller in the journal line of a refusal when the host knows it.

## The thin main

`software serve` serves the library on a UNIX socket over HTTP/1.1 and HTTP/2 without TLS, behind the [socket guard](../../docs/socket-guard.md): the socket is mode 0600 and admits the uid of the process by default; `--allow-uid UID` (repeatable) names the callers instead, `--allow-any-uid` leaves the file mode as the only guard, `--socket-gid GID` and `--socket-mode MODE` set the group and the mode, and a caller outside the set is refused with the reason `caller`. It stops cleanly on `SIGTERM`. `just conformance` runs the kit against it through the socket.

**It hardens its process first** ([`common/harden`](../../common/harden/doc.go), [record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)), for every command but `version`, and exits with status 1 when a step fails, so the thin main runs on Linux only and is released for Linux only. Its memory step needs `RLIMIT_MEMLOCK` unlimited (`LimitMEMLOCK=infinity` in a systemd unit, no capability needed) or `CAP_IPC_LOCK`; without either it accepts a host with no swap, which it reads from `/proc/swaps` and `/proc/meminfo`, or a cgroup v2 that cannot swap, read from `/proc/self/cgroup`, `/proc/self/mountinfo` and the cgroup's `memory.swap.*` files. A sandbox that hides those files (systemd's `ProcSubset=pid` hides the first two) leaves only the lock. When the watcher of a path without the lock finds swap, the main stops serving and exits with status 70. **On AWS Lambda it does not start,** and there is no Lambda zip of it ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)): `prctl(PR_SET_DUMPABLE, 0)` answers `EPERM` there ([`common/harden`](../../common/harden/doc.go), measured on 2026-12-25 with another program).

## Sealed keys and the thin main

A host in another language runs `software serve --settings FILE` in the place of `--state-dir`, with the [settings and sealed files](../sealed/README.md#the-settings-file) beside it ([record 0092](../../docs/decisions/0092-a-program-opens-its-sealed-keys-once-at-its-start.md)). `--lab-root` does not go with it: a sealed root needs none.

- **The socket is there at once** and answers every call `unavailable`, reason `keys`, until the keys are open. A liveness check that restarts a waiting program gains nothing.
- **It waits or stops** as [the table](../sealed/README.md#waiting-and-stopping) says. A refusal, or the longest wait (`maxWait`), ends it with status 1; a stop signal ends it with status 0.

```sh
software seal-key          --settings FILE --purpose NAME --algorithm ALG --out NEW.sealed.json
software seal-root-version --settings FILE --purpose NAME                  --out NEW.sealed.json
```

- **`seal-key`** makes a key of `ES256`, `ES384`, `RS256`, `ECDH-P384` or `ROOT`, seals it, writes the file and prints the `key_id` and the public half (SPKI in PEM), or for a root its root version. **It never prints or writes the secret.** It needs the right to seal alone. The settings need the `scope` of the key's entry; put the printed `key_id` (and `rootVersion`) there before the next start.
- **`seal-root-version`** opens the root that the settings name, checks it, adds a version and seals the set. It needs the rights to open and to seal, so a person who keeps the keys runs it.
- **A file is never replaced:** `--out` must not exist, and the old file is the way back. `--out -` prints the sealed value, which is not secret, on the standard output, and the rest on the standard error.
- The order of a change, and how to move from readable key files, are in record 0092, sections 5 and 8.

## Binding by name

`software.Entry()` is the driver's entry for the registry of [`driver`](../../driver/README.md) ([record 0037](../../docs/decisions/0037-driver-selection-and-registration.md)): the name `key-software`, in process. Its settings (`software.EntrySettings`, strict: an unknown key is refused naming it): `stateDir` and `purposes`, both required, and `labRoot` (the lab root, off when absent; development and lab hosts only). A host that requires purposes of the binding (`driver.Require{Purposes: ...}`) is refused at start when the driver does not hold one of them; a host that reaches the thin main over a socket binds it with `driver.Socket` and the same requirement.
