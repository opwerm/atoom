# The ask port

A question of a configured sentence, with 2 to 4 fixed answers, goes to a named destination and takes one answer from one person listed for it. The contract is [`atoom.ask.v1alpha1.AskService`](../proto/atoom/ask/v1alpha1/ask.proto), the decision [record 0073](../../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md). The contract is `v1alpha1`: it may change.

## An answer is not a proof

It only lets through, or stops, what the caller may already do. Never use it to sign anybody in, to give a right, to release a key or to make a signature, to add or remove a passkey or a key, to link an account, for recovery, or to change a policy or the list of people who may answer. Whoever holds the person's session or phone can press the button. (The one exception the owner allows, a weak sign-in that is off by default, is the sign-in service's to build and is described in the record.)

**The question names what will be done,** by a digest or a version in a field. After the answer the caller compares it again with what it is about to do.

**Fail closed.** Anything but `answered` means no: a refusal, `unknown` (which opens no question), `expired`, `cancelled`, `open`, an unknown question, and a restart of the program.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the destinations, templates and locales this caller may use, the limits, the `build` |
| `Ask` | `destination`, `template`, `fields`, `locale`, `expires_in`, `idempotency_key`; the answer is `opened` (id, expiry, locale), `unknown` or a refusal |
| `Get` | `question_id`, `wait` (up to 60 s); `open`, `answered` (the answer's name, the provider's user id, the time, the message reference), `expired` or `cancelled` |
| `Cancel` | closes an open question; an ended one stays as it ended |

The refusals, with their codes, are listed in the proto. In Go, `ask.Ask(ctx, client, request)` classifies the result, and `ask.Await(ctx, client, id)` waits and returns a reply only for `answered`.

## A question

- A template has the fields and the texts of [a notify template](../../notify/docs/notify-port.md#templates), and 2 to 4 `answers`. It has no urgency.
- An answer has a `name`, which is what `Get` returns, and a label: a fixed `text` by locale (1 to 32 characters, no space around it), or a number `field` from 0 to at most 999, so that a question can offer numbers. Two buttons never read the same.
- The expiry is 5 minutes by default, 1 second at least and 15 minutes at most. A question has expired when the clock of the process says so or the wall clock does: a machine that slept does not keep it open, and a wall clock set forward ends it early.
- One answer. Only a listed person counts, only on the message that was sent, only a choice that was offered. A press that changes nothing is logged by why, at most 20 lines a minute for each reason.
- A question belongs to its caller: for another caller, `Get` and `Cancel` say `absent`, as for one that does not exist.
- An ended question is kept 5 minutes past its expiry and can be read again in that time.

## The configuration

| Member | What it is |
| --- | --- |
| `defaultLocale` | the locale every template and label has a text for; `en` when absent |
| `templates.<name>` | `callers`, `answers`, `fields`, `text` by locale |
| `destinations.<name>` | `to` (the chat), `people` (the provider's user ids), `callers`, `rate` |
| `rate` | per destination and caller: 30 an hour |
| `openPerCaller`, `openTotal` | open questions at once: 10 and 100; one more is `busy` |

Every destination is named: with a class, the caller would choose who approves.

## Repeats

A repeat of an idempotency key with the same request returns the same question; with another request it is `conflict`. After `unknown` the key answers `unknown` until the expiry. A refusal is not remembered. A key is remembered as long as its question is kept, so later it opens a new one.

## State

Everything is in memory, in one instance. A restart ends every question, and the answer is no. `Service.Run` ends questions whose time passed and has their buttons removed.

## Logging

One line for each `Ask`, one for each end of a question and one for each press that changed nothing. Never a field, a text, a label, a person's id, a question id, a key, a provider's reply or a secret.

## A driver

A driver is an `ask.Driver`: a text limit, a check of the destinations, `Post` and `Finish`. It hands each press to `Service.Answer`, which never waits for `Post` (a press of a question still being posted is `held` and applied when `Post` returns), and checks before that the chat, the text and the buttons of the message are those it sent. A question names its `People`, so that a driver can keep others from crowding out their presses; the service alone decides who may answer. `ask.New` gives the rest. The [conformance kit](../conformance/README.md) is the test that it is one.
