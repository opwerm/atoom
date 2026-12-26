# The notify port

A short notice of a configured sentence goes to a configured destination. The contract is [`atoom.notify.v1alpha1.NotifyService`](../proto/atoom/notify/v1alpha1/notify.proto), the decision [record 0073](../../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md). The contract is `v1alpha1`: it may change.

**Send only, best effort.** No call reads anything. There is one try inside the caller's deadline and no queue. A host goes on when a call fails.

## The calls

| Call | What it does |
| --- | --- |
| `Capabilities` | the destinations, templates and locales this caller may use, the text limit, the `build` |
| `Send` | `destination`, `recipient` (a class only), `template`, `fields`, `locale`, `idempotency_key`; the answer is `accepted`, `unknown`, `counted` or a refusal |

`accepted` means that the provider took it, not that anyone received or read it. Where the provider refuses some recipients of a named list and takes the message for the others, `accepted` says how many in `recipients_refused`; they are not tried again, and the number is logged. All refused is `denied`. `unknown` means that it was sent and no reply came. The refusals, with their codes, are listed in the proto: `schema`, `template`, `destination`, `content`, `bound`, `conflict`, `quota` (with how long to wait), `denied`, `engine`.

In Go, `notify.Send(ctx, client, request)` returns a `Result` with one of four outcomes and, for a refusal, whether the same request may be tried again. An error without a reason (a cut connection) is `unknown`.

## The configuration

A JSON object, read strictly (an unknown member is an error). Everything is checked at the start: every template in every locale with its longest allowed fields, every name it refers to, and the addresses. A driver that finds anything wrong does not start.

| Member | What it is |
| --- | --- |
| `defaultLocale` | the locale every delivered template has a text for; `en` when absent |
| `templates.<name>` | `urgency` (`normal` or `urgent`), `callers`, `fields`, `text` by locale, `counted`, `also` |
| `destinations.<name>` | `to`, `callers`, `rates` |
| `classes.<name>` | `callers`, `templates`, `domains` (mail), `rates`, `recipient` (the limit of one recipient) |
| `rates` | `normal` and `urgent`: 60 and 30 an hour |
| `probe` | per caller: `recipients` (100 different ones an hour), `refusals` (20 refused sends to a class an hour) |
| `keyMemory`, `keysPerCaller` | 48 hours, 10000 |
| `expected`, `heartbeat`, `stateFile` | [below](#when-the-sender-fails) |

A caller is `uid:<number>` (a process on a UNIX socket) or `sa:<namespace>/<name>` (a workload). An empty list admits nobody. The [socket guard](../../docs/socket-guard.md) admits only its own uid unless told otherwise, so another caller needs both `--allow-uid` and a place in the configuration.

A rate is `{"count": 30, "per": "1h"}`. A name of a template, destination or class is 1 to 64 of `a-z 0-9 _ . -`.

## Templates

A field has one of five types, and there is no other way to put a caller's data into a notice.

| Type | Declares | Renders as |
| --- | --- | --- |
| `number` | `min`, `max` | decimal |
| `time` | nothing | `2026-12-25 14:05 UTC` |
| `ip` | nothing | the address |
| `word` | `words` | one of them |
| `string` | `pattern` (RE2, the whole value), `maxLength` (1 to 128) | one line of printable characters |

A `string` without both, or with a longer `maxLength`, does not start. The pattern always matches the whole value, anchored or not. **A loose pattern, such as `.*` or one that admits any run of letters and digits, can let a short secret through**: write the pattern as tight as the value.

A request gives every declared field and no other. A locale that a template has no text for uses the default; the answer says which was used. A locale matches whole, without case: `ru-RU` does not select `ru`.

### No link, no secret

A rendered text with the form of a link (a scheme, `www.`, a name that a chat client makes clickable, an `@name`) or of a well-known token or private key is refused with `content`. This is a guess by patterns. It also refuses a file name such as `main.go`, and it passes a short code, a password or a secret of no known form. The rule that holds is what a template lets a caller put into a field.

## Repeats

A repeat of an idempotency key with the same request answers as the first did and sends nothing; with another request it is `conflict`. A key belongs to its caller. It is 1 to 128 of `A-Z a-z 0-9 - _ . / :`.

Only `accepted` and `unknown` are remembered; after a refusal the same key sends. Keys are in memory, `keyMemory` long and at most `keysPerCaller` for a caller, the oldest going first: **a key prevents a repeat only within that, and not across a restart.** The caller puts the period into the key when it wants a repeat: `finding-17/2026-12-25`.

## Limits

One limit for each destination, caller and urgency, so that normal notices do not keep an urgent one out. A class adds one for each recipient, and a caller is held to a number of different recipients and of refused sends to a class. A recipient is counted as its driver says it is one receiver: the mail driver counts `Person+tag@…` and `person@…` once, and sends to the address as given. A service runs at most 16 sends at once; one more is refused with `quota`.

## When the sender fails

| What fails | Who notices |
| --- | --- |
| the caller runs and cannot read its input | the caller: it sends an urgent template of its own |
| the caller does not run | `expected`: the driver sends a named urgent notice when a template of a caller did not come in time |
| the driver, its machine or the network | a watcher outside, which expects the `heartbeat` |

- `expected` is a list of `{template, caller, every, notice, destination}`. The notice is an urgent template with no field. The timer is reset by every valid call of that template from that caller, whatever the provider answered.
- A template with `counted` sends nothing and answers `counted`: a daily check needs no daily message.
- The timers are kept in `stateFile` (mode 0600, written within a second). A missing or damaged file, or a missing or future entry, means "start now". A notice that is overdue at a restart goes out again. A notice that did not go out is tried again after 5 minutes at most, and not to the `also` destination when that one has it already.
- The service's own notices and the heartbeat are sent beside the timers, so a slow provider holds up neither the state file nor the heartbeat. At most two notices of missing templates are on their way at a time (four sends, with `also`); the others wait their turn. The file holds when each template last came, not what was sent. So **after a crash a missed notice can go out twice, and is not lost**: it is still overdue at the next start (to `also` too, which is remembered in memory only). A heartbeat on its way at a crash is lost; the next one follows after its interval.
- `heartbeat` is `{template, destination, every}`. The template has one field, the number `started_anew` (0 to 100 or more): how many timers started anew at this start.
- The service's own notices are not held back by the limits of callers.

A template with `also` (urgent only) goes to that second destination as well. The answer speaks of the destination the call named; a failure of the second is only logged. A retry of a key does not send to the second destination again once it was sent there (or may have been).

## Logging

One line for each call of `Send`: caller, template, destination, urgency, locale, outcome, time taken. Never a recipient, a field, a text, a key, a provider's reply, a secret, or a name that is not configured.

## A driver

A driver is a `notify.Driver`: a text limit, checks of destinations, classes and recipients, and one `Send`, which answers a reference, a `notify.Refuse(reason, wait)` or `notify.ErrUnknown`. `notify.New` gives the rest. The [conformance kit](../conformance/README.md) is the test that it is one.
