# telegram/bot

The client of the [Telegram Bot API](https://core.telegram.org/bots/api) that the bot drivers use. Go module `atoom.id/telegram/bot`, a shared library. [`bottest`](bottest/bottest.go) is a fake of the Bot API for tests.

| Method | Used by | What for |
| --- | --- | --- |
| [`sendMessage`](https://core.telegram.org/bots/api#sendmessage) | both | a plain text with no `parse_mode`, `link_preview_options.is_disabled`, `disable_notification` for a normal notice, an inline keyboard for a question |
| [`getUpdates`](https://core.telegram.org/bots/api#getupdates) | `ask` | long polling, `allowed_updates` = `["callback_query"]`, at most 20 updates |
| [`answerCallbackQuery`](https://core.telegram.org/bots/api#answercallbackquery) | `ask` | what became of a press |
| [`editMessageText`](https://core.telegram.org/bots/api#editmessagetext) | `ask` | how a question ended, with an empty keyboard |
| [`getMe`](https://core.telegram.org/bots/api#getme) | both programs | whether the token is taken, once at start |

No webhook is set, and no other method is called.

| A call | Means |
| --- | --- |
| never connected | not sent: it may be made again |
| connected, then no usable reply, a 5xx or a redirect | unknown: never made again by itself |
| 400, 401, 403, 404 | refused |
| 429 | too many requests, with `parameters.retry_after` |
| 409 | another program reads this bot's updates, or a webhook is set |

- The token is read from a file at each call. It is part of the address, so no error holds an address or a word of a reply, and the client logs nothing. Do not run a program with `GODEBUG` settings that log HTTP.
- No proxy of the environment, no redirect, TLS 1.2 at least, replies up to 4 MiB, one connection for one request.
- The server is `https://api.telegram.org`, or another `https` address, or `http` on a loopback address for a local Bot API server.
