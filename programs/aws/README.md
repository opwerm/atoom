# atoom-aws

The AWS drivers of atoom in one program ([record 0072](../../docs/decisions/0072-the-aws-drivers-are-one-program.md)). Each entry of its
configuration is an **instance**: one driver, on its own UNIX socket or network listener. A driver that is not listed does not run.

| Driver | Port | Settings |
| --- | --- | --- |
| [`key-awskms`](../../key/awskms/README.md) | key | `purposes` (file, required), `aliasPrefix`, `createKeys` |
| [`store-dynamodb`](../../store/dynamodb/README.md) | store | `table`, `allowRestore`, `createTable` |
| [`source-appconfig`](../../source/appconfig/README.md) | source | `application`, `environment` (required), `profiles`, `pollInterval` |
| [`source-ssm`](../../source/ssm/README.md) | source | `path`, `parameters` |
| [`blob-s3`](../../blob/s3/README.md) | blob | `bucket` (required), `prefix`, `pointers`, `pathStyle`, `sseKmsKeyId` |
| [`transport-sqs`](../../transport/sqs/README.md) | transport | `queueUrl` (required), `emitter`, `messageGroup`, `waitTime`, `visibilityTimeout` |

## Commands

```sh
atoom-aws serve --config FILE
atoom-aws check --config FILE          # reads the file, calls nothing
atoom-aws ready --config FILE          # connects to every listener: 0 or 1
atoom-aws probe --config FILE --instance NAME [--name DOCUMENT]   # asks AWS: a table, a parameter, a configuration
atoom-aws create-table --config FILE --instance NAME
atoom-aws version
```

The exit status is 0 on success, 1 on a failure, 2 on a usage error or a refused configuration, 3 when `probe` finds a document that
cannot be served, and 70 when swap appears under a process that holds key material.

## The configuration

```json
{
  "drivers": [
    {"name": "items", "driver": "store-dynamodb", "socket": "/run/app/items.sock", "allowUids": [1001],
     "region": "eu-west-1", "settings": {"table": "items"}},
    {"name": "reports", "driver": "blob-s3", "socket": "/run/app/reports.sock", "settings": {"bucket": "example-reports"}},
    {"name": "uploads", "driver": "blob-s3", "socket": "/run/app/uploads.sock", "settings": {"bucket": "example-uploads"},
     "assumeRole": "arn:aws:iam::111111111111:role/example-uploads"}
  ]
}
```

One JSON object, read strictly: an unknown member, a member twice, another spelling, a `null` or a value of the wrong type stops the
start.

| Member of an instance | Meaning |
| --- | --- |
| `name` | unique; in the log lines of the instance. Lower-case letters, digits and `-` |
| `driver` | one of the table above |
| `socket` | the absolute path of the UNIX socket, with `allowUids`, `allowAnyUid`, `socketGid`, `socketMode` ([socket guard](../../docs/socket-guard.md)) |
| `listen` | the network listener, in place of `socket` (below) |
| `region`, `endpoint` | of the driver's AWS service; without them the SDK's default chain |
| `assumeRole` | a role the instance assumes with the process's own credentials |
| `settings` | the driver's, as in the table |

No credential goes into the file. `AWS_ENDPOINT_URL_<SERVICE>` and the other variables of the SDK work as for any program.

The network listener ([record 0027](../../docs/decisions/0027-a-network-listener-with-tls-and-workload-identity.md)) takes TLS 1.3 and
admits the workloads it names:

```json
"listen": {"address": ":8443", "tlsCert": "/tls/tls.crt", "tlsKey": "/tls/tls.key",
           "tokenIssuer": "https://issuer.example", "tokenAudience": "atoom-keys", "allow": ["sa:example-ns/example-app"]}
```

Also `tokenJwksUrl`, `tokenJwksCa`, `tokenJwksBearerFile`, `tokenMaxLifetime`; or `spiffeTrustDomain`, `spiffeCluster` and
`spiffeBundle` in place of the token members. The caller uses `socket.DialTLS` (Go) or `dial_tls` (Rust). `check` reads the CA and
bundle files that the listener names, and not the certificate and its key, which `serve` reads.

## Start, stop, and what stops what

`serve` reads and checks the whole file, hardens the process if a key instance needs it, makes every driver, binds every listener, and
only then serves. Any failure ends the program, and a listener that fails later ends it too: a supervisor starts it again. A failure of
an AWS service is a refusal of that call and stops nothing.

## Keys, and who runs together

One process has no walls inside: its drivers share memory, user and base identity. Run separate processes, with separate identities,
when permissions or callers differ in trust. A key driver beside any other driver is refused unless the file says
`"keysWithOtherDrivers": true`. A key that decrypts, encrypts or agrees hardens the whole process
([record 0055](../../docs/decisions/0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)): where the memory cannot be kept out
of swap, nothing starts, and the unit or pod needs an unlimited `RLIMIT_MEMLOCK` or `CAP_IPC_LOCK` on a host with swap.

## Add a driver

One library and one entry:

1. The library is a module of its own, `<port>/<driver>`, like the others: `Options`, `New`, `Handler`.
2. Give it a `settings.go`: a `Settings` struct whose json tags are its keys, `Check() error` that calls nothing and makes no client, and
   `Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error)`.
3. Add its entry to `drivers` in [drivers.go](drivers.go): `load` decodes and checks, and says how to open it. Set `key` for a driver that
   serves keys, `material` for one that carries key material, `readMax` for large messages, `probe` and `createTable` if it has them.
4. Add it to `go.mod` here, a row to the table above, and a test of its refusals.
