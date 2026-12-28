# Names for the callers in a policy

Each program has its own schema: its own types, actions and fields ([record 0011](../../docs/decisions/0011-cedar-as-a-library.md)). But every program is called by the same three kinds of callers. This page proposes one way to name them, so that a person who reads the policies of two programs reads the same words. It is advice, not a format: the loader does not check it.

| Caller | In the schema | How it is named |
| --- | --- | --- |
| **A person** | `User`, in `Group` | by the id at the service that signed them in, **always with that service**: the id is unique only there. Policies name groups, not persons |
| **An agent that works for a person** | the person stays the principal; the agent is a field of the context, `agent` | by the id of the agent, as the service that signs people in knows it. The field is absent for a person who works alone |
| **A program** that works for nobody in particular | `Workload`, a type of its own | by one fixed form, for example a SPIFFE id |

```cedar
entity Group;
entity User in [Group] { issuer: String };
entity Workload;
entity Folder;
action read appliesTo { principal: [User, Workload], resource: [Folder], context: { agent?: String } };
action change appliesTo { principal: [User], resource: [Folder], context: { agent?: String } };
```

```cedar
// Everybody in the group may read and change.
permit (principal in Group::"family", action, resource);
// An agent may read for them, and never change.
forbid (principal, action == Action::"change", resource) when { context has agent };
```

**An agent has no right of its own.** It may do what the smallest of three allows: what the program may do, what the person may do, and what the person agreed to for this agent. The service that makes the agent's token works that out. The program that receives the token can only make it smaller, never larger.

**The agent is not always the client.** The client of a token is the program that asked for it, and that can be a server in front of the agent. A program that needs both gives the server a field of its own, such as `client`, and never puts it into `agent`.

**Ask first whether the field is there** (`context has agent`). It is optional, and a policy that reads an absent field fails; a `forbid` that fails forbids nothing.
