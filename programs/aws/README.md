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
| [`largefile-s3`](../../largefile/s3/README.md) | largefile | `bucket` (required), `prefix`, `pathStyle`, `sseKmsKeyId`, `maxFileBytes`, `maxUploadBytes`, `pieces` ([uploads in pieces](../../largefile/s3/README.md#in-pieces); on by default, off with `unversioned`), `allowDelete` (a UNIX socket only: [deleting](../../largefile/s3/README.md#deleting)), `unversioned` (the store keeps no versions; off by default), `uploadIdle`, `uploadMax`, `downloadIdle` |
| [`transport-sqs`](../../transport/sqs/README.md) | transport | `queueUrl` (required), `emitter` (required: the name the consumer knows this sender by), `messageGroup`, `waitTime`, `visibilityTimeout` |

## Commands

```sh
atoom-aws serve --config FILE [--allow-memory-read-by-same-user]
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
| `region` | of the driver's AWS service; without it the SDK's default chain |
| `endpoint` | where the driver's AWS service is, when it is not the region's own (below) |
| `stsEndpoint` | where STS is, when it is not the SDK's own address (below); `https`, or `http` for this machine |
| `assumeRole` | a role the instance assumes with the process's own credentials. The session is `atoom-aws-<name>`, so the name is at most 54 characters |
| `externalId` | the external id that the role's trust policy asks for; only with `assumeRole` |
| `settings` | the driver's, as in the table |

No credential goes into the file. The other variables of the SDK work as for any program, but **the endpoint of a driver's service
is named by the file alone**:

- with `endpoint`, the instance calls it, whatever `AWS_ENDPOINT_URL_<SERVICE>`, `AWS_ENDPOINT_URL` or a `services` section of the
  SDK's shared config says;
- without it, an override from one of those is refused at start (status 2) and the message names it. Set `endpoint`, or take the
  override away.

An endpoint is `https://`. `http://` is taken only for this machine (`localhost`, `127.0.0.0/8`, `::1`): the calls carry signed
requests, and some carry key material.

**STS is held to the same rule.** It is called for `assumeRole`, and by the SDK itself for a web identity or a profile with a role.
Then an override of its endpoint (`AWS_ENDPOINT_URL_STS`, `AWS_ENDPOINT_URL`, `sts` in a `services` section) without `stsEndpoint`
is refused at start; with `stsEndpoint` every call of STS goes there.

Two listeners of one file never have the same `tokenIssuer` and `tokenAudience`: a token made for one would be accepted by the
other. Give each instance an audience of its own.

The network listener ([record 0027](../../docs/decisions/0027-a-network-listener-with-tls-and-workload-identity.md)) takes TLS 1.3 and
admits the workloads it names:

```json
"listen": {"address": ":8443", "tlsCert": "/tls/tls.crt", "tlsKey": "/tls/tls.key",
           "tokenIssuer": "https://issuer.example", "tokenAudience": "atoom-keys", "allow": ["sa:example-ns/example-app"]}
```

A listener may also set `maxUnaccepted` (a positive number, 64) and `acceptTimeout` (a positive duration, `10s`): how many
connections with no accepted call it has at once, and how long each may stay so ([how to choose them](../../docs/socket-guard.md#the-limits-of-a-connection)).
They are members of one listener, because the program has no flags for a listener.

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

## On your own server

The `.deb` and `.rpm` install a template unit, `atoom-aws@.service`, and enable and start nothing ([packages](../../docs/packages.md#the-package-of-atoom-aws), with an Ansible example). One process runs for each enabled instance:

```sh
cp /usr/share/doc/atoom-aws/examples/data.json /etc/atoom/aws/data.json   # then edit; no secret goes in, and it must be readable by all
atoom-aws check --config /etc/atoom/aws/data.json
systemctl enable --now atoom-aws@data
atoom-aws ready --config /etc/atoom/aws/data.json
```

Each instance runs as a user of its own, `atoom-aws-NAME`, made at start (`DynamicUser=yes`, `User=atoom-aws-%i`), so one instance can neither open another's socket nor read its credentials. **`NAME` is at most 21 lower-case letters, digits and `-`**, because systemd takes a user name of 31 characters at most; a longer one fails at start with systemd's own message, and `atoom-aws check` says it for a file in `/etc/atoom/aws/`. **An Ansible `validate:` runs on a temporary path, so it does not check the name**: keep the name short in the playbook. The unit also has a runtime directory `/run/atoom/aws-NAME` for the sockets, `LimitMEMLOCK=infinity` (a key instance) and the usual sandboxing. Without `/etc/atoom/aws/NAME.json` the instance is skipped.

A start that fails is tried again without an end, with pauses that grow from 5 seconds to 5 minutes, so the service comes back by itself after a long outage of AWS. systemd before 254 (Amazon Linux 2023 has 252) ignores `RestartSteps=` and `RestartMaxDelaySec=` with a warning and tries every 5 seconds, which is harmless. A refused configuration (status 2) fails once and is not tried again.

**The login to AWS.** On an EC2 instance with a role nothing is needed: the SDK reads it. Every instance then has the same role, so give the role only the right to assume others and set `assumeRole` per instance, or accept that the units do not separate rights. Elsewhere, give each instance its own credentials through systemd, readable by that unit alone:

```ini
# /etc/systemd/system/atoom-aws@data.service.d/credentials.conf
[Service]
LoadCredential=aws:/etc/atoom/aws-data.credentials
Environment=AWS_SHARED_CREDENTIALS_FILE=/run/credentials/%n/aws
```

The file is in the form of `~/.aws/credentials`, owned by root, mode 0600. To keep no long-lived key on the host, point `AWS_CONFIG_FILE` at a file with a `credential_process` (IAM Roles Anywhere) and pass its certificate and key through `LoadCredential` the same way. A secret goes in no unit, no `Environment=` and no settings file.

**Callers.** The unit's user is made at start, so the default guard admits no other program. Name the callers in the settings (`"socketGid": 2000, "allowUids": [1001]`) and put the unit into that group with a drop-in (`SupplementaryGroups=atoom-data`), so that it may give the socket to it.

## On Kubernetes

[The sidecar](docs/examples/kubernetes-sidecar.yaml) is the normal shape: the image in the caller's pod, the sockets on an `emptyDir`, the settings in a ConfigMap. The AWS role belongs to the ServiceAccount, so to the whole pod. [Keys in a pod of their own](docs/examples/kubernetes-keys.yaml) have their own ServiceAccount and are reached on the network listener. Both are examples and were not run on a cluster.

## As a Lambda extension

The release's zip holds `extensions/atoom-aws`. Put it in a layer, ship the settings in the function's package and set `ATOOM_AWS_ARGS`:

```text
ATOOM_AWS_ARGS=["--config","/var/task/atoom-aws.json"]
```

```json
{"drivers": [
  {"name": "items", "driver": "store-dynamodb", "socket": "/tmp/atoom/items.sock", "settings": {"table": "example-items"}}
]}
```

The sockets are below `/tmp`, and the extension registers once all of them are bound. One layer serves every function: each has its own settings and **its own role**. The extension runs as the function does, so `assumeRole` inside one function is no boundary against the function's code; several functions with several roles are. The function's process can also open and read the extension's memory.

**A key that decrypts needs a setting on Lambda** ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md)). A declaration that decrypts, encrypts under a root or agrees makes the program harden itself, and Lambda refuses one of the four steps: it does not let a process close its memory to the others of its user. So the extension ends with status 1 and the function fails its init, unless its flags hold `--allow-memory-read-by-same-user`:

```text
ATOOM_AWS_ARGS=["--config","/var/task/atoom-aws.json","--allow-memory-read-by-same-user"]
```

- **Then every other process of this function can read the opened keys,** each extension included, whoever wrote it. Such a function carries `atoom-aws` and no other extension.
- Whoever may change the settings of the function can switch it on. The start line begins with `MISSING dumpable`.
- In every other place the flag changes nothing. A declaration that only signs needs no flag, because KMS keeps the key.
- **This program was not tried with it on real Lambda yet.** Another program was, with the same key driver and the same steps ([record 0085](../../docs/decisions/0085-one-program-for-every-installation-shape.md#seen-on-real-lambda)).

## Tried on real AWS

On 2026-12-25, and passed: `assumeRole` for each instance with its own session name in CloudTrail; one instance refused by IAM while the others went on; calls still answered after 16 minutes, past a renewal of credentials; KMS sign, encrypt, decrypt and data keys on a machine; the conformance kits for S3, SQS, Parameter Store, AppConfig and DynamoDB; on Lambda (arm64, `provided.al2023`), the extension in front of a table and a bucket. Not tried: EKS, installing on arm64, Lambda with decrypting keys beyond the refusal above, and a signature on Lambda (an extension with a signing key only started there; no call was made to it). The measurements are in [record 0072](../../docs/decisions/0072-the-aws-drivers-are-one-program.md#5-lambda-one-layer-one-role-per-function).

## Add a driver

One library and one entry:

1. The library is a module of its own, `<port>/<driver>`, like the others: `Options`, `New`, `Handler`.
2. Give it a `settings.go`: a `Settings` struct whose json tags are its keys, `Check() error` that calls nothing and makes no client, and
   `Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error)`.
3. Add its entry to `drivers` in [drivers.go](drivers.go): `load` decodes and checks, and says how to open it. Set `aws` to the driver's service, and add a case for its client to `pinEndpoint` if it is a new one
   (both in [endpoint.go](endpoint.go)). Set `key` for a driver that
   serves keys, `material` for one that carries key material, `readMax` for large messages, `probe` and `createTable` if it has them.
4. Add it to `go.mod` here, a row to the table above, and a test of its refusals.
