# search/words

The language work of the [search port](../docs/search-port.md): it splits a text into words, folds them (case, accents, compatibility forms), says where each is in the text as it was sent, and gives its base forms, which carry their language (`en:contract`). It implements `search.Words`. No database takes part in it.

| | |
| --- | --- |
| Go module | `atoom.id/search/words` (requires the port and `golang.org/x/text`) |
| Library | `words.New(words.Options{Languages: []string{"en", "nl", "ru"}})` |
| Languages | `en`, `nl`, `ru`, by the stemming rules of [Snowball](https://snowballstem.org/) 3.2.0 (`internal/snowball`, generated, [BSD licence](internal/snowball/COPYING)) |

This is the first form of the library. What is still to come ([record 0063](../../docs/decisions/0063-search-is-a-port-of-its-own-beside-index.md)): word lists, which find `kocht` for `kopen` where the rules cannot, more languages, and the language of each paragraph. Until then a text without a hint is taken to be in every language the library was opened with.
