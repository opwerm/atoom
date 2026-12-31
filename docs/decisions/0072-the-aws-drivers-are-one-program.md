# 0072. The AWS drivers are one program, `atoom-aws`

Status: accepted (to be confirmed by the owner); proposed 2026-12-25. Built, and released from v0.31.0: sections 1 to 7, with the library changes; section 8 says what a security update costs and needs no code. The owner accepted, on 2026-12-25, the shape (one program for all AWS drivers, with configuration that switches drivers on, and one small Go library for each driver) and sections 3 (the key rule), 4 (the template unit in the package) and 7 (the removal of the six programs). The other sections were proposals until this line. Still open: section 9, the same idea for drivers that need no cloud, which this record does not design. The question of section 5, a key that decrypts on Lambda, is answered by [0085](0085-one-program-for-every-installation-shape.md). This record partly supersedes [0010](0010-distribution-per-driver-and-lambda.md) ("One binary is one driver of one port") for the AWS drivers, and [0007](0007-release-management.md) ("no unit, no user, no state, no script" in a package) for the package of `atoom-aws`.

## Context

- The AWS drivers today are `key/awskms`, `store/dynamodb`, `source/appconfig`, `source/ssm`, `blob/s3` and `transport/sqs`: six thin mains and six sets of release files. More will come (models, text and speech recognition, a content delivery network in front of S3).
- Each thin main serves one driver on one UNIX socket, so a driver runs on the machine, or in the pod, of its caller. The [network listener](0027-a-network-listener-with-tls-and-workload-identity.md) is in `socket`, and no driver main uses it.
- A throwaway program ran the six libraries in one process, one socket each, with false credentials and an endpoint that refuses connections (linux/amd64, repository SDK versions):

  | | one driver on | all six on | six separate mains |
  | --- | --- | --- | --- |
  | all sockets answer, median of 30 starts | 22 ms | 21 ms | not measured |
  | idle resident memory | 20.7 MB | 23.1 MB (24.4 MB hardened) | 83.5 MB together |

  The program is 16.8 MB for linux/arm64 (5.6 MB gzipped), and 18.1 MB for linux/amd64, where the six separate mains are 80.5 MB together. With one driver on, the one program uses about 6 to 8 MB more memory than a driver's own main. No driver calls AWS at its start. A backend that fails is an error of that call only, and a driver that cannot make its socket leaves the others serving.
- The libraries allow it: no global state to clash, no flag, no signal handler and no metrics. Each driver's options take a logger. What does not fit is listed in "Library changes".

## Decision

### 1. One configuration file

`atoom-aws serve --config FILE`. One JSON object, read strictly: an unknown member, a member twice, another spelling of a name or a value of the wrong type stops the start ([0058](0058-the-declaration-of-purposes-is-read-strictly-and-a-der-signature-is-two-integers.md) reads a declaration so).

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

- The list holds **instances**. `name` is unique and is in every log line of the instance. Two buckets or two queues are two instances of one driver. A driver that is not listed does not start.
- Per instance: `driver` (the id of the library), where it listens (`socket`, or `listen` of section 6), who may call (`allowUids`, `allowAnyUid`, `socketGid`, `socketMode`, with the defaults of the [socket guard](../socket-guard.md)), `region`, `endpoint`, `assumeRole`, and `settings`, whose keys are the flags of today's main.
- Each instance gets its own SDK configuration. Without `region` and `assumeRole` it is the SDK's default chain, as today. An assumed role may need an `externalId`; its session is named after the instance, so such a name is at most 54 characters. No credential is in the file.
- **The file alone says where a driver's service is.** `endpoint` stands over the SDK's own overrides (`AWS_ENDPOINT_URL_<SERVICE>`, `AWS_ENDPOINT_URL`, a `services` section of the shared config); without `endpoint`, such an override stops the start and is named. An `http` endpoint is taken for this machine only. STS, which `assumeRole` and a web identity call, is held to the same rule with `stsEndpoint`.
- Two listeners of one file never have the same token issuer and audience: each instance has an audience of its own.
- There is no default section that instances inherit from: what an instance does is read in one place.
- `atoom-aws check --config FILE` reads the file and calls nothing; the name and place of the file do not matter. The checks of the old mains that called AWS become `probe` and `create-table`, which name an instance.

