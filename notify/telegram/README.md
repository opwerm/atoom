# notify/telegram

The Telegram bot driver of the [notify port](../docs/notify-port.md): a notice is one plain message of a bot to a chat, with no link preview, silent when it is normal. Go module `atoom.id/notify/telegram`, and the program `atoom-notify-telegram`. It only sends and never asks Telegram for updates.

```console
atoom-notify-telegram serve --config /etc/atoom/notify-telegram.json --socket /run/atoom/notify-telegram.sock
```

## The configuration

One JSON object with two members: `notify` is [the port's configuration](../docs/notify-port.md#the-configuration), `telegram` is the bot.

```json
{
  "notify": {
    "templates": {
      "backup-failed": {
        "urgency": "urgent",
        "callers": ["uid:1000"],
        "fields": {"count": {"type": "number", "min": 1, "max": 1000}},
        "text": {"en": "Backup failed\n{count} jobs did not finish."}
      }
    },
    "destinations": {
      "ops": {"to": ["-1000000000001"], "callers": ["uid:1000"]}
    },
    "classes": {
      "person-telegram": {"callers": ["uid:1000"], "templates": ["backup-failed"]}
    }
  },
  "telegram": {"tokenFile": "/run/secrets/notice-bot-token"}
}
```

| Member of `telegram` | What it is |
| --- | --- |
| `tokenFile` | the file with the bot's token, such as a systemd credential or a mounted Secret; read at each send |
| `url` | the Bot API server; Telegram's when absent. `https`, or `http` on a loopback address |
| `caFile` | the authorities the server's certificate is checked against, instead of the system's |

- **A named destination is one chat**, by its numeric id (`-100…` for a channel or a supergroup). A user name is not taken.
- **A recipient of a class is a person's numeric user id.** A bot cannot write first: the person starts it, or somebody adds it to the group. Otherwise the send is `denied`.
- The text is at most 2048 characters. The reference of an accepted notice is the number of the message.
- The methods of the Bot API and what a failed call means: [telegram/bot](../../telegram/bot/README.md). A connection cut after the request left, and a 5xx, are `unknown`.

## One bot or two

Use a bot of its own for notices ([why](../../ask/telegram/README.md#two-bots)). This program writes the numeric id of its bot (the number before `:` in the token, never the token) in its start line, `notify: starting bot_id=…`, and [ask/telegram](../../ask/telegram/README.md) writes `ask: starting bot_id=…`. **The same id in both means one shared bot.**

## Telemetry

The program sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`go test ./...` runs the driver and the [conformance kit](../conformance/README.md) against a fake Bot API. **No test talks to Telegram.**
