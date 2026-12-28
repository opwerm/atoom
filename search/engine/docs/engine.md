# The engine of the search drivers

## The tables

| Table | One row for | Columns |
| --- | --- | --- |
| `build` | the database | the digest of the dialect, the words library and the declaration |
| `cursor` | a scope | the revision, the feeder's state |
| `doc` | a document | its number, scope, id, tenant, time, and `f_<field>` for each field of one value |
| `v<i>` | a value of a field declared `many` | the document's number, the value |
| `g<i>` | an element of a group | the document's number, the order, `m_<member>` for each member |
| `part` | a place | the document's number, the order, the part's name and position, and which text it is of (-1: the names); in PostgreSQL also the words |
| `words` | a place (SQLite) | a contentless FTS5 table under the number of the place: the words as written, their base forms, and the words beside it |

`<i>` is the number of the field's name among the sorted names of the declaration. A table or an index takes no name from the declaration: joined names can be equal for two legal declarations, and PostgreSQL cuts a name at 63 bytes. A column can, since it is one prefix on one name of at most 32 bytes.

Every filter of a text value and of a group's text member has an index. A field of one value has none, so a filter on it alone reads the documents of the grant from the newest on until the page is full.

`build` is written in the transaction that makes the tables, so a database that has it has all of them. A database of another build is refused and not changed.

## A write

An `Apply` becomes a list of statements that runs in one transaction. The first moves the cursor, under the condition that it is at the revision the feeder named; when it changes no row, nothing is written. The changes are brought to one for each document before: only the last `put` or removal of a document counts, with the `set` changes after it. Whether a document was there for a `set` is read from the number of rows that a later statement changed. So no statement needs the answer of one before it.

The statements are made as the driver takes them: the places of one document at a time, with the statements that run last written whenever they reach 8 MiB. So a write holds the request, the places of one document and a few MiB of statements, not all that the request becomes. A refusal that only the making of the places finds (a document of too many places, or a request of several documents that writes over `search.RequestBytes`) ends the transaction with nothing written.

That bound is on time. An `Apply` of 180 documents, 61 MiB, whose places take the most words beside them, held at most 538 MiB of heap, and took SQLite half an hour before the bound: it is now refused at its second document. The bound counts what takes the time: the words as written, their base forms, the words beside, and 256 for a place and 128 for a value of a field. Without the last two and the base forms, a request within it took SQLite 4 minutes (23 languages), 100 s (2.6 million places of one word) and 210 s (13 million values).

The longest writes of several documents that the bound lets through took SQLite up to 15 s, into an empty file, on a shared computer of 32 cores under a load of 30 to 40: with English alone and with all 23 languages, over mails of 5 KB, texts of 1 MiB, texts of made-up words, documents of 65,536 places and documents full of values. What fits one request:

| Documents, of made-up words | English | all 23 languages |
| --- | --- | --- |
| mails of 5 KB with their names | 1,000 (the most changes of a request) | 365 |
| texts of 1 MiB as one part | 4 | 1 |
| texts of 1 MiB as 420 parts | 15 | 1 |

## Words

A word is never written into a query as it came. It becomes a **key**: the letters `a` to `z`, digits and everything outside ASCII stay, any other sign becomes a character of Unicode's private use area, and a base form gets a mark in front. Two words have one key only when they are equal, and no key has a sign that FTS5 or a tsquery reads. The text of the query is built from keys in quotes and passed as a value.

