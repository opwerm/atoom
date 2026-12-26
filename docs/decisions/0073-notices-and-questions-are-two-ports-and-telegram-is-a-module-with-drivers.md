# 0073. Notices and questions are two ports, and Telegram is a module with drivers

Status: proposed, 2026-12-25. Built so far, and released from v0.32.0: the contracts of `notify` and `ask`, their libraries and conformance kits, the shared library [`sentence`](../../sentence/README.md) the mail driver of `notify`, and of the module `telegram` the core, the Bot API client and the bot drivers of both ports, tested against a fake Bot API and once, by hand, with a test bot on the real one. Not built: `account`, and the library `login`. The owner decided the shape of the two ports, of the module and of the sign-in library, and that `notify` and `ask` are built now; the other details are proposals.

Read as built where the text below is open or says otherwise: the port pages ([notify](../../notify/docs/notify-port.md), [ask](../../ask/docs/ask-port.md)) state the rules.
## Context

- Services need to tell a person that something happened. A sign-in service and a key-ceremony tool are such consumers. The tool's status check needs two urgencies, a daily repeat of what still stands, and a way to notice that the check itself did not run.
- Some steps, such as a deploy, should wait until a named person says yes or no.
- An archive reads a person's own Telegram account. A bot and that reader use the same service and must not share rights.
- Sign-in with an outside provider differs from provider to provider.

## Decision

| Piece | Kind | Does | Inbound path |
| --- | --- | --- | --- |
| `notify` | port | sends a short text to a named destination | none |
| `ask` | port | asks a question with fixed answers and takes one answer | yes |
| `telegram` | module | a core, `bot` (drivers of both ports) and `account` (a driver of the planned port `collect`) | `bot` for `ask`, and `account` |
| `login` | library, later | checks a sign-in by an outside provider | none of its own |

- A **destination** is a name in the installation's configuration, of one of two kinds. A call never carries an address outside what a destination allows, so a caller cannot be turned into a sender to anyone.

| Kind | Is | The call adds | Ports |
| --- | --- | --- | --- |
| named | a mail address list, or a chat | nothing | both |
| class, such as `person-mail` or `person-telegram` | a rule for who may receive | one recipient | `notify` only |