| Option | Pro | Contra |
| --- | --- | --- |
| **One file (pick)** | two instances are two entries; one strict parser; reads the same everywhere | a file to write, also for one driver |
| Flags with an instance prefix (`--items.table`) | no file | a long command line, and a parser of our own for it |
| One file per instance | simple files | no one place that says what runs; rules across instances are hard to see |

### 2. One socket per instance, and the program fails as a whole

The guard allows callers per socket, so each instance has its own.

- **Start.** Read and check the whole file, harden if needed, make every client, bind every socket; only then serve. Any error ends the program with status 1 (2 for a bad file). Ready means every socket is bound.
- **While running.** A failure of an AWS service is a refusal of that call and stops nothing. A listener that fails stops the whole program, and the supervisor starts it again.
- **Health.** `atoom-aws ready --config FILE` connects to every listener and exits 0 or 1, for an exec probe in an image with no shell. It does not call AWS.

| Option | Pro | Contra |
| --- | --- | --- |
| **All or nothing (pick)** | a supervisor sees the failure; no half-working installation | one wrong entry stops every driver of the process |
| The others go on | more stays up | the process looks healthy and a caller finds a missing socket |
| A member `optional` per instance | both | two behaviours to test; nobody asks for it yet |

A failure that must not stop the others is a reason for a second copy.

### 3. Rights: copies are the boundary, and keys are refused beside others

**One process has no walls inside.** Its drivers share one address space, one base identity and one user. A fault in any driver or SDK client can read what the others hold. Run separate copies, with separate identities, when permissions differ for security, when the callers differ in trust, or when one driver must not stop another. Keys run apart from the rest.

**Hardening** ([0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md), [0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md)) is a property of a process. If any key instance declares material that passes in the clear (a root that encrypts or decrypts, a key that agrees), the program hardens before it makes any client. Every instance then lives under it: where no memory path holds, nothing starts; when swap appears, the program stops all of them with status 70.

**A rule of the program:** a key driver with any other driver in one process is refused, unless the file says `"keysWithOtherDrivers": true`. Several key instances together are allowed.

| Option | Pro | Contra |
| --- | --- | --- |
| **Refuse unless said (pick)** | keys are not put beside a bucket writer by accident, and a review sees the line | a policy in the program; [0021](0021-drivers-know-no-deployment-shapes.md) rejected a "do not start" switch inside a library |
| Refuse only keys that bring material in the clear | narrower | a signing role beside other drivers is as much a risk, and the rule is harder to say |
| No rule | the host decides everything | one added entry joins keys and data, with no sign |

The pick is compatible with 0021: the program is a host, and the switch names what the process does, not where it runs. It guards against mistakes and is not a security boundary.

### 4. Own servers: one template unit in the package, installed disabled

The package ships `atoom-aws@.service`. One process runs for each enabled instance: `atoom-aws@NAME` reads `/etc/atoom/aws/NAME.json`, and without that file it is skipped, not failed (`ConditionPathExists`). Each instance runs as a user of its own: `DynamicUser=yes` with `User=atoom-aws-%i`. `DynamicUser` alone is not enough, because systemd then names the user after the unit's prefix, which every instance shares. So an instance's name is at most 21 lower-case letters, digits and `-` (a user name is at most 31 characters); `check` says so for a file in `/etc/atoom/aws/`, not for one in a temporary place (an Ansible `validate:`). The unit has a runtime directory for each instance, `Restart=on-failure` without a start limit and with pauses that grow to 5 minutes (from systemd 254; a refused configuration is not tried again), `LimitMEMLOCK=infinity` and the hardening of the other units. The candidate workflow's job `systemd` installs the package on a hosted Ubuntu runner and checks these points there (`tools/scripts/systemd-atoom-aws.sh`). It has no `ExecStartPre`: `serve` refuses everything that `check` refuses before it makes or binds anything.

