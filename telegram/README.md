# telegram

The core of atoom's Telegram module ([record 0073](../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)). Go module `atoom.id/telegram`, a shared library and not a port.

| Part | What it does |
| --- | --- |
| `ID`, `Peer`, `ParseChatID`, `ParseUserID` | ids, between the Bot API's one signed number and MTProto's kind and bare number |
| `UTF16Len`, `MaxMessage` | the length of a text as Telegram counts it |
| `ReadSecret` | a secret of one line from a file |

| Module | What it is |
| --- | --- |
| [`telegram/bot`](bot/README.md) | the client of the Bot API, and a fake of it for tests |
| [`notify/telegram`](../notify/telegram/README.md) | the bot driver of `notify`, the program `atoom-notify-telegram` |
| [`ask/telegram`](../ask/telegram/README.md) | the bot driver of `ask`, the program `atoom-ask-telegram` |

The account collector is not built.

## Test with a real bot

The tests run against a fake. Three things only the real Telegram can show. A person checked them with a **test bot** on 2026-12-26, in a private chat, and all three held; check them again when Telegram changes the Bot API:

1. A press carries the message's text exactly as `sendMessage` returned it. If it does not, `ask` takes every press for one of an edited message.
2. `editMessageText` with an empty keyboard removes the buttons.
3. A press carries the message's buttons (`reply_markup`), with the labels, data and rows exactly as they were sent. The Bot API says a message has its inline keyboard; if a press leaves it out or writes it otherwise, `ask` refuses every press of an open question.

### Set up

1. In Telegram, write to `@BotFather`, send `/newbot` and follow it. Use a bot made only for this test. Save the token, one line, to a file that only you can read, such as `~/tg-test/token` (mode 0600). Never paste it into a chat, a ticket or a command line.
2. Open the new bot's chat and press **Start**. Then, **before the program has ever run**, read your numeric user id (in a chat with a bot it is also the chat id). The token goes to `curl` on its standard input, not on a command line:

```console
printf 'url = "https://api.telegram.org/bot%s/getUpdates"\n' "$(cat ~/tg-test/token)" | curl -sS -K -
```

   **See:** `result[0].message.from.id`. That is your id.
3. Write `~/tg-test/ask.json`, with your user id in place of `424242` (twice) and your `uid:` (`id -u`) in place of `uid:1000` (twice):

```json
{
  "ask": {
    "templates": {
      "test": {
        "callers": ["uid:1000"],
        "answers": [{"name": "yes", "text": {"en": "Yes"}}, {"name": "no", "text": {"en": "No"}}],
        "fields": {"word": {"type": "string", "pattern": "[a-z]+", "maxLength": 16}},
        "text": {"en": "Test question: {word}.\nSecond line with  two spaces, <b>no tags</b>, *no marks* and an emoji 🙂."}
      }
    },
    "destinations": {"me": {"to": ["424242"], "people": ["424242"], "callers": ["uid:1000"]}}
  },
  "telegram": {"tokenFile": "/home/you/tg-test/token"}
}
```

4. Run `atoom-ask-telegram serve --config ~/tg-test/ask.json --socket /tmp/atoom-ask.sock`. **See:** a log line `ask: starting bot_id=…` with the number before `:` of the token, no `cannot be asked who it is` and no `no updates`.

### Send and see

In a second terminal:

```console
curl -sS --unix-socket /tmp/atoom-ask.sock http://localhost/atoom.ask.v1alpha1.AskService/Ask \
  -H 'Content-Type: application/json' \
  -d '{"destination":"me","template":"test","fields":{"word":{"stringValue":"one"}},"idempotencyKey":"t1","expiresIn":"600s"}'
```

| Step | Do | Must be seen |
| --- | --- | --- |
| 1 | send the question above | the reply has `opened` with a `questionId`; the chat shows the two lines as written, with the two spaces, with the tags and marks as plain characters, and the buttons `Yes` and `No` |
| 2 | press `Yes` | a short `Answer taken.` in Telegram; the buttons are gone; the message ends with `— Answered`; the log has `how=answered buttons_removed=true` and no `the message was edited` |
| 3 | ask the program for the answer: the same `curl` with `/Get` in place of `/Ask` and `-d '{"questionId":"…"}'` | `answered`, choice `yes`, your user id |
| 4 | send with `"idempotencyKey":"t2"` and `"expiresIn":"60s"`, press nothing, wait a minute | the buttons are gone and the message ends with `— Expired` |
| 5 | send with `"idempotencyKey":"t3"`, stop the program, start it again, press `No` | `This button is not open.`; the buttons stay. One `no updates` line saying two programs have one token may show right after the restart and must not repeat |

**Points 1 and 3 are shown by step 2**: with `the message was edited` in the log, point 1 does not hold, and with `the buttons were changed`, point 3 does not. **Point 2 is shown by steps 2 and 4**: buttons that stay, or `buttons_removed=false`, mean it does not hold. Then revoke the token (`/revoke` at `@BotFather`) or delete the bot (`/deletebot`).
