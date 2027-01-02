# The NATS JetStream driver

How the [transport port](../../docs/transport-port.md) maps to NATS JetStream.

## The mapping

| Port | JetStream |
| --- | --- |
| The transport | one stream (the log), which captures the subject the host names, and one durable pull consumer of it (the consumer's), with explicit acknowledgement. With `Create` the driver makes them when they are not there: file storage, a duplicate window of two minutes, the consumer from the first message with an ack wait of 30 seconds (`AckWait`). Without it, they are the deployment's, and the driver needs no right to make them |
| `Emit` | a publish to the subject, with `Nats-Msg-Id` set to the message's id and the header `Atoom-Emitter` set to the emitter; the body is the message in its Protobuf encoding. The answer waits for JetStream's publish acknowledgement, so a stored message is answered, blocking or not |
| The emitter | the host's name for the caller (`Emitter`, or `Identify` from the context of the call), never a field of the message; never empty, and carried unchanged: a name with white space at either end, with CR, LF or another control character, or that is not UTF-8 is `invalid_argument` / `schema` at `emitter`, and nothing is published. A fixed `Emitter` (`--emitter`) of that kind is refused at the start: `New` returns an error and the program does not start |
| The message's id | carried unchanged or refused, by the rule of the emitter name: an id with white space at either end, with CR, LF or another control character, or that is not UTF-8 is `invalid_argument` / `schema` at `message.id`, and nothing is published. The header `Nats-Msg-Id` would change such an id, and JetStream would take two ids that differ only there for one message and drop the second. The other drivers of the port take these ids |
| `Capabilities` | the caller's name and `MessageMax`, with the refusals of `Emit`; no call to NATS, and no stream is made |
| `Receive` | pulls of up to `max_batch` messages (at most 100), each waiting up to `WaitTime` (5 seconds); one stream at a time, a second one is `already_exists` |
| The delivery id | the message's stream sequence |
| `Ack` | an acknowledgement of each message that waits for JetStream's answer (`DoubleAck`); an id the driver does not hold is ignored |
| A message the driver did not write | terminated (`Term`), so that JetStream does not deliver it again, and logged |
| The role | `Role`: `RoleBoth` (the default) serves every call; `RoleReceive` serves `Receive` and `Ack` only, for a host that only consumes. It names no subject to publish to and no emitter (setting `Emitter` or `Identify` is refused, since it would read as a setting), and its `Emit` and `Capabilities` are `unimplemented` / `unsupported`. With `Create` it makes the consumer, and the stream only when it is given `Subject` (what the stream captures); with no subject a missing stream is a failure of the backend |

## At least once, and one message

JetStream delivers again a message that is not acknowledged within the consumer's ack wait. The driver holds every message it delivered until it is acknowledged:

- a stream that ends leaves what it was given held; the next stream gets it first, under the same ids, with no new pull, and an `Ack` made after the stream ended still acknowledges it;
- a message JetStream delivers again while it is held takes the place of the held one (its acknowledgement is the newer one) and is not delivered twice on a stream;
- after a restart of the driver, JetStream delivers it again once the ack wait has passed, under the same id, since the id is the stream sequence.

A pull is not bound to the stream: what a pull in progress brings when the stream ends is held and goes on the next one. So the driver lets go of a dropped consumer once that pull ends (up to `WaitTime`), and a consumer that opens a new stream at once may be refused with `already_exists` for that while, as the port allows.

A consumer that must count a message once (audit's usage class, for one) keeps one message for each id. JetStream drops a publish made again within the duplicate window, and every delivery of a message carries the same id and the same payload, so such a consumer makes one message of a retry and of a redelivery alike. The kit's case `a_redelivered_or_repeated_message_is_one_message` holds the driver to it.

## A cut of the connection

- **`Emit` waits and tries again, under the same message id,** while there is no connection, with pauses from 50 ms doubled to 500 ms, until the deadline of the call. A call without a deadline has one of the driver's, 5 seconds: what JetStream's own client gives such a call, and longer than the 2 seconds nats.go waits between its attempts to reconnect. So a server that is restarted costs an emit time, not its message. A publish whose answer was on the way when the connection was lost is made again after the reconnect; JetStream drops the second one.
- **The end of a call.** At the caller's deadline the answer is `deadline_exceeded`, at its cancel `canceled`, at the driver's own bound `unavailable` / `engine`. A connection that nats.go closed for good is `unavailable` / `engine` at once. None of them says that nothing was stored. Once the call has ended, the driver sends nothing more of it, and with `ReconnectBufSize(-1)` nats.go keeps nothing of it ([the README](../README.md#in-process)). What was already written to the connection may still arrive.
- **The duplicate window.** JetStream drops a second publish of an id only within the stream's duplicate window (2 minutes in a stream the driver makes; a deployment's stream has its own). With a deadline longer than the window, a try made after the window has passed since the first one that was stored is stored again: the consumer gets the message twice, under one message id, and counts it once.
- **`Ack`** waits and tries again in the same way. **`Receive`** keeps an open stream through a cut and pulls again after the reconnect; a `Receive` opened during a cut is `unavailable` / `engine`.

## Permissions

The user the broker maps the host to needs, on the stream: publish on the subject, and the JetStream API calls `STREAM.INFO` (with `Create`: `STREAM.CREATE`); for a host that consumes, `CONSUMER.INFO` and `CONSUMER.MSG.NEXT` on the consumer and publish on its acknowledgement subjects (`$JS.ACK.<stream>.<consumer>.>`), and with `Create` `CONSUMER.CREATE`. An emitter-only host, such as session, needs the first set alone. A receive-only host (`RoleReceive`) needs the second set alone, and `STREAM.INFO` and `STREAM.CREATE` only when it makes the stream (`Create` with a subject); it publishes nothing on the stream's subject.

## Not tested here

The tests run against the real server, embedded, on one node. A cluster (replicated streams, a leader that moves), the broker's mapping of an identity to a user, TLS, and limits of the account (the stream's size, the maximum payload) are the deployment's to check.
