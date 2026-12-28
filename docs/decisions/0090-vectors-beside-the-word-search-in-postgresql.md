# 0090. Vectors beside the word search, in PostgreSQL

Status: accepted, 2026-12-28 (the owner's decision). Built, in 0.37.0. It adds to [0067](0067-search-is-a-port-of-its-own-beside-index.md) and [0078](0078-embed-and-rerank-are-two-ports.md), and changes one rule of 0078: its section 2 left the vectors to each host's own query, "if two hosts write the same query, a later record can move it into atoom". This is that move, for PostgreSQL.

## Context

A search by meaning compares the vector of a question with the vectors of what a host keeps ([`embed`](../../embed/README.md) makes them). The host of a word search would have to keep them in a database of its own and put the same grant and filters on them a second time. Two copies of who may see what are two places to get it wrong. The search already holds them, in the same database.

## Where the call lives

| Way | Pro | Contra |
| --- | --- | --- |
| **a small port beside the search**, in the same proto package: `SearchVectorWriteService`, `SearchVectorReadService`, served by the driver of the words | the grant, the filters and the removal are those of the words, in one database and one transaction; a driver without vectors serves nothing new; the four calls of the search do not change | the driver has two more services |
| new calls and changes inside `SearchWriteService` and `SearchReadService` | one service on each side | vectors come later than texts, from another program, which would fight the feeder for the cursor; every driver would have to refuse them |
| a module and a database of its own | free of the search | a second copy of tenants, fields and removals |

**Chosen: the port beside.** The write side and the read side stay on two sockets. `Capabilities.vectors` of the search says whether a driver serves it.

## Rules

- **A space and a kind.** A vector belongs to a space, the string that `embed` answers with (model and settings), and to a kind of input, text or picture. Only vectors of one space and one kind are ever compared: between texts and between pictures the similarities of one question lie in different ranges. A space and kind has one length, that of its first vector.
- **A change of model is a new space** beside the old one. The host fills it, then asks in it, then drops the old one.
- **Several vectors for one document,** one for each part that the host cut, each with the name and number of its part. A write replaces all vectors of the document in that space and kind.
- **The same grant and filters as the words,** applied before the limit. A reader gets the nearest of the documents that it may see, as if there were no others. A document counts once, with its nearest vector.
- **Removed with the document.** A put replaces a document and drops its vectors; a removal drops them; fields that are set keep them.
- **No old vector on a new text.** A vector takes long to make, and the document can change meanwhile. The writer asks `Pending`, which gives documents without a vector, each with a stamp, *before* it reads their texts. It writes each with its stamp. A document that was put again since has another stamp: nothing is written for it and it is pending still. The same call fills a new space.
- **Exact first.** By default every admitted vector is compared: the answer is right, and the time grows with their number.
- **An approximate index is an option of the driver** (pgvector's [HNSW](https://github.com/pgvector/pgvector#hnsw), for spaces of at most 2,000 numbers). It is asked only when a query admits more than 5,000 documents: for fewer, measured over 20,000 vectors, comparing them all was faster and missed nothing. Its limits are said on the driver's page: it may miss some of the nearest, and which ones can depend on vectors that the reader may not see, because the graph is built over all of them. It never returns such a document and never fewer documents: when the index gives fewer than asked, the driver asks again the exact way. A host for which that dependence or its timing matters leaves it off.
- **pgvector is optional.** The driver does not install it. Without it the word search works as before, and every vector call is refused with `unimplemented`, reason `rule`.
- **Not part of the build.** The vector tables are made beside those of the words; data of an earlier driver gets them with no new build.
- **Nothing is logged** of a vector. `Erase` writes the vector tables again with the others.
- **Joining words and meaning** stays with the host. atoom gives one small pure function, reciprocal rank fusion: a document scores by the sum of 1/(k + its place) over the lists it is in ([Cormack, Clarke and Büttcher, 2009](https://doi.org/10.1145/1571941.1572114)). It uses places only, since the numbers of two lists do not compare. 0078 warns that a rule that looks safe can do worse than vectors alone: a host measures it on its own questions.

## Installation shapes

The vectors are a part of search/postgres and run where it runs, as a library or as its program ([installation shapes](../installation-shapes.md)). They need pgvector in the database; a database without it keeps the word search.

## SQLite

SQLite gets no vector index now. Its driver answers `Capabilities.vectors` false and serves no vector service. An extension for it would be a new dependency in C or a young one.

## Not done

A conformance kit for the two services: there is one driver, and its tests hold it. A second driver brings the kit.
