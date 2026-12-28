# 0092. A program opens its sealed keys once, at its start

Status: accepted, 2026-12-28 (the owner's decision). It amends [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) in one point: when a software root counts as sealed to hardware ([below](#a-seal-by-a-service)). Built, in 0.37.0 ([`key/sealed`](../../key/sealed/README.md), [`key/software`](../../key/software/README.md#sealed-keys-and-the-thin-main)). It builds way B of [0083](0083-the-root-of-an-installation-without-a-cloud-key-service.md) and the own block with a locked key of [0082](0082-encryption-that-a-host-does-not-notice.md), for a key service that speaks `atoom.seal.v1alpha1`. No contract changes.

## Context

[`key/software`](../../key/software/README.md) takes opened keys from its host (`Options.Keys`), makes a new one (`NewKey`) and adds a root version (`NextRootVersion`). Who opens them is left to the host. Each host would write the same client, the same waiting and the same checks, and a host that is not written in Go could not do it at all. A key in a readable file, on a disk or in a cluster's store of secrets, stays the only way that works without code.

## Decision

### 1. A library first, and the thin main uses it

| Who | How |
| --- | --- |
| a Go host that links `key/software` | calls the library, passes the keys to `software.New`, clears them |
| a host in another shape | runs `software serve` with a settings file of sealed keys beside it; the main calls the same library and then serves its socket |

The library is a module of its own, `key/sealed`, listed as shared, so that the driver stays without a client of any service. It returns the octets, the `key_id` and the root version of each key, and nothing else of the driver.

It needs the generated client of the seal contract. A library may not require a block, and 0083 (section 3) already chose the way out: **a named exception, for the generated client and never for the block's code.** The same exception covers this module. The check of [`tools/isolation`](../../tools/isolation) names it.

**No Lambda** ([0085](0085-one-program-for-every-installation-shape.md)): `key/software` does not run there, and on AWS a key service does the operation itself. Every other shape works: the program needs a file with a token or a client certificate, a CA file and a way to the service.

### 2. What is sealed, and what the settings say

**One sealed value for each key**, in a file of its own. The octets are those of `software.Key`. The file is not secret and may lie beside the program's settings:

```json
{"version": 1, "algorithm": "ROOT", "purpose": "keys", "scope": "site-1.root",
 "address": ["atoom.key.sealed.v1", "site-1", "root", "ROOT"],
 "envelope": "<base64>"}
```

`purpose` and `scope` are those of the service's seal block. `address` is the context that the value is bound to: the form, the installation, the name of the key, its algorithm. The program sends what the file holds, so that a later layout does not break an old file. Before it sends, it checks that the installation, the name and the algorithm are the ones it expects.

**Each key has a scope of its own.** A service may decide by the caller and the scope alone, and bind the address to the value without judging it. A scope of its own is also a data key of its own, so a job that may open its root cannot open the keys of the server. A scope is 1 to 128 of `A-Z`, `a-z`, `0-9`, `.`, `_` and `-`, so a name in parts is joined with a dot. It never changes afterwards: the sealed value is bound to it.

**The settings of the program** hold what must not lie with the sealed value:

```json
{"installation": "site-1",
 "service": {"address": "seal.example:8443", "caFile": "/etc/example/ca.pem", "tokenFile": "/var/run/token",
             "audience": "seal.example", "purpose": "keys", "maxRequestBytes": 65536},
 "keys": {"root": {"file": "root.sealed.json", "scope": "site-1.root", "keyId": "…", "rootVersion": 1}},
 "maxWait": "0s"}
```

- **`keyId`, and `rootVersion` for a root, are pinned here.** Whoever may seal at the same address can put another key in the file, or an older one. The driver refuses it. Whoever can change the file and the settings together is not noticed.
- **The token** is read from its file again for each try. Its **audience** is this service only, and it lives an hour at most. The audience is set where the token is made and checked by the service. When the settings name it too, the program does not send a token that lacks it, so that a wrong mount never gives the service a token of something else.
- **The connection** is [`socket.DialTLS`](../../socket/dialtls.go): TLS 1.3, the server checked against the CA file (read again while the program runs), and no switch that skips the check. It takes a workload certificate in place of a token as well, where the service takes one.
- **The request has a largest size**, `maxRequestBytes`, 64 KiB unless the settings say more. The library adds up the size when the settings are read and stops with a clear message when it is over. Without this a set that is too large would wait without end: a Connect server answers a message over its limit with `resource_exhausted` before its own code runs, and that code means "later" in section 4.
- **Purpose, scope and audience are in the settings and the file, never in code.**

### 3. A subset of the keys, and one right for each

A process opens **the keys of its own declaration and no other**. An installation has several processes with several declarations. A job that needs one root declares that root alone and opens that alone. The driver's rule stays: every declared purpose needs its key.

**The right to open is given for each key, by the service.** The contract already allows it: `Open` takes up to 64 items, and the block asks its host's rules for **every item**, with the caller, the purpose, the scope and the address. With a scope for each key, the service's rules say who may open which key. Three rights are apart: a server opens, the job that only makes pairs opens its root, and the person who makes and changes keys seals. **Rights for each key need an identity for each process:** a server and a job that share one have the same rights.

**One call for all the keys of a start.** `Open` is all or none: a right that is missing for one key refuses the whole call. That is what a start wants, since a program with half its keys does not serve. The refusal does not say which item failed, so the program's log names all the keys it asked for. More than 64 keys for one process is refused when the settings are read.

### 4. Waiting, and stopping

| What happens | The program |
| --- | --- |
| the service is not reached, TLS fails, the time of the call ends | waits |
| `unavailable` (any reason), `resource_exhausted`, `aborted`, `internal`, `unknown` | waits |
| `unauthenticated`, or the token file is missing or empty | waits: the token is read again, and after a power cut a clock can be wrong |
| `permission_denied`: the value does not open (`open`) or the right is missing (`rule`) | stops |
| any other refusal (`invalid_argument`, `failed_precondition`, `unimplemented`, …) | stops |
| the value opens and is not the expected key: `key_id`, root version, algorithm, form | stops |
| a settings file, sealed file or CA file that cannot be read at the start; a request over the largest size | stops |

- **A service that cannot record a call must refuse it with `unavailable`**, so that the program waits and does not stop. The same answer comes while the service starts and while its rules, its list of callers or the keys that prove a token are not loaded: never `permission_denied`, which stops the start. These are duties of the service.
- **A server waits without end.** After a power cut a start can take hours, until a person unlocks a machine. The tries are 1 second apart at first, then twice as far, up to 30 seconds, with jitter. Each try has 30 seconds.
- **A job sets `maxWait`**, the longest wait, and then ends with status 1. It is shorter than the time that the job may take: 5 minutes for a job that runs each hour. `0` is no end. A stop signal ends a wait in both.
- **The log** says the first failure at once, again when the code or the reason changes, and otherwise every 5 minutes: since when it waits, how many tries, the code and the reason. It never holds a message of the other side, a token or a path of a secret. One line says that the keys are open and how long it took.
- **A start never makes a key.** Not on any path above, and not because a file is missing.

**Health while it waits:** the program is alive and not ready. The library gives its host the state (waiting since when, tries, last code and reason). `software serve` opens its socket at once and answers every call `unavailable`, reason `keys`, the word the network listener already uses for keys that are not there yet. A liveness check that restarts a waiting program gains nothing and must not be tied to readiness.

### 5. Making and changing keys

```sh
software seal-key          --settings FILE --purpose NAME --algorithm ALG --out NEW.sealed.json
software seal-root-version --settings FILE --purpose NAME                  --out NEW.sealed.json
```

- **`seal-key`** makes the key, seals it, writes the file and prints the **public half** (SPKI in PEM) and the `key_id`. A root has no public half: it prints the `key_id` and root version 1. **It never prints or writes the secret.** It needs the right to seal and no right to open.
- **`seal-root-version`** opens the root that the settings name, checks it, adds a version, seals the set and prints the new root version. It needs both rights, so it is run by the person who keeps the keys, never by a running program.
- **A file is never replaced** (`--out` must not exist). The old one is the way back. `--out -` prints the sealed value, which is no secret.
- **Both run at a workstation or as a job,** with an identity that may seal. A service may know only the token of a workload at first: then both run as a job with an identity of its own, and the sealed value is taken from its log.
- **The first `Seal` of a scope makes its data key,** when the rules allow that identity to; `Open` never makes one.
- Both harden the process first, as every command of the main does.

| Change | Order |
| --- | --- |
| a new **root version** | make it; give the new file and the new `rootVersion` to the processes that **decrypt** first, and restart them; then to the one that encrypts. A blob of a version that a process does not have does not open there |
| a new **signing key** | make it under a new file (and a second purpose name, where both must sign for a while); register its public half beside the old one; change the settings and restart; remove the old public half when nothing signed with it is still accepted |
| a new **wrapping key** | where the host has a way to call `Rewrap`: add its public half to the recipients of the seal block, `Rewrap`, then change the settings ([recipients](../../blocks/seal/docs/seal-block.md#removing-a-recipient)). A host without one starts with a new store: what its data keys sealed under the old key is lost, such as every session |
| a new **root** (another `key_id`) | as 0083, section 4: revoke the rings and make new pairs. A host with data keys under a root keeps the old one until the last value is gone |

A program reads its keys at its start only. Every change takes a restart.

### 6. A root in software is symmetric

It is one AES-256 key for each version. **"Encrypt only" and "decrypt only" are what a process declares, and no wall in the key.** The process that may only decrypt holds the same octets as the one that may only encrypt. Who takes over either of them can do both, and can carry the root away with every version.

What does protect:

- **who may open the sealed root** at the service, for each identity, and that the service records each time;
- **hardened processes**, one for each side, and the socket guard before them;
- **who may write the store of blobs**, so that a forged blob has nowhere to go;
- **the published public keys**: a pair that a thief makes under the root has a `kid` that nobody trusts. This does not help against a thief who also reads the blobs, opens the real pairs and signs with them.

Where the two sides must be apart by force, the root does not come to the program: a key service does `Encrypt` and `Decrypt` itself (KMS, or way A of 0083).

### 7. Memory

- **The host hardens first** (`common/harden`, [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md), [0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)): before the first call to the service. The library does not harden, because only a main does.
- **The library clears what it holds:** the plaintexts of the answer after they are copied, and the host clears the octets after `software.New`. Nothing is printed, logged or put in an error.
- **This is best effort, and no more.** The answer of the service passes through buffers of TLS, HTTP and Protobuf, some of them pooled, that nobody clears. Go may move and copy memory. The parsed keys and the root versions stay in memory as long as the program runs. Hardening is what keeps them out of dumps, debuggers and swap.

### 8. Moving from readable key files

**A key that lay in a readable file is replaced, not sealed:** a copy of the file may exist, in a backup too.

1. Make new sealed keys beside the old files, which stay in use.
2. Register the new public halves beside the old ones. For a wrapping key, add the new recipient and `Rewrap`, or start with a new store (section 5).
3. Switch the settings from the state directory to the sealed keys, and restart. A driver takes one source, never both. A new root cannot open the old blobs, so the pairs are made new (0083, section 4).
4. Wait until a backup of the service holds the new data keys: after a restore of an older backup, nothing that was sealed under them opens. Then, when the way back is no longer needed, delete the files and remove the old public halves. Take out of the recipients the old wrapping key.

## Numbers for the service

**Keys for one start:** one for each purpose that the process declares, at most 64, all in one `Open`. A server makes one call for each start of each copy. A job makes one for each run.

**Bytes of each key,** measured with Go's `crypto/x509` (PKCS#8 DER) and worked out from the file form of the root ([`root.go`](../../key/software/internal/keystore/root.go): a line of 35 octets and 36 for each version). The envelope adds 34.

| Key | Plaintext | Envelope |
| --- | --- | --- |
| P-256 (`ES256`) | 138 | 172 |
| P-384 (`ES384`, `ECDH-P384`) | 185 | 219 |
| RSA-2048 (`RS256`) | 1216 to 1218 | 1250 to 1252 |
| RSA-3072 (no algorithm of the port today) | 1792 to 1794 | 1826 to 1828 |
| root set, 1 version | 71 | 105 |
| root set, 10 versions | 395 | 429 |
| root set, 1000 versions (the most) | 36035 | 36069 |

A request also carries the address of each item, under 200 octets with names of ordinary length. A usual start is a few kilobytes each way. The largest possible one, 64 roots of 1000 versions, is about 2.3 MB. One root of 1000 versions fits in the default of 64 KiB.

## Consequences

- A host in Go gets this by one call, and any other host by running the program. Nobody writes the waiting and the checks again.
- **The service is needed at every start.** A program that runs needs it no more. A service that is away stops new copies and restarts, not the running ones.
- A service whose seal block holds these keys must not need them itself, or each waits for the other (0083).
- **Whoever can open a backup of the service's data keys** and has the sealed files can open the keys. A recovery key of the service is such a way.
- **A restore of the service from an older backup loses the data keys made since.** What was sealed under them never opens again, so the old way stays until a backup holds the new ones (section 8).
- A stop on a refusal means that a supervisor starts the program again, and it asks again. The supervisor's own delay bounds the calls, and the refusal stays in the log.
- 0083 said "the software root" for this. A root that lies sealed and comes from the host is a **sealed root**: it needs no `LabRoot`, and it is not a lab root.

## A seal by a service

[0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) allows a software root on a production host when its key set is sealed to hardware. **A seal by a key service counts when the service's own key, the one that wraps, is in hardware.** (The owner's decision, 2026-12-28.)

- **The rule asks for the hardware and not for the service.** The same service can run with a wrapping key in software, on a test host, and a seal by that one does not count.
- **The library cannot see it.** The contract of the service does not say where its key is, so the deployment checks it.
- **The cost:** the service is trusted as well as the hardware. Whoever may ask it to open gets the keys while that right lasts.
- **Anchor purposes stay as they are:** they never take a wrapped key, whoever sealed it.

## To be tried

The tests of the module run every row of the table in section 4 and an hour of waiting against a stand-in service with a fake clock. [`tools/interop`](../../tools/interop) runs a real seal block on the loopback: the service away and then there, a right missing among several, the service locked, a token from the future, the limit of the listener and of the program, a new root version in both orders, and the move from readable files and the way back with the built program. Still to be tried:

- A real wait of hours against a service, and the log and the state over it.
- A certificate with a wrong clock, as after a power cut.
- The rows of section 4 that the runs with a real block did not reach.
- The move of section 8 on a test host, with the public halves registered, the recipients and `Rewrap`, and the wait for a backup.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Each host writes its own client | no new module | the same waiting and the same checks written several times, and a host in another language has nothing |
| A separate program that writes the opened keys to a memory file system | the driver does not change | the keys lie in files again, readable by whoever reads the volume |
| One sealed value with all keys of an installation | one item, one file | the right to open would be one for all, and a job would hold keys it does not need |
| One call for each key | the log says which key was refused | several calls and several records for one start, and a start with half its keys is of no use |
| A new call of the contract for keys | the service could know what a key is | `Open` with rules for each item does it, and [0079](0079-the-key-and-seal-contracts-do-not-break.md) keeps the contract |
| The program keeps the opened keys in a cache for the next start | it starts while the service is away | a key at rest again, on the machine that the seal was to protect |
| Make a key when none is there | an installation starts by itself | a lost store would be answered by new keys that open nothing, and nobody would notice |
| Stop when the service is away | a simple rule | after a power cut every program would have to be started by hand |
