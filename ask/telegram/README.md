# ask/telegram

The Telegram bot driver of the [ask port](../docs/ask-port.md): a question is one message of a bot with a button for each answer. Presses come by long polling; there is no webhook. Go module `atoom.id/ask/telegram`, and the program `atoom-ask-telegram`.

```console
atoom-ask-telegram serve --config /etc/atoom/ask-telegram.json --socket /run/atoom/ask-telegram.sock
```

**Run one instance for one bot.** Open questions are in memory, and Telegram hands a bot's updates to one reader. A second reader is logged as `two programs have one token` (409).

## The configuration

One JSON object with two members: `ask` is [the port's configuration](../docs/ask-port.md#the-configuration), `telegram` is the bot.

```json
{
  "ask": {
    "templates": {
      "deploy": {
        "callers": ["uid:1000"],
        "answers": [
          {"name": "yes", "text": {"en": "Deploy"}},
          {"name": "no", "text": {"en": "Do not"}}
        ],
        "fields": {"digest": {"type": "string", "pattern": "[0-9a-f]+", "maxLength": 64}},
        "text": {"en": "Deploy {digest}?"}
      }
    },
    "destinations": {
      "release": {"to": ["-1000000000001"], "people": ["424242"], "callers": ["uid:1000"]}
    }
  },
  "telegram": {"tokenFile": "/run/secrets/question-bot-token", "noticesBotId": 123456}
}
```

| Member of `telegram` | What it is |
| --- | --- |
| `tokenFile`, `url`, `caFile` | as in [notify/telegram](../../notify/telegram/README.md#the-configuration) |
| `lines` | what a person reads about a question, by locale ([below](#the-lines-a-person-reads)); English when absent |
| `noticesBotId` | the user id of the bot the notices come from (the number before `:` in its token; no secret). When it is this bot, the program warns at start |

A destination is one chat by its numeric id, and `people` are numeric user ids. The text is at most 2000 characters.

## Two bots

Use one bot for notices and another for questions, so that a leaked token of the notices does not reach the questions. One bot for both works.

Each program writes the numeric id of its bot (the number before `:` in the token, never the token) in its start line: `ask: starting bot_id=…` here, `notify: starting bot_id=…` in [notify/telegram](../../notify/telegram/README.md). **The same id in both means one shared bot.** A program cannot see by itself what the other one uses: this one warns only when `noticesBotId` names its own bot.

## What makes a press count

| Checked | By |
| --- | --- |
| the button's data is the random id of a question of this run and the number of an answer; never the request | driver |
| the chat and the message are those the question was sent as | driver |
| the text of the message is what Telegram said it sent | driver |
| the buttons of the message are those that were sent, each label and data in its place, with no style and no custom emoji; only an ended question's message has none | driver |
| the choice was offered, and the presser's user id is on the destination's list | service |
| the question is open and not expired; the first press wins | service |

The person who pressed is told what became of the press. A press that changed nothing is logged by why, with no id. When a question ends, its message is edited: the buttons go, and a line says how it ended. A restart forgets every question: the old buttons stay, and pressing one changes nothing.

## Many presses

Anybody in the chat can press, listed or not. So:

- The presses of **listed** people of one question are handled one after another, in their order, and those of different questions side by side, at most 8 at once. At most 2 presses of one person wait for one question behind the one in hand, and at most 200 in all.
- The presses of **everybody else**, and of questions the program does not know (after a restart), are handled one at a time in a queue of their own, where at most 4 wait. However many people press, they take no place of a listed person.
- What does not fit is dropped, with no reply; the person may press again. Reading the updates never waits.
- A question is open only when Telegram's reply to the send shows the buttons that were sent: the same data, no decoration, and the same labels but for white space around them. Otherwise the call ends as `unknown`.
- At most 20 log lines a minute say why a press changed nothing, for each reason.
- An answer to a press is given up after 10 seconds, and a poll 10 seconds after the 50 it asked for. A 429 pauses the poll for what Telegram says, at most 3 minutes, and the log says how long.

## The lines a person reads

```json
"lines": {
  "de": {"answered": "Beantwortet", "expired": "Abgelaufen", "cancelled": "Zurückgezogen", "notOpen": "Diese Taste ist nicht offen."}
}
```

| Line | When | English |
| --- | --- | --- |
| `answered`, `expired`, `cancelled` | added to the message of an ended question, after `— ` | `Answered`, `Expired`, `Cancelled` |
| `notOpen` | told to a person whose press changed nothing, also after a restart | `This button is not open.` |
| `taken` | the press is the answer | `Answer taken.` |
| `tooLate` | the question has ended | `Too late: this question has ended.` |
| `notListed` | the person is not on the list | `You are not on the list for this question.` |
| `held` | the press came while the question was being sent | `Received.` |

The lines are those of the locale of the question. A locale with no entry has those of the port's `defaultLocale`; a line left out of an entry is the English one. A press of a question the program does not know has no locale, and takes the default one. A line is one printable line with no link and no token, at most 90 UTF-16 units for the first three and 200 for the others; the program does not start otherwise.

If a program keeps a copy of your chats, leave the chat with this bot out of it ([record 0073](../../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)).

## Telemetry

The program sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`go test ./...` runs the driver and the [conformance kit](../conformance/README.md) against a fake Bot API. **No test talks to Telegram.**
