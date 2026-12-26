# sentence

What the [notify](../notify/README.md) and [ask](../ask/README.md) ports share: a configured sentence with typed fields, and the rules around it ([record 0073](../docs/decisions/0073-notices-and-questions-are-two-ports-and-telegram-is-a-module-with-drivers.md)). Go module `atoom.id/sentence`, a shared library and not a port.

| Part | What it does |
| --- | --- |
| `Compile`, `Compiled` | checks a template at start, checks the values of a call, chooses the locale, renders |
| `Unsafe`, `Printable` | the forms of links and well-known secrets that no sent text may have |
| `Limiter`, `Rate` | token buckets in memory, several taken together or none |
| `Memory`, `Hasher`, `ValidKey` | idempotency keys in memory, per caller; hashes with a key of the process |
| `ReadConfig`, `CheckCallers`, `Caller` | the strict configuration, and who a caller is |

It depends on [`strictjson`](../strictjson/README.md) and [`socket`](../socket/README.md).
