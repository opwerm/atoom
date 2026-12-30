# 0100. Which generation of a data key is the current one

Status: accepted, 2026-12-30 (the owner's decision). Built. It is how the [`seal`](../../blocks/seal/README.md) block chooses among the generations of a data key, in every form that it keeps them in. It replaces how earlier versions chose.

## Context

A data key has generations. Every instance that holds it can make the next one, and somebody who can write the store can add, remove and put back items. An instance has to choose which generation it seals under from what the store says, and that choice has to stay good after items come and go.

## Decision

1. **A generation is taken when it is near enough to the ones below it:** from the lowest that an instance can open, each at most 1024 above the greater of the base and the highest taken so far. The current generation is the highest taken.
2. **The base** is the greatest of 1, the least generation that the host's options name for the line, and the highest generation that the process has taken and opened or made.
3. **A current generation below the base refuses seals** (`unavailable`, reason `rotate`) until a rotation, or until such a generation is there again. A rotation makes the lowest number with no item above the base and the current one, at most 1024 above.
4. **A rotation says whether it is finished:** not when something stands within 1024 above the generation it made, or when the generation asked for has a mark.
5. **What the process has taken stays with it** until it ends. So does the fact that an item did not open, until `Forget`.

The whole rule, with its cases, is on [the block's page](../../blocks/seal/docs/seal-block.md#which-generation-is-the-current-one).

## Changed behaviour

These reverse what earlier versions did. A host reads them before it updates.

- **The highest generation is no longer the current one.** One that stands more than 1024 above the others is passed over.
- **A least generation makes no key by itself.** `Seal` and `Mac` no longer move a line to `MinGeneration`: they are refused until a `Rotate`. That holds for a new line too, so with a least generation above 1 every new scope waits for one rotation.
- **A node without a wrap of the newest generation now seals under an older one** that it can open, when its process has not taken the newest.
- **A rotation is no longer refused for what a process merely held**, and a number is no longer passed over because a key of it was in memory: the base is one rule for every form.
- **An item that did not open stays closed for the process**, not for a part of the cache's time to live.
- **Under the root, a generation below the base is not used** when the newer one does not open.
- **A host that offers no `Rotate`** has a refusal that only a restart, or the item coming back, ends. It should offer `Rotate` to its operator.
- `Options.MinGeneration` is at most `MaxMinGeneration`.

## Consequences

- An item near above costs a rotation and at most 1024 numbers.
- A process keeps one number for each line it has taken, with no limit, in memory. An entry that was dropped would make the process one that had never seen the line.
- Instances with different bases can use different generations for a time.
- Update all instances in one go. Until then, change no list and no least generation, and rotate only on an updated instance.

## Roads not taken

| Road | Why not |
| --- | --- |
| Take the highest generation | The choice would rest on one item alone. |
| Write the current generation in an item of the store | Who can write the store can write that item too |
| The block rotates by itself when a generation is missing | Whoever deletes items would drive the numbers up and the instances apart |
| Refuse a rotation that is not finished | The key is made already, and the next call would not make it again |
| An error for a rotation that is not finished | An answer without the positive field `finished` never says finished, and the call did what was asked |
| Remember what was taken in the store | The rule reads the store, and cannot also check itself against it |
| Bound the memory of what was taken | A full memory would forget lines, and the rule would no longer hold for them |