The package enables and starts nothing, ships no preset and puts no settings file in place; `/etc/atoom/aws` is empty. An update restarts the instances that run, a removal stops them, and settings files stay. A host gives an instance its login to AWS with a drop-in (`LoadCredential`), or uses the role of the machine; no secret is in the unit or the settings file.

| Option | Pro | Contra |
| --- | --- | --- |
| **The template in the package, disabled (pick, the owner's)** | a configuration tool installs, writes the settings, checks them and enables; one unit for everybody | the package takes some choices for the host (the user, the paths); [packages](../packages.md) has an exception to "no package ships a unit" |
| An example in `docs/examples` | a package ships no unit | every installer copies it and keeps it up to date |

### 5. Lambda: one layer, one role per function

- The release has one zip with `extensions/atoom-aws` ([0038](0038-how-a-driver-runs-as-a-lambda-extension.md)). Each function carries its own configuration file in its own package and sets `ATOOM_AWS_ARGS=["--config","/var/task/atoom-aws.json"]`. So one layer serves every function.
- **The rule is several functions, each with its own role.** An extension runs with the same role and security context as its function (AWS Lambda documentation, extensions API), and shares its `/tmp` and user: whoever controls the function can call every socket.
- **`assumeRole` is for another account, and for limits against mistakes.** One function that assumes a role per instance is possible, but the function's role must be allowed to assume all of them, so it is no boundary against an attacker. A role assumed from a role lasts at most one hour (IAM documentation); the SDK renews it.
- A Go function still links the libraries it needs and uses no extension ([0023](0023-session-to-done-first.md)).
- Start time and memory with several drivers barely differ from one, on a developer machine (table above) and on Lambda. Measured on 2026-12-25:

  | Where | Measured |
  | --- | --- |
  | Lambda (arm64, `provided.al2023`), at 128 and 512 MB, one instance or three | init 159 to 196 ms; 42 to 48 MB of memory after one call; 53 to 54 MB after S3 or table calls |
  | a machine, six instances | start 75 ms; 25 MB; 56 MB after the conformance kits |

- **A key that decrypts does not start on Lambda.** The hardening of section 3 fails at its first step: `prctl` answers `EPERM` to `PR_SET_DUMPABLE` ([0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md#consequences) has what was measured). A declaration that only signs runs. Whether and how to allow the rest is an open decision of the owner. The function's process can also open and read the extension's memory, so what the extension holds, its AWS credentials among it, is the function's too.

**Tried on real AWS and passed** (2026-12-25):

- `assumeRole` for each instance, each with its own session name in CloudTrail;
- one instance refused by IAM while the others went on;
- credentials renewed: calls still answered after 16 minutes;
- KMS: sign, encrypt, decrypt and data keys, on a machine;
- the conformance kits for S3, SQS, Parameter Store, AppConfig and DynamoDB (AppConfig with a role that also covers the names the kit makes up; DynamoDB with the kit sending throttled writes again);
- on Lambda, the extension in front of a table and a bucket, with `assumeRole` in one instance.

**Not tried:** EKS; installing on arm64 (the Lambda zip apart); Lambda with a key that decrypts, past the refusal above, and a signature on Lambda: an extension with a signing key only started there, and no call was made to it.

### 6. Kubernetes: a sidecar, and keys in a pod of their own

- **The normal shape** is one image as a sidecar in the caller's pod, sockets on an `emptyDir`, configuration from a ConfigMap. The role belongs to the ServiceAccount, so to the pod, and containers are not a security boundary (EKS documentation, Pod Identity). A sidecar gives no permission separation from its caller.
- **For keys**, and wherever the caller must not hold the permission: a pod of its own with its own ServiceAccount, through the network listener of 0027. An instance then has `listen` in place of `socket`:

  ```json
  "listen": {"address": ":8443", "tlsCert": "...", "tlsKey": "...", "tokenIssuer": "https://issuer.example",
             "tokenAudience": "atoom-keys", "allow": ["sa:example-ns/example-app"]}
  ```

  The members are the flags of `socket.TLSFlags`, or the three `spiffe` settings in place of the token ones. `allow` is required and names whole workloads. Each instance has its own port. The caller uses `socket.DialTLS` (Go) or `dial_tls` (Rust).
- A rule per procedure (the minter and server split of 0049) is not in the configuration. It stays two roles in two copies.

### 7. Release names, and the six separate programs

| Thing | Name |
| --- | --- |
| Executable, package | `atoom-aws` |
| Image | `ghcr.io/opwerm/atoom-aws:<version>` |
| Tarball (linux, darwin) | `atoom-aws_<version>_<os>_<arch>.tar.gz` |
| Lambda zip (arm64) | `atoom-aws_<version>_linux_arm64.zip` |
| Row of `drivers.tsv` | `aws`, a third kind of row, "program" |
| Directory | `programs/aws`, module `atoom.id/programs/aws` |

The program is the one library that may require several drivers. The isolation rules get a kind for it, and nothing may require it. The libraries of the drivers do not change their names or their dependencies.

The six old programs are removed in the same release that brings `atoom-aws`. The changelog marks it as breaking and says how to move.

| The six old programs | Pro | Contra |
| --- | --- | --- |
| **Gone at once (pick, the owner's)** | nothing built twice, and one way to run a driver from the first release | an outside user of the public releases has no step between |
| One release with both, then gone | a release to move in, and to compare the two | one release with 7 sets of files |
| Kept | nobody moves | two ways to run a driver, for ever |

No use of the six executables, packages or images was found in the repositories that the maintainers looked at; the known consumers link the libraries. The conformance runs of the six drivers start `atoom-aws` with a one-entry file, so the kits test what is released.

### 8. Security updates

- The program has one version of each SDK module for all drivers. The repository already pins one core version across the six.
- An advisory in one service client is an advisory for `atoom-aws`: the code is linked whether or not the driver is on, and every installation takes the new release. The repository has one version ([0005](0005-one-version-for-the-repository.md)), so it rebuilds everything today too; the difference is that an installation that uses only one driver can no longer skip it.
- A Go host that links libraries is affected only by the clients it links.
- A new AWS driver makes the program larger for everyone. Measure it when each is added.

### 9. Later

The same idea may cover the drivers with no cloud (one `atoom` program for local ones). This record does not design it.

## Library changes

Each of these is built.

| Where | What |
| --- | --- |
| `socket/lambda.go` | `LambdaExtensionArgs` always adds one `--socket`, and `RunLambdaExtension` registers when that one path answers. A program with many listeners needs a mode that adds no flag and registers when the program says it is ready |
| `socket/serve.go`, `socket/tls.go` | `Serve` and `ServeTLS` bind inside and give no ready signal. Binding all before serving needs a listen step apart, or a hook after the bind |
| `socket/guard.go`, `socket/tls.go` | a refusal is logged by `slog.Default()` with no socket or instance. The server config needs a logger |
| each driver module | a settings type and a constructor from `aws.Config` and settings that gives path, handler and read limit. Today two have a settings type, for the registry (`entry.go`) |
| `key/awskms/cmd/awskms/main.go` | reading the purposes and the test "brings key material" move into the library |
| `blob/s3/cmd/s3/main.go` | the S3 client options (path style, checksum modes) and the read limit of an object move into the library |
| `tools/isolation/rules.go` | the kind "program" |
| `tools/release/` | the kind "program" in `drivers.sh`, `check-table.sh` and the package descriptions |

## Consequences

- One name to install, one image to pin, one layer for Lambda.
- A release that brings this program breaks every installation that ran one of the six executables.
- Who needs walls runs several copies, with several configurations.
- Every new AWS driver is a library and an entry of this program, with no release row of its own.

## Roads not taken

| Road | Why not |
| --- | --- |
| One program per driver, as today | decided by the owner: one program |
| Build tags that give smaller variants | many executables again, and none of them tested as released |
| Plugins loaded at run time | Go's plugins need cgo and one exact build; the static executable is lost |
| Drivers named by environment variables | two instances of one driver need invented names, and nothing reads them strictly |
