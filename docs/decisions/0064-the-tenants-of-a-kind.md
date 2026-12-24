# 0064. The tenants that hold a kind are listed under a verb of their own

Status: accepted, 2026-12-24 (owner decision). It extends [0028](0028-the-state-block-and-its-registry-of-kinds.md).

## Context

`List` of the state block takes one tenant. No call says which tenants there are, so a job that must read every item of a kind, such as a backup, has to learn the tenants somewhere else, and a tenant that list misses is missing from the backup with no error.

The keys at a driver are `<scope>/<tenant | ->/<kind>/<id>`, in order, and the store port's `Query` pages by key: a page token is a key under the prefix, the page starts after it, and the key need not be there. So the block can step from tenant to tenant with the port as it is.

## Decision

`StateService.ListTenants` names the tenants that hold items of one kind, a page at a time.

- **The promise.** A walk, from an empty page token to an empty next page token, names once every tenant that held a live item of the kind for the whole walk. A tenant made during the walk may be missing; one that holds none any more may be named.
- **The walk** reads one key at a time, linearizably, and goes on from the start of the kind in that tenant or from the end of the tenant, whichever is ahead. It costs one or two reads a tenant, however many items the tenant has. The comparison is on whole keys, with the `/` that ends each part: `job-old/` sorts before `job/`.
- **A call is bounded**: at most 250 reads, a page of 100 tenants unless asked otherwise and at most 500. A page can be short or empty; only an empty next page token ends the walk.
- **The kind** is one of a tenant or of either scope: durable, temp or counter. An either kind's items with no tenant are named by the empty tenant, as `List` takes it. A kind with no tenant, a config and a secret kind among them, is `invalid_argument`/`address` at `kind`.
- **The rules hook** is asked first, with the verb `ListTenants` (`list_tenants` in a rules file). An allow of `List` does not include it. There is no default allow.
- **Own ids.** For a caller allowed its own ids only ([record 0031](0031-an-allow-to-the-callers-own-ids.md)), and for every caller of a self-scoped kind, the walk names the tenants in which the caller's own ids are, so it says no more than the caller's listings do.
- **Expiry** is the store's: an item past it is not seen. The walk does not read values, so the tenant of a lease kind may be named while the store keeps an ended lease ([record 0042](0042-the-lease-form-of-a-temp-kind.md)); its listing is then empty.
- **The page token is sealed** (AES-256-GCM) with a key the block draws at its start, bound to the caller and the kind, and good for five minutes. The position of a walk can hold the name of a tenant that does not hold the kind, and a token of `List`, which is bound and not sealed, would show it.
- **A key in the scope that is not an address**, or a store that does not go forward, ends the call with `unavailable`/`engine`: a walk that cannot be complete does not look complete.

The store port and its drivers do not change.

## Consequences

- A backup walks the tenants and lists each one. It is not a snapshot: the tenants and their items are read at different moments.
- The bound counts the calls of the store port. Inside one call a driver reads past expired items it has not freed yet, two at a time in `store/dynamodb`, so a long run of them in one tenant makes that call slow.
- A token is good only at the instance that made it. After a restart, or behind an address that spreads calls over several instances, the token is `schema` at `page_token` and the walk starts again. A key the host gives would lift this, and can be added.
- The number of empty pages, and the length of a token, tell a caller roughly how many other tenants there are, and how long a name is; never a name.
- A host that allows every verb that does not write (`Verb::writes`) allows this one from the release that has it. A host that names the verbs it allows refuses it until it is named.
- A program that implements the generated Rust trait `StateService`, a fake in a test for example, gains a method to write.

## Roads not taken

| Road | Why not |
| --- | --- |
| `List` with no tenant answers every tenant's items | an empty tenant already means the items with none, and an allow of `list` would come to give every tenant away |
| A new call of the store port that lists prefixes | every driver would have to change; one or two reads a tenant are enough |
| An index of the tenants, kept by the writes | a second record that can disagree with the items, and a migration for every store there is |
| Refusing a caller that is kept to its own ids | `List` and `Watch` narrow; the same allow would mean two things |
| Hiding a lease kind's ended leases | the walk would read every item of the kind instead of one key a tenant |
