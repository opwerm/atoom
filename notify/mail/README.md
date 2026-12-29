# notify/mail

The mail driver of the [notify port](../docs/notify-port.md): SMTP with TLS required, plain text, the subject from the first line of the template. Go module `atoom.id/notify/mail`, and the program `atoom-notify-mail`.

## Run it

```console
atoom-notify-mail serve --config /etc/atoom/notify-mail.json --socket /run/atoom/notify-mail.sock
```

The socket is guarded ([socket guard](../../docs/socket-guard.md)): by default only the program's own user; `--allow-uid` admits another, which must also be named in the configuration as `uid:<number>`.

## The configuration

One JSON object with two members. `notify` is [the port's configuration](../docs/notify-port.md#the-configuration); `mail` is the server.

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
      "ops": {"to": ["ops@example.com"], "callers": ["uid:1000"]}
    },
    "classes": {
      "person-mail": {"callers": ["uid:1000"], "templates": ["backup-failed"], "domains": ["example.com"]}
    }
  },
  "mail": {
    "host": "smtp.example.com",
    "tls": "starttls",
    "from": "notices@example.com",
    "username": "notices@example.com",
    "passwordFile": "/run/secrets/smtp-password"
  }
}
```

| Member of `mail` | What it is |
| --- | --- |
| `host`, `port` | the server; the port is 465 for `tls` and 587 for `starttls` when absent |
| `tls` | `tls` or `starttls`. There is no plain connection |
| `from` | one plain address |
| `username`, `passwordFile` | both or neither (AUTH PLAIN). The file is read at each send |
| `caFile` | the authorities the server's certificate is checked against, instead of the system's |
| `timeout` | of one try, within the caller's deadline; `30s` |

## What it does

| The server | The answer |
| --- | --- |
| takes the message | `accepted`; the reference is the `Message-ID` the driver made |
| gives no reply, or no readable one, after the message ended | `unknown` |
| refuses every recipient, the sender or the message with a 5xx reply | `denied` |
| refuses with a 4xx reply, offers no TLS, shows a certificate that does not verify, or fails before the message ended | `engine` |

- A refused address does not silence the others: the message goes to those the server takes, and `accepted` says how many were refused. All refused is `denied`, or `engine` when one of the replies was temporary (4xx).
- The headers come from the configuration and the driver, never from a caller. A subject that is long or not ASCII is encoded.
- No proxy of the environment is used. Nothing of a reply is passed on or logged.
- Plain text of at most 4096 characters. A mail has no silent form, so urgency changes nothing here but the limits.
- SMTP takes no idempotency key: a connection cut after the server took the message can give a second copy when a caller uses a new key.

A recipient of a class is one plain ASCII address whose domain is one of `domains`, exactly (a subdomain is another domain).

For the limit of one recipient and the number of different recipients, the local part counts without case and without what follows a `+`: `Person+tag@example.com` is `person@example.com`. The mail goes to the address as given. A system that keeps such addresses apart gives them one limit between them. Other spellings of one box, such as dots or an alias of the system, are counted apart.

## As a Lambda extension

The program runs as an extension, with the arguments in `ATOOM_NOTIFY_MAIL_ARGS`. There the heartbeat and the expected templates do not work, and keys are remembered per environment only. This is not tested on Lambda.

## Telemetry

The program sends nothing unless an address is set in the standard variables of OpenTelemetry: [what is sent](../../otel/README.md).

| Flag | Default | What it is |
| --- | --- | --- |
| `--metrics` | off | `host:port` or `unix:/path`: answer `GET /metrics` with the metrics as Prometheus text, to any caller |
| `--otel-allow-plain-http` | off | send over `http` without TLS to a collector that is not loopback |

## Tests

`go test ./...` runs the driver and the [conformance kit](../conformance/README.md) against a small SMTP server written in the tests. **No test talks to a real mail server.**