A **class** says which callers and templates may use it, what a recipient may be (mail: one plain address in an allowed domain, with no header tricks; bot: a numeric user id) and a limit for each recipient. The recipient is never logged or put in an error, and no text of the provider, which may quote it, is passed on. The key memory holds a keyed hash of it. A person who has not started the bot is the provider's refusal, `denied`. `ask` takes named destinations only: with a class, the caller would choose who approves.
- atoom keeps no accounts, links, policy or sessions: the sign-in service does. WhatsApp is not planned now.
- **`notify` and `ask` are built together, right after the next release** (the owner's decision). `ask` has one kind of consumer today, deploys and similar, and [0053](0053-a-block-moves-in-at-its-second-consumer-its-origin-adopts-it-and-an-unused-piece-leaves-the-release-table.md) moves a piece in at its second. A second consumer is expected, and the contract stays `v1alpha1` until it is there.

## 1. The port `notify`

Sketch of the calls, `atoom.notify.v1alpha1.NotifyService`:

```text
Capabilities() -> destinations, templates and locales the caller may use, text limit, build
Send(destination, recipient?, template, fields, locale?, idempotency_key)
    -> accepted: time, provider's message reference, locale used
     | unknown: locale used | counted | refusal
```

- **Send only.** No call reads anything. A driver asks its provider for no incoming data.
- **Best effort.** One try inside the caller's deadline, with no queue behind it. A host must go on when it fails.
- **Three outcomes of a send.** `accepted`: the provider took it, not that anyone received or read it. `unknown`: sent, and no reply. A refusal. (`counted` sends nothing, [below](#1-the-port-notify).)

**Templates only.** A notice is a named template of the configuration: a fixed sentence for one kind of event, its urgency, and its fields. A field is a whole number in a stated range (which may be negative), a time, an IP address, one of a listed set of words (a client name, say), or a string of a stated pattern and length (a version, a digest). There is no free text: text that somebody else controls, such as a file or folder name, does not go into a notice, and a broken or stolen caller can only say what was configured. Who needs the name looks it up where the check reports it. A new kind of event is a change of configuration.

**Checked at the start.** The driver renders every template in every locale with its longest allowed fields, runs `content` and `bound` on it, checks that every destination and class named in the configuration exists, and refuses to start when one fails. A pattern does not give its longest match, so such a field is filled to its stated length: that proves `bound`, and `content` only for the fixed text. Every call is checked again.

**Language.** A template has a text for each configured locale, and a default. `locale` is optional; where the template has no text for it, the default is used, never a refusal. The answer says which was used.

**Urgency.** A template is urgent or normal, and the call cannot change it. A driver sends a normal notice silently where the provider can, an urgent one with a sound. Each urgency has its own rate limit, so many normal notices cannot keep an urgent one out. An installation may give urgent templates a second destination.

**Repeats.** A repeat of an idempotency key answers the first answer and sends nothing. **The caller puts the period into the key** when a repeat is wanted: `finding-17/2026-12-25` sends once a day however often the check runs, and again the next day while the finding stands.

- A key is 1 to 128 characters of ASCII letters, digits and `-_./:` (a proposal), so an address with `@` is not one; a recipient is not put into it. It is never sent on.
- Only `accepted` and `unknown` are remembered; after a refusal the same key sends. A caller that prefers two copies of an urgent notice to none answers `unknown` with a new key.
- Keys are kept in memory, 48 hours by default (a proposal). **A key prevents a repeat only within that time, and not across a restart.** A caller that wants "once" for longer keeps its own state.
- Neither SMTP nor the Bot API takes such a key, so a connection cut after the provider took the message can also give a second copy.

**When the sender fails.**

| What fails | Who notices |
| --- | --- |
| the caller runs and cannot read its input | the caller: it sends an urgent template of its own |
| the caller does not run at all | the driver: the configuration may **expect** a template at least every so often, and the driver sends a named urgent notice when none came |
| the driver, its machine or the network | only a **watcher outside** the installation that expects the driver's heartbeat; the host sets it up |

- **A template may be marked "counts, is not delivered":** a valid call resets its expected timer and sends nothing, so a daily check needs no daily message. The answer is `counted`.
- **"It came"** means that the driver received a valid call of that template from that caller, whatever the provider answered, a repeat of a key included.
- **The expected timer survives a restart:** the driver keeps the time of the last call in a small file (a database would be a dependency for a few times). A missing or damaged file means "start now", and the heartbeat carries, as a number, how many timers started so.
- The **heartbeat** is a configured template sent at a fixed interval, counted from the start. Both timers need a driver that runs all the time.

**No link, code, token or secret.** A notice says that something happened; the reader goes to the service by a way they already know.

| Who | Enforces | How far it can be checked |
| --- | --- | --- |
| whoever writes the templates | the sentences and the patterns of the fields | review of the configuration |
| the caller | what goes into a field; this is the real rule | review of the caller |
| the driver | refuses a rendered text with the form of a link (a scheme, `www.`, a name that a client makes clickable) or of a well-known token or private key (`content`); turns link previews off | a guess by patterns. A short code, a password or a secret with no known form passes a loose pattern |
| the kit | one case for each refused form and field type; cases that an IP address (`192.0.2.1`, `2001:db8::1`) and a version (`0.1.0`) are **not** refused as links | proves only those forms |

The first drivers are **mail** (SMTP, TLS required, plain text, the subject from the first line, no header from the caller) and a **Telegram bot**. A bot can't write first: the person must start it, or somebody must add it to the group ([bots](https://core.telegram.org/bots), read 2026-12-25).

## 2. The port `ask`

Sketch of the calls, `atoom.ask.v1alpha1.AskService`:

```text
Capabilities() -> destinations, templates and locales the caller may use, limits, longest expiry, build
Ask(destination, template, fields, locale?, expires_in, idempotency_key)
    -> question_id, expires_at, locale used
Get(question_id, wait) -> open
                        | answered: choice, person (the provider's user id), answered_at, message reference
                        | expired | cancelled
Cancel(question_id)
```

- A question is a template too, with 2 to 4 answers and the same rules for its text. An answer's label is fixed, or it is one typed field, a number of at most three digits, so that a question can offer numbers.
- One question is for one request. It is answered once, by a person listed for that destination (for a class: by the recipient of the question and nobody else), known by the provider's user id and never by a shown name.
- The expiry is short: 5 minutes by default, 15 at most (a proposal). Only the caller that asked may read or cancel its question.
- **Fail closed.** No answer, a refusal, `unknown` (which opens no question), an unknown question and a restart of the program all mean no. Open questions are kept in memory.
- The provider is polled; no public webhook. A webhook, where a provider needs one, checks the provider's secret header.

**Rule for hosts: the question names what will be done,** by a digest or a version in a field. After the answer the caller compares it again with what it is about to do; if it changed, the answer is worth nothing.

**Rule for hosts: an answer is not a proof.** With the one exception [below](#a-tap-in-a-chat-as-a-weak-sign-in), it is never used for sign-in; and it is never used to give a right, to release a key or to make a signature; to add or remove a passkey or a key, to link an account, for recovery, or to change a policy or the list of people who may answer. No field of an answer looks like a result of authentication: there is no `acr`, `amr` or `auth_time`. `ask` only lets through, or stops, what the caller may already do. For a deploy it is one control beside the caller's own authorisation, never the only one. Whoever holds the person's session or phone can press the button, and NIST no longer accepts approve-by-tap after comparing secrets as an authenticator, does not allow e-mail for out-of-band authentication and calls out-of-band authentication not phishing-resistant ([SP 800-63B-4, 3.1.3](https://pages.nist.gov/800-63-4/sp800-63b/authenticators/)).

**The bot driver.**

- Buttons under one message. A press arrives as a `callback_query` with `from.id` and data of 1 to 64 bytes ([Bot API](https://core.telegram.org/bots/api), read 2026-12-25): a random id of the question and the number of the choice, never the request. Updates are kept 24 hours. The program asks only for callback queries.
- **The data can be other than what the message offered,** so it is checked against the pending request: the id is open and the choice is one that was offered. The user must be listed, chat and message those of the question, and the text of the message what was sent. Anything else is logged and changes nothing.
- After an answer or the expiry the buttons are removed and the message says so. A late press gets "too late".

## 3. Refusals

| Reason | When | Port | Try again? |
| --- | --- | --- | --- |
| `schema` | the request is wrong: a missing or extra field or recipient, a value of the wrong type or outside its range, a key of the wrong form, an expiry over the limit | both | never |
| `destination`, `template` | unknown, or not for this caller | both | never |
| `content` | a field does not fit its pattern, the text has the form of a link or a secret, or the recipient is outside the class | both | never |
| `bound` | the text is too long | both | never |
| `conflict` | the same idempotency key with another request | both | never |
| `quota` | the driver's own limit or the provider's; says how long to wait | both | yes, after the wait |
| `busy` | too many open questions | `ask` | yes |
| `denied` | the provider refuses: a wrong token, a bot that was not started or was blocked, a mail account | both | never |
| `engine` | the provider or the network failed before it could have taken the message | both | yes |
| `absent` | no such question | `ask` | never |

"Never" means that the same request fails until somebody changes something. A queue of retries is the caller's own, above the port.

## 4. The module `telegram`

| Part | Holds | Credential |
| --- | --- | --- |
| core | ids of people, chats and channels; UTF-16 lengths; secret files | none |
| `bot` | the drivers of `notify` and `ask`, over the HTTP Bot API | a bot token |
| `account` | a collector that reads a person's own account for an archive, over MTProto; **it never sends** | the person's session |

- `account` is a driver of the planned port `collect`, which reads from outside systems for an archive. `collect` gets a record of its own.
- The core holds only what both parts use today. There is no "chat" abstraction. Waiting on limits and safe logging stay in each part until the code is really the same. **Converting ids is the core's most important job:** the two APIs write them differently, as signed numbers (`-100…` for a channel) in one and as a kind and a bare number in the other.
- `bot` and `account` are separate programs with separate credentials and separate Go modules ([0003](0003-libraries-with-thin-dependencies.md)). On a plain host they are separate Linux users; on Kubernetes separate pods, ServiceAccounts and Secrets or volumes, with the session mounted in the collector only.
- `notify` and `ask` are two programs of `bot`, **with two bots by default**, so that a leaked notice token does not reach questions. One bot for both is allowed, with a warning at start.
- Safe logging matters in `bot`: the Bot API has the token in the request's address, and HTTP errors quote the address.

**The guard of `account`.**

- It never sends. It does write: the list for reading holds one call that writes a draft, which only the owner of the account sees.
- There is a list of allowed calls for each command: read, count, sign in, sign out. A call of authentication is never in the list for reading, and no list for reading holds the press of a button.
- **A CI test** compares each whole list with an exact expected list, not a search for calls that send, and fails if the account program links the sending package.
- At run time a call outside the list is refused. The check also looks into the arguments of a call and refuses a call that wraps another. Both checks stay. The MTProto library itself can send, so these are the guard, not the absence of code.

**What the archive never holds.**

- **The chat of an `ask` bot is blocked by the bot's own user id, before the bot starts.** In a private chat the bot sees the person's id as the chat id; in the person's account the same chat has the bot's user id. A group is blocked by its id, and a small group gets a second id when it becomes a supergroup, which is blocked too.
- The block is in the collector and in whatever serves the archive. It guards against a mistake and keeps the questions out of the archive. It does not stop a thief of the session file, who runs a program of their own; the separation above does that.
- Telegram's own chat of login codes (`777000`) is blocked in the code, with no switch, apart from the configured blocks, and stays so after the move.

**The move of the existing collector.**

- The collector comes to this repository, with sign-in, sign-out and count as its commands, and with its own small contract (status, drafts, fetch a file, history depth), because the collector is that contract's server.
- The server that reads the archive and its chart stay where they are, and use the contract published here as a client.
- The archive's contract is in atoom before the move.
- The code comes as a new commit without its old history, after a check for private data.
- It is one step with no change of behaviour, which means: the same source name, item ids and file keys (proof: the old mapper's test files give the same result); the session file is carried over, with no new sign-in; and the old program is stopped before the new one starts, since Telegram may end a session that two programs use.

As built, `telegram` (the core) and `telegram/bot` (the Bot API client) are shared libraries, and each bot driver is a small module under its port's directory, `notify/telegram` and `ask/telegram`, as [0002](0002-ports-and-drivers-over-connectrpc.md) names drivers: no exception is needed. The same holds for [the packaging](#packaging-and-build-order): the two programs are `atoom-notify-telegram` and `atoom-ask-telegram`.

## 5. The library `login`

A small Go library, no port and no process, for the differences between outside sign-in providers. It holds no state; secrets are arguments of one call. It returns a checked statement: issuer; the name of the claim used and its value; tenant; time of authentication; `acr` and `amr`; an e-mail.

- "The provider said nothing about MFA" is kept apart from "no MFA", and "the provider gave no time of authentication" is a case the caller sees, not a zero.
- A provider without an ID token gets a fixed issuer that the library defines, and the claim name `id`.
- What "verified" means is stated for each provider. An e-mail that the provider does not state as verified is absent, not marked false.
- The library checks `nonce`, and the `iss` of the callback ([RFC 9207](https://www.rfc-editor.org/rfc/rfc9207)), against values passed in. `state` stays with the host.

| Provider | Differs in |
| --- | --- |
| Google, Entra | OpenID Connect |
| Telegram | OpenID Connect, issuer `https://oauth.telegram.org`, PKCE recommended, a scope `telegram:bot_access`; `sub` and `id` differ in the documented sample, and the page does not say that `sub` is stable ([Telegram Login](https://core.telegram.org/bots/telegram-login), read 2026-12-25) |
| GitHub | no ID token for users, so the identity comes from an API call ([discovery endpoints](https://docs.github.com/en/apps/github-authentication-discovery-endpoints)) |

It is built when sign-in with GitHub or Telegram is really wanted. By 0053's second-consumer rule it may first live in the sign-in service; that is to be discussed then.

## Threats

| Threat | What holds | What is left |
| --- | --- | --- |
| Stolen bot token | it cannot press a button as a person. A second reader of updates or a new webhook shows as an error. Two bots | the thief sends messages as the bot, edits its messages (also an open question, so that a person approves something else), and takes or delays answers |
| False urgent notice | templates; a link is a warning; a notice asks for nothing | a thief of the token or the mail account writes anything |
| Silenced sender (blocked bot, revoked token, dead program, muted chat) | refusals; the expected template; the heartbeat | a muted chat is not seen |
| Forged, replayed or late answer | data checked against the pending request; a random id used once; the message's text and buttons as they were sent; the expiry, by the clock of the process and the wall clock; state lost on restart | none known |
| Members of a chat press fast, so that a listed person's press is lost | a limit of waiting presses for each question and listed person; the others share a small queue of their own; reading the updates never waits; limited log lines | dropped presses are not answered |
| A poll or an answer to a press that hangs, or a long 429 | a deadline on each; the pause after a 429 is at most 3 minutes | presses wait that long |
| Flooding a person through a class | the templates of the class; a limit for each recipient, class and caller; the driver says which spellings are one recipient | a broken caller can use up a person's limit; an alias that the driver does not know has its own limit |
| Probing who exists or has started the bot | a limit on a caller's recipients and refusals; recipients not logged | `denied` still tells a caller about the recipients it may try |
| A person taps on a sign-in that they did not cause | off by default; two consents; the text of the question; limits; the session is weak | a person who taps lets a stranger in, with the rights of a weak session |
| Wrong person in a group | the list of user ids | others read the question; a listed person taps by mistake |
| Rate limit, or a flood from a broken caller | a limit for each destination, caller and urgency; `quota`; waiting inside the deadline only | an urgent flood uses the limit, and a real notice is refused |
| Stolen session file of the account | its own Linux user, or its own pod and Secret or volume | the thief is that person, and can answer their questions |

## Packaging and build order

| Piece | Packaging |
| --- | --- |
| `notify` mail and bot drivers | binary, packages, image; a Lambda zip, where the heartbeat and the expected template do not work and keys are remembered per environment only |
| `ask` bot driver | binary, packages, image; no Lambda, because it polls and holds state; one instance |
| `account` collector | binary, packages, image; one instance for one account |
| core, `login` | libraries only |

A driver without a row yet in the release table is used in process ([0009](0009-connectrpc-in-process.md)).

1. Right after the next release, together: the `notify` and `ask` contracts and kits, the mail driver, the core and the bot drivers. Before an `ask` bot starts, the collector and whatever serves the archive can block a chat by id.
2. The archive's contract comes into atoom; then the collector moves in, with its contract and the CI test.
3. `login`, when it is wanted.

## Consequences

- Two new contracts, one new module and its drivers. No existing piece changes.
- A host gets no way to reach an address that its installation did not name or allow by a class, or to send a sentence that it did not configure.
- A host that wants a stronger approval than a tap needs another means.

## What stays unproven

- The Telegram facts come from its documentation, not from a test.
- Whether the text of the message in a `callback_query` shows an edit made just before the press, and so whether the check of the text catches a thief who edits.
- Which forms of text a client makes clickable, and so how good the `content` check is.
- What each sign-in provider states about a verified e-mail: to be read at the source when `login` is built.
- That the account library makes no call outside the list on its own.
- Of what is built, the mail and bot drivers are tested against servers written for the tests only, not against real ones. Nothing else is measured.

## A tap in a chat as a weak sign-in

The owner decided on 2026-12-25: a tap in a chat may approve a sign-in, as an option that is off, and only for a person who agreed to it after a warning that it is weak. The sign-in service builds it on `ask`; nothing of it is in atoom.

- **Two consents.** The installation allows it (off by default, and its settings call it weak). Then each person turns it on for the own account, after a warning in plain words: whoever holds your phone or your chat account can sign in as you, and a tap on a question that you did not cause lets a stranger in. The person can turn it off at any time.

- **The session is weak and closed by default for each service** (the owner's decision): no service takes such a session unless it says so.
- **`ask` has named destinations only,** so a sign-in service with many people needs an addition to it later. With a few people, one named destination for each is enough. The three numbers and "No, that was not me" fit today's contract: answers have fixed names, and labels may be made from fields.

What follows is proposed:

- **Turning it on needs a strong sign-in,** a passkey or the company's login, just before.
- **The session is marked as weak.** A service that takes it can still ask for a passkey for a single step. It never reaches the administration of the sign-in service, keys and signatures, a store of secrets, the sign-in of a command line on another device, the linking of accounts, passkeys, recovery, or this option itself.
- **The question is one that the person can judge:** the service, the device, the place as far as it is known, and the time. "No, that was not me" stands beside it, closes the sign-in and is told to the person's other addresses.
- **A number ties the tap to the page.** The sign-in page shows a number and the question offers three. Somebody else can start a sign-in in a person's name; only the person at the page knows which number is right. A wrong one closes the sign-in.
- **One question for one attempt:** valid for about two minutes and used once. The sign-in service compares the provider's user id of the one who tapped with the linked account.
- **Few questions.** One open question for a person, a limit for an hour, and a pause after a refusal: many questions in a row are how such a tap is won.
- `ask` does not change: its answer still has no `acr`, `amr` or `auth_time`. What the session is worth is the sign-in service's statement.

## Roads not taken

| Road | Why not |
| --- | --- |
| One library for each company (all of Telegram, all of Google) | sending, asking, reading an archive and sign-in have different rights and risks; a consumer of one would link and hold the others |
| One chat port for send and ask | every sender would get an inbound path, its state and its attacks |
| MTProto for the bot | a larger client with its own session state; the HTTP Bot API does what is needed |
| Collector and bot in one process | the session and the token in one memory, and a program that reads an account could send |
| A public webhook | an address open to the internet for what polling does |
| A free address in a call | a caller's fault becomes a message to anyone |
| A named destination for every person | the configuration would follow every account, which is the sign-in service's data |
| Free text in a notice | others' text and secrets find their way in, and a stolen caller writes a false urgent order |
| Urgency chosen by the call | a broken caller makes everything urgent |
| The driver decides when to repeat | only the caller knows whether a finding still stands |
| A queue and retries inside `notify` | best effort then hides failures and delays urgent news; a host that needs delivery keeps its own queue |
| A `login` port and service | state and secrets in one more process, for a few checks a library does |