- **A word in any form** asks for the written word or one of its keys. The keys of a query are not those of a text ([search/words](../../words/README.md)), so a query goes through `Parse` and a text through `Tokens`.
- **A phrase and a beginning** ask for written words only. A base form begins with its mark, so `nld*` never finds the forms of a language `nld`.
- **In SQLite** the forms are a column of their own. **In PostgreSQL** they have a position of their own, past the last written word, and the label `D`; the written words have their positions and the label `A`. A form at the position of its word would let a phrase find it.
- **The names of a document** are one place, or several when they do not fit (`words.Filling`). A gap stands between two names, so that no phrase passes from one into the next.
- **The words beside a place** ([the rule](../../docs/search-port.md#where-the-words-of-a-query-must-hold)) are keys with a mark of their own before them, so that no question about own words meets them and the lists of the own words are as they were without them. In SQLite they are a third column, in PostgreSQL lexemes without a position. Only words that the place does not have are kept.
- **The cut** is made before the database. PostgreSQL keeps at most 255 positions of a word and none above 16,383, and drops the rest in silence; and it refuses a tsvector of 1 MiB. So there is a third edge, by bytes: with 23 languages and no lists, 4,000 words can have more than 1 MiB of keys. The engine cuts with `words.Cut`, the same as `Words.Prepare`, from the words of a text whose forms it has taken away where the part is exact.
- **Marks** are `words.MarkTokens`, the same as `Words.Mark`: one look at each word of the text. A test holds it to the simple way, every word against every word and key of the query, which takes eight seconds for the largest request.
- **The largest query** has 64 words. With 23 languages declared and none named it has about 2,500 keys. Both databases take it, also with 100 scopes, 100 tenants and 25,600 values in 16 filters beside it (`conformance.RunEveryLanguage`).

## A query

A query of one thing (a word, a phrase, a beginning, or an `OR` of them) asks the own words of the places. A query of several asks the word index one question: each holds in own or beside words, and at least one in own words. Up to four are asked case by case, by the first that is among the own words, `a (b|b') | b a'` for two, where `b'` is the word beside: the lists of the words beside are short where the words are words of texts, so the common case stays the plain intersection. More are asked as all of them anywhere and one among the own, since the cases grow with their square. A phrase of several words is in that question as its words only, since the words beside have no order; each candidate is then held to it: the phrase is in the place itself, or in the names or another piece of the same text of its document. The statement first lists, once for each such phrase, the documents and texts where the phrase stands, and each candidate is looked up in that list by its document and its text. SQLite lists all places of the phrase and looks the candidate up by `in`. PostgreSQL, where the places of common words are many to read, first takes the candidates once, lists the phrase among the places of their documents only, each document read once, and joins the list to the candidates. Asking the places of the document for each candidate took a time of their number squared; asking FTS5 for one row at a time begins the phrase anew at each.

The words give a list of documents, each with its first place and the number of its places. Each document of the list is read by its number and held to the grant, the filters and the page. What a minus hides is a second list. **The grant is in every statement**, in the same condition for hits and counts; the conditions come from one function (`grant`), and a query without words asks for each pair of a scope and a tenant on its own, in the order of an index.

That way is for at most 32 pairs, and only while the statement, which holds the filters once for each pair, has no more parameters than the database takes (32,766 for SQLite, 65,535 for PostgreSQL). Otherwise the scopes and the tenants are two lists and the filters stand once: the largest query of the contract (25,600 values, for example 16 filters, each with 16 conditions of 100) then has some 26,000 parameters.

**The best match** ([the rule](../../docs/search-port.md#the-order)) is one statement too: the list of the words, the newest of them up to the bound and one more, and then the places of those documents, reached by the document's number and never by the word index, to count for each the places that hold each thing and their words. The score is computed in Go, so that both databases order alike. Neither database's own ranking is used: `bm25` of FTS5 and `ts_rank` differ, and FTS5 weighs a word by every document of the index, those of other tenants included. The words of a place are not in a column of ours. SQLite has them beside each row of FTS5 (`words_docsize`), and PostgreSQL in the last position of the `tsvector`: so data that is there has the order with no new build.

Facets, the number of documents included, are one statement, so they are of one state of the data.

**The time grows with the matches**, of every tenant: the list is made before the grant is applied, because neither word index can hold a tenant with a word. The port's page says what that tells a reader who measures.

### A long list of values

A filter with up to 2,000 values is what a host gives for everything that a reader may see. Two things keep it fast:

- **A document's own values are looked up in the list**, not each value of the list for the document. A planner left alone does the second: for a list of which the document has nothing, PostgreSQL then took minutes.
- **A page without words is read in the order of an index and stops when it is full**, unless a short list (up to 100 values) finds the documents first. PostgreSQL has no statistics of these tables ([why](../../postgres/docs/erase.md)), thinks that a tenant has few documents and would sort them all. So the driver switches its sorting off for that one statement.

Measured on 2026-12-27 on a shared computer under a load of 60 to 70: 850,000 documents of one tenant with 1 or 2 of 780 folders each, a page of 50, the best of five.

| The page | SQLite | PostgreSQL 18 |
| --- | --- | --- |
| no filter | 0.2 ms | 0.8 ms |
| 770 folders | 1.7 ms | 2.8 ms |
| 2,000 values, of which 770 exist | 4.1 ms | 6.3 ms |
| the same, and 2,000 others that must not be there | 8.5 ms | 11 ms |
| 2,000 values that no document has: every document is asked | not measured | 1.7 s |
| 10 rare folders, and the 2,000 beside them | not measured | 1.3 s |
| a word of very many documents, no filter | 0.29 s | 0.66 s |
| the same word, 2,000 values, of which 770 exist | 0.46 s | 0.97 s |

A page token is a digest of the build, the query and the position, and then the position in clear. It is no secret and no right: a token that was made up by hand moves a reader only within the grant of the query it is sent with.

## Errors

What the database says of an error may quote a value, so it goes nowhere. The log has the call and the database's code.
