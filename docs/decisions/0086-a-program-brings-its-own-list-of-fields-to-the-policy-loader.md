# 0086. A program can bring its own list of fields to the policy loader

Status: accepted, 2026-12-27 (the owner's decision). It adds a mode to [0019](0019-the-policy-bundle-and-its-loader.md); a bundle that brings its schema works as before.

## Context

By record 0019 the policy bundle holds the schema beside the policies, and the loader checks the policies against it. But what a decision really gets, its types, actions and fields, is written in the program. The two can differ, and one difference is silent.

The file declares a field `secret` in the context, and holds `forbid (principal, action, resource) when { context has secret && context.secret }`. The program never sends `secret`. The policy is valid against the file's schema, it loads, and **it forbids nothing**. Nobody sees it (tried, and kept as a test).

Strict validation against the program's list would not find all of it either: for Cedar, `context has secret` is only false when nothing declares `secret`, and what stands behind the `&&` is then not looked at.

## Decision

1. **`Options.Schema` is the program's own schema**, in the Cedar schema syntax. With it, policies and requests are checked against that schema only. The file may leave `schema` out; one that it has is not used.
2. **A policy that reads a field, or tests it with `has`, is refused when no request that its head names can have that field.** The head counts: `forbid (principal is Program, …) when { principal has email }` is refused when only a `User` has an email. Fields inside a declared field are followed. A condition such as `principal is Program` in the body does not narrow it.
3. **A tag is refused always,** also one that the schema declares. Its name is a value, so a name that the program never sets cannot be found when the policy loads.
4. **The fault is of the class `validation`**, with the id of the policy and the name of the field. The whole document is refused and the set in force stays, as for every fault.
5. **A decision has three answers** beside allow and deny: *forbidden*, *nothing said* and *allowed*. A program that shows a thing when one of its places is allowed and none is forbidden needs the difference. A policy that failed while it was asked makes it *forbidden*: Cedar skips such a policy, and it may have been the one that forbids. *Forbidden* is the zero value.
6. **The loader says since when the set in force is an older one**, and why, for an alert.

The Go module and the Rust crate do the same, and both run one file of cases ([`own-schema.json`](../../policy/testdata/own-schema.json)). How they find a missing field differs: Go follows the names through the resolved schema, which `cedar-go` gives; Rust asks `cedar-policy` itself, with a probe that has the head of the policy and the body "the request has this field", and takes the warning that it can never hold.

## Consequences

- A deployment cannot add an action or a field in its policy file. A program that lets it (an HTTP method, for example) takes it from its own settings and adds it to the schema text before it starts the loader.
- The digest of a set stays the digest of the document. The schema belongs to the version of the program, which the program logs.
- Without the option nothing changes, the silent `forbid` included.
- In Rust a template is held to the same rule. The values of its links do not narrow the types.

## Roads not taken

- **Compare the two schemas** and refuse a file whose schema differs. A field that no policy reads does no harm, and every new field in the program would need all files changed on the same day.
- **Turn every policy that can never hold into a fault.** `when { false }` is how a person switches a policy off.
- **One call that asks for many resources at once.** Nearly all the time is the engine's own, so it would save little: 800 decisions over 50 policies take about 7 ms on a desktop processor.
