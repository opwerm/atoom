# 0098. A page is cut into blocks before it is read

Status: accepted, 2026-12-30 (the owner's decision). Built, in 0.40.0: [`convert/scan-blocks`](../../convert/scan-blocks/README.md). It adds to [0071](0071-ai-is-a-port-for-each-task.md), and uses the port of [0068](0068-convert-is-a-port.md) as it is.

## Context

`convert/scan-openai` gives a model a whole page. A small model, which a machine at home can run, reads a block of a page far better than a whole page: a paragraph, a table, a formula. It loses the order of columns, skips parts, or gets stuck on a full page.

Finding the blocks and their reading order is a model of its own. It is not a vision model with the OpenAI shape, and the runtime that runs it, with the picture work around it, is native code.

## Decision

1. **A new driver of the convert port, `convert/scan-blocks`.** It has the page cut into blocks, asks the model for one block at a time, and joins the texts in reading order. `convert/scan-openai` stays for a model that reads whole pages well. The contract does not change.
2. **The blocks are found by a layout server of its own**, over HTTP: `POST /v1/layout` with the picture as it is, and in the answer the upright size, the pieces in reading order with their boxes, and a `build`. Our Go drivers are built without C ([0004](0004-multi-architecture.md)), so the runtime of the layout model does not go into one.
3. **The server only says where the blocks are; the driver cuts.** The picture that a model reads is made in one place, and the server sends no picture back.
4. **The host states the build of the layout server** (`--layout-build`), and an answer of another build is refused as `engine`. So the `build` of the driver stays true without a call at its start.
5. **The source may travel as far as the further of the two servers.** The capabilities say the wider reach, and both destinations in the one field of the contract.
6. **A piece that cannot be read does not end the page:** a loop, a refusal of that piece (400) or an empty answer leaves `text_unread`, a token limit `text_cut`. A server that is away, busy, slow or refuses the credential ends the whole page, because the other pieces would fail too.
7. **A table becomes rows with a tab between cells.** The port carries text, and a host that searches needs the words of a cell, not their markup.

## Consequences

- A host runs two servers, and keeps `--layout-build` in step with the layout server.
- A page takes one request to the model for each block, so its time is that of all of them; the wall time is for the page.
- After a hang-up on a loop the tokens of that piece are not known, so `usage` of the page is unset.
- A block that the layout server does not find is not read, and nothing says so.

## Roads not taken

| Way | Why not |
| --- | --- |
| cutting inside the driver | the layout model's runtime is native code; our Go drivers are built without C |
| the whole page in one request | a small model reads it far worse |
| the server cuts the picture and returns the pieces | the answer would carry the picture again, and what the model reads would be made by the server, not by the driver that holds the limits |
| a port of its own for layout | one consumer; the HTTP call is small, and a port can follow a second one |
