# key/sealed

A program opens its sealed keys once, at its start ([record 0092](../../docs/decisions/0092-a-program-opens-its-sealed-keys-once-at-its-start.md)). Each key lies sealed in a file of its own, so no key lies readable on a disk. A key service that speaks `atoom.seal.v1alpha1` ([the seal block](../../blocks/seal/docs/seal-block.md)) opens them in one call, and the program holds them in memory.

| | |
| --- | --- |
| Go module | `atoom.id/key/sealed` (requires the port, the common types, `socket`, `strictjson` and the generated client of the seal contract: the [named exception](../../docs/architecture.md#dependency-rules), never the block's code; no key driver) |
| Library | package `sealed`: `New(Options)`, `Opener.Open(ctx)`, `Opener.State()`, `Keys.Clear()`; `NewSealer(settingsFile)` and `Sealer.Seal(ctx, name, algorithm, octets)`, the step that makes a sealed file |
| Program | `software serve --settings FILE`, `software seal-key` and `software seal-root-version` of [key/software](../software/README.md) |
| Where it runs | every [installation shape](../../docs/installation-shapes.md) but AWS Lambda: `key/software` does not start there, and on AWS a key service does the operation itself. A program needs a token file or a client certificate, a CA file and a way to the service |

## In a Go host

The whole host is in [the example](../software/example_sealed_test.go). The library knows no driver, so the host says what an opened value is:

```go
opener, err := sealed.New(sealed.Options{Settings: path, Purposes: declaration, Identify: software.Identify})
// err: a setting or a sealed file is wrong. Stop.
opened, err := opener.Open(ctx) // waits while the service is away
// err: a refusal, another key than expected, or ctx ended. Stop.
// ... hand opened[name].Octets, .KeyID and .RootVersion to the driver, then:
opened.Clear()
```

`New` reads the files and checks all that can be checked before anything is sent. `Open` asks for all keys in one call and returns all of them or none. A process gets the keys of its own declaration and no other; entries of the settings that it does not declare are not read further.

The host hardens its process before the first call ([`common/harden`](../../common/harden/doc.go), [record 0049](../../docs/decisions/0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md)). The library does not: only a main does. The library clears what it holds, and the host clears the octets after its driver has its copy. This is best effort: the answer of the service passed through buffers of TLS, HTTP and Protobuf that nobody clears, and Go may move and copy memory.

## The settings file

```json
{
  "installation": "site-1",
  "service": {
    "address": "seal.example:8443", "serverName": "", "caFile": "ca.pem", "tokenFile": "/var/run/token",
    "audience": "seal.example", "purpose": "keys", "maxRequestBytes": 65536
  },
  "keys": {
    "root": { "file": "root.sealed.json", "scope": "site-1.root", "keyId": "…", "rootVersion": 1 }
  },
  "maxWait": "0s"
}
```

It is read strictly, with [`strictjson`](../../strictjson/README.md), as the declaration of purposes is: no member twice, every member spelt exactly and known. A relative path starts at the directory of the settings file.

| Member | Meaning |
| --- | --- |
| `installation` | the second part of every address. A sealed file of another installation is refused |
| `service.address` | `host:port`. The connection is [`socket.DialTLS`](../../socket/dialtls.go): TLS 1.3, the server checked against `caFile`, no switch that skips the check |
| `service.serverName` | the name the certificate must have, when it is not the host of `address` |
| `service.tokenFile` | a token, read again at each try. Or, or besides, `certFile` and `keyFile`, a client certificate |
| `service.audience` | when set, a token that does not name it is not sent |
| `service.purpose` | the purpose of the seal block |
| `service.maxRequestBytes` | the largest request, 65536 unless set. A set of keys over it is refused when the settings are read |
| `keys.NAME` | `file`, `scope` (of its own for each key), `keyId`, and `rootVersion` for a root. `keyId` and `rootVersion` are pinned here, apart from the sealed file |
| `maxWait` | the longest wait of a job, such as `5m`; `0s` or absent is no end |

## The sealed file

```json
{"version": 1, "algorithm": "ROOT", "purpose": "keys", "scope": "site-1.root",
 "address": ["atoom.key.sealed.v1", "site-1", "root", "ROOT"], "envelope": "<base64>"}
```

It is not secret. `address` is the context that the value is bound to: the form, the installation, the name of the key and its algorithm. Before it sends, the program checks the version, the installation, the name, the algorithm, the scope and the purpose.

## Waiting, and stopping

| What happens | The program | Reason in the state and the log |
| --- | --- | --- |
| the service is not reached, TLS fails, the time of a call ends | waits | `unreachable`, `tls`, `timeout` |
| `unavailable`, `resource_exhausted`, `aborted`, `internal`, `unknown` | waits | the service's word, if it sent one |
| `unauthenticated`, a token file that is missing or empty, a token without the audience | waits | `token`, `token_file`, `token_audience` |
| `permission_denied` | stops | `open`, `rule` |
| any other refusal | stops | the service's word, if it sent one |
| the value opens and is not the expected key | stops | `form`, `key_id`, `root_version` |
| a settings, sealed or CA file that cannot be read; a request over the largest size | stops, in `New` | |

The first wait is 1 second, then twice as long each time, up to 30 seconds, less a jitter of up to a fifth. Each call has 30 seconds. `Open` ends when `ctx` ends, and with `ErrMaxWait` after `maxWait`. It leaves no goroutine or timer behind. A start never makes a key.

**The state** (`Opener.State()`), for a health page: `Open`, `Since`, `Tries`, `Code`, `Reason`. A program that is not open is alive and not ready. A liveness check that restarts it gains nothing.

**The log** says the first failure at once, again when the code or the reason changes, and otherwise every 5 minutes, and one line when the keys are open. No line and no error holds a message of the other side, a token, a path or an octet of a key.

## Making a sealed file

`NewSealer` reads the same settings and needs the entry's `scope` alone. `Seal` makes one call, does not wait, and returns the content of the file. It needs the right to seal and no right to open. Use the commands of the [thin main of key/software](../software/README.md#sealed-keys-and-the-thin-main), which never print or write the secret and never replace a file.

## Tests

`just test` runs them: the rows of the table above against a stand-in service over TLS with a fake clock. The same calls against a real seal block, with its rules, are in [`tools/interop`](../../tools/interop).
