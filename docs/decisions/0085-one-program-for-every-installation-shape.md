# 0085. One program for every installation shape, and what it does on AWS Lambda

Status: accepted, 2026-12-27 (the owner's decision). Amends [0038](0038-how-a-driver-runs-as-a-lambda-extension.md) (how a program knows that it is an extension), [0049](0049-keys-that-never-leave-a-store-and-the-rules-for-processes-that-hold-opened-keys.md) (a hardening step that fails always ends the start) and [0055](0055-a-key-driver-that-opens-working-keys-hardens-its-process.md) (a program that opens keys does not start on Lambda). The rule that every part is offered in every shape was added the same day (the owner's decision). Built: the Lambda zip of `key/software` is no longer released; the helper (section 2) and the setting (section 3) are in Go and the helper in Rust, for `atoom-aws` and the main of the token block. Built after it: the five parts that were "not tried" on Lambda (section 1) have their zip, and the setting, which they need because they hold files and texts of people; every released extension but one is started in CI beside a stand-in of Lambda, and one program does the same work in [every shape](../installation-shapes.md). The run on real Lambda was done the same day ([below](#seen-on-real-lambda)).

## Context

A program of atoom runs in six places: on a workstation, where a person types the command, on one machine as a service, on a person's own servers, in Kubernetes, and on AWS Lambda as a function or as an extension beside one. Each place gets its own artifact: a deb or rpm package, a container image, a zip. Two questions were open.

**How does a program know how to start?** On a workstation a person types the command line, on a server the unit gives it, and in Kubernetes the pod does. Lambda gives no arguments to an extension or to a function of an OS-only runtime, so there the program must find out by itself. 0038 has a rule for extensions only: no argument, and `AWS_LAMBDA_RUNTIME_API` is set. That rule also holds for a function.

**What does a program do that opens keys?** `harden.Process` has four steps, and a step that fails ends the start. Measured on Lambda on 2026-12-25 (0055):

| Step | On Lambda |
| --- | --- |
| `dumpable`: no other process of the same user can read the memory | refused with `EPERM` |
| `core-limit`: no core file | works |
| `no-debug`: no heap profile, no debug endpoint | needs nothing of the platform |
| `memory-lock`: the memory stays out of swap | the lock is refused, but there is no swap, which the step accepts |

So one step of four keeps every program that opens keys away from Lambda.

## Decision

### 1. One program, several artifacts

There is one executable for each system and processor type, and every artifact holds that file, byte for byte. A program that links a C library of the system, as the card drivers do, is built for each version of that library that it supports. The artifacts differ in what is around it: the unit, the image's command, the place in the zip. The logic does not know where it runs, and [0021](0021-drivers-know-no-deployment-shapes.md) stands.

A second main is right only where the **input** is another one, such as a function that reads events from a queue where the server reads requests. Its logic is a package that both mains call. Where the program has subcommands, a subcommand can be that other input, and no second main is needed. A second **program** is also right where one part must run with fewer rights, such as a reader of files from strangers that must not sit beside a password.

**Every part is offered in every shape.** Whoever installs atoom on one machine, on their own servers, in Kubernetes or on Lambda gets the same parts with the same behaviour. So each program is released as a tarball, a package and an image, and as a Lambda zip. Where a part cannot run in a shape, the [table of packages](../packages.md) names the technical or security reason. "Not tried" is no reason but open work: when this was decided that was so for `convert/pdf`, `convert/scan-openai`, `describe/openai`, `embed/openai` and `transcribe/openai` on Lambda. A new part comes with all its shapes, or with its reasons.

### 2. The place is recognised once, in the main

One shared helper answers one of three things, from variables that Lambda reserves, so that nobody can set them in a function's configuration:

| `AWS_LAMBDA_RUNTIME_API` | The program was started from `/opt/extensions/` | `_HANDLER` and `LAMBDA_TASK_ROOT` | Answer |
| --- | --- | --- | --- |
| not set | not looked at | not looked at | not Lambda |
| set | yes | not looked at | Lambda extension |
| set | no | at least one set | Lambda function |
| set | no | neither set | Lambda extension |

One of the two is enough for a function, because a function from a container image may lack `LAMBDA_TASK_ROOT`.

*Changed on 2026-12-27, before the first release with this rule:* the column with the directory is new. AWS's base images set `LAMBDA_TASK_ROOT` themselves, for every process of the image. In AWS's own emulator (`aws-lambda-rie`) an extension in such an image had it, was taken for a function and did not start. Lambda starts extensions from that directory and nothing else.

- Only a main calls the helper. A driver, a block or a library never does, and never reads these variables.
- Kubernetes and a person's own server are not told apart: both are "not Lambda", and their command line says everything.
- Arguments win. A program that is started with arguments does what they say, on Lambda too. The answer of the helper still counts for section 3.
- Started without arguments on Lambda, the program takes its command and flags from one environment variable, a JSON array of strings. For atoom's extensions that stays `ATOOM_<ID>_ARGS`. The name is given by the main, because the file of a function is called `bootstrap` and does not name the program. Lambda allows 4 KB for all variables of a function together, so long settings belong in a file or behind the `source` port. No secret belongs in it: the console shows it, and every extension can read it.

### 3. Hardening on Lambda

**Every step is always tried, in every place.** Nothing is skipped because of where the program thinks it runs. A failed `dumpable` step is accepted only when all three hold:

1. the error is `EPERM`;
2. the helper says Lambda function or Lambda extension;
3. the settings of the program allow it. The setting is off by default and names the effect, not the place: `--allow-memory-read-by-same-user`.

| The `dumpable` step | Place | Setting | The program |
| --- | --- | --- | --- |
| works | any | any | goes on |
| refused | not Lambda | any | stops, and the error names a system call filter (seccomp) of the container or the unit as the likely cause |
| refused | Lambda | off | stops, and the error names the setting |
| refused | Lambda | on | goes on, and its start line says which protection is missing |

The other three steps stay required everywhere. The report of `harden.Process` gets a list of the missing steps, so that a host can log it, count it, and show it in its health or check command.

**The steps are for a command that opens a key.** They run before the first key, PIN or passphrase is read. A command that opens none, such as `version`, does not need them. This matters on a workstation: a desktop with swap and the usual limit of 8 MiB of locked memory refuses the `memory-lock` step. There a command that opens a key stops, and its error says how to go on: raise the limit, or switch swap off. The rule is not weaker for a person than for a service.

**Only a main hardens, and only a main ends the process.** A driver that a host links into its own process does neither.

**A child gets no opened key.** The system makes a process readable again when it starts another program. So a hardened program passes no opened key to a child, not in its environment, its arguments or an open file.

**Other secrets.** 0049 and this record ask for the steps where keys are opened. A program that keeps a password or a sign-in of the same worth in memory does well to take them too; it is not required.

### 4. What the person who installs it must know

With the setting on, every other process of the same function can read the opened keys. This includes every extension, whoever wrote it, the ones of AWS too. So a function that opens keys carries **only extensions that the program itself names**: its page lists each one, why it is needed, its version and its checksum, and the installation takes that file and no other. An adapter that turns Lambda's events into HTTP requests can be such an extension; a monitoring agent that somebody adds later cannot. Whoever names an extension trusts it as much as the program. The program cannot check this; its page says it beside the setting. Whoever may change the configuration of the function can switch the setting on. That is no new power, since the same person can add an extension, but the page says it too.

The setting is meant for keys that live in memory for a short time and are made again, such as a day's signing pair, while their root stays in a key service. A key that must not be readable in this way stays in a key service that does the operation itself (0049).

## Consequences

- The KMS driver with a root that decrypts or a key that agrees, and a host with the seal block over it, can run on Lambda, when the installation allows it.
- `key/software` does not get the setting. Its keys are long-lived and lie in files, and on AWS there is always a key service. So it does not run on Lambda, as today, and its Lambda zip, which could never start, leaves the release.
- A wrong variable on a normal server weakens nothing: the step is tried there and works.
- When Lambda allows the step one day, programs get the protection with no change.
- The helper exists in Go and in Rust, as the extension mode does. Its table is a shared test file for both.

## Not decided here

When swap appears while a program runs without the memory lock, it calls the hook of the host and ends a few seconds later with status 70 (`harden.OnSwapLoss`). That is enough for a program that writes down what it is about to do before it uses the key, and can go on from there after a stop. A program that cannot do so needs a safe point to stop, and that is a question of its own.

## Seen on real Lambda

On 2026-12-27, arm64, Linux 5.10, `provided.al2023` and container images made from scratch:

- **The place was recognised** in a function from a zip, a function from a container image, a program behind an adapter that is an extension, and an extension from a layer. Each function had `_HANDLER` and `LAMBDA_TASK_ROOT`. The extension had neither.
- **A program that opens a key** (`key/awskms` and `store/dynamodb` in its process) stopped with the setting off, and the error named the step. With the setting on it sealed and opened, from a zip and from an image, and each opened what the other sealed. Its start line said `MISSING dumpable`.
- **Lambda refuses more than the one step.** Every `prctl` answers `EPERM`, the harmless ones too, and so does `seccomp`; the kernel has no Landlock. Limits, process groups and the start of another program work. The stand-in in CI refuses the same since then.
- **`convert/pdf` did not start at first,** because it asked the kernel to end its child when the driver ends, which is a `prctl`. Repaired: where the kernel refuses that, the child starts without it. The driver then read a file. It compiles PDFium in about 4.2 seconds, with 512 MB as with 2048 MB, and used 380 MB; Lambda allows 10 seconds. It has no sandbox there but WebAssembly and its limits, so it needs `--allow-unconfined` too.

**Not seen:** an extension in an image made from AWS's base image (only in AWS's emulator), `atoom-aws` as an extension with a key that decrypts, and the picture, embedding and speech drivers, which run only beside the stand-in.

## Roads not taken

| Way | Pro | Why not |
| --- | --- | --- |
| Another main for Lambda, without the step | nothing to recognise | twice the programs to build, test and sign, and the step would stay away when Lambda allows it |
| Skip the step when Lambda is recognised | the shortest code | a mistake in the recognition would take the protection from a normal server |
| Accept the refusal without a setting | nothing to configure | the person who installs it would not know that a protection is missing |
| Recognise Kubernetes and systemd too | one table for every place | nothing would depend on the answer |
| Give `key/software` the setting too | one rule for every key driver | a long-lived key would be readable by every process of the function, and no installation asked for it |
| Keep programs that open keys away from Lambda | the strongest rule | a small installation without servers could not use them |
