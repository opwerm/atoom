# Vectors of the words library

What any implementation must answer, in any language. JSON files hold `{"cases": [...]}`; offsets are bytes of the UTF-8 text.

| File | What it holds |
| --- | --- |
| `fold.tsv` | a word, a tab, the word folded. The word lists hold the same file |
| `stem.tsv` | a language, a word in small letters, its stems (Snowball 3.2.0), folded, with spaces between |
| `base.tsv` | a language, a folded word, its base words from `lists/` with spaces between, or `-` if the list does not know it |
| `text.json` | a text, its hint, and its tokens: `[exact, start, end, [keys]]`. It holds the splitting, the detection and the keys at once |
| `query.json` | a query and its languages, and the parsed form or the name of the error |
| `mark.json` | a query, a text, and the pieces found: `[start, end]` |
| `cut.json` | a text written as `[word, times]` pairs, and the number of words of each place |

`lists/` is a small release of word lists, made by `testdata/small` of the word lists' repository from words of our own; `digest` in each
JSON file names it. Every file is written with the languages `en`, `ru` and `nl` declared, in this order.

The detector counts in 64-bit floating point. No case is near a border, so the last digits of a logarithm do not matter.

`go test -run TestVectors -update` writes the expected answers again: read the difference before you keep it.
