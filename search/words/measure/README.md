# Measurements

Measured 25 December 2026 with the release `d08755c8182dd1c2…` of the word lists, on a shared machine with four threads.

## Texts

Only for measuring; none is part of this repository but the last three, which we wrote ourselves.

| Text | Version | Licence |
| --- | --- | --- |
| [Tatoeba by OPUS](https://opus.nlpl.eu/legacy/Tatoeba-v2023-04-12.php) | v2023-04-12 | CC BY 2.0 FR |
| Tatoeba's own export for Slovenian, `downloads.tatoeba.org` (the `sl` file of OPUS holds Slovak) | sha256 `e6a063cf…654` | CC BY 2.0 FR |
| [Universal Dependencies](https://universaldependencies.org): English EWT, Dutch Alpino and LassySmall, Russian GSD and Taiga | `491be069`, `cc9c460a`, `75b44e6d`, `71b92ce4`, `445ea57e` | CC BY-SA 4.0 |
| `pairs.tsv`, `everyday.tsv`, `mixed.tsv` | 50 pairs, 120 pairs, 40 messages | as this package |

## Run

```
python3 -I samples.py CORPORA 1 test.tsv      # half 0 is for setting the numbers of the detector, half 1 for measuring
WORDS_LISTS=… WORDS_DIGEST=… WORDS_CORPORA=… WORDS_PAIRS=… go test -v -run 'TestPairs|TestTreebanks|TestForeign|TestDetector|TestMixed|TestStrangers|TestCost|TestLoad' ..
cd measure && go run . CORPORA/test.tsv       # the two public detectors, a module of its own, which is not in this repository
```

`WORDS_LISTS` is a release, `WORDS_PAIRS` the `pairs/` of the word lists' repository. Without them these tests are skipped.

## Forms that meet

Found, with the languages detected:

| | 3 declared | 5 declared | 23 declared | rules alone (3 / 5 / 23) |
| --- | --- | --- | --- | --- |
| 50 pairs in en, ru, nl, de, es | (30 of them) 30 | 50 | 50 | 12 of 30 / 27 / 29 |
| 120 everyday pairs in en, ru, nl, in a sentence | 120 | 120 | 120 | 67 / 69 / 75 |
| the same, each word alone | 118 | 118 | 119 | 67 / 69 / 75 |

With more languages declared, more words meet, wrong ones included.

One of the 120, `nachts` and `nacht`, was missed at first and is now in our own list. The set is therefore no longer blind.

Against the bases that people wrote in the treebanks, 2,000 most common words; "found" counts occurrences, "wrong" counts words that meet one
with another base (much of it is derivation, such as participles, which the treebanks count as words of their own):

| | en found / wrong | nl | ru |
| --- | --- | --- | --- |
| list, rules only for unknown words (chosen) | 89.9 / 13.1 % | 96.0 / 28.5 % | 99.5 / 47.5 % |
| list and rules together | 90.0 / 33.7 % | 96.9 / 51.4 % | 99.8 / 71.8 % |
| rules alone | 52.2 / 26.1 % | 40.2 / 36.5 % | 75.2 / 58.6 % |

Common words that meet a wrong word **through another language**, in a sentence, with detection:

| Declared | en | ru | nl | es | de |
| --- | --- | --- | --- | --- | --- |
| 3 | 0.05 % | 0.05 % | 1.08 % | | |
| 5 | 0.30 % | 0.05 % | 1.33 % | 1.40 % | 1.37 % |
| 23 | 0.45 % | 0.15 % | 1.74 % | 1.86 % | 1.52 % |
| 5, without detection | 38.1 % | 0.25 % | 36.15 % | 9.7 % | 31.75 % |
| 23, without detection | 64.95 % | 11.55 % | 62.55 % | 54.95 % | 58.85 % |

The same words with nothing around them: 2.6 % (en) and 4.55 % (nl) with 3 declared, 17.4 % and 16.4 % with 23.

## Detection

The text's best language is the right one, in %, for texts of 1, 2, 3 and 5 words:

| Declared | | en | nl | all declared |
| --- | --- | --- | --- | --- |
| 3 | this package | 89.0 98.2 99.5 100 | 90.2 98.2 99.8 99.8 | 93.0 98.8 99.8 99.9 |
| | lingua-go 1.4.0 | 93.2 97.0 99.8 99.8 | 85.0 95.5 98.5 99.8 | 92.8 97.5 99.4 99.8 |
| | whatlanggo 1.0.1 | | | 79.2 88.1 92.7 97.6 |
| 23 | this package | 62.5 94.0 98.5 100 | 70.5 94.2 99.2 100 | 58.7 80.2 87.1 92.1 |
| | lingua-go | 55.8 81.5 93.0 99.0 | 65.8 77.8 92.5 99.8 | 57.4 75.0 83.5 89.8 |
| | whatlanggo | | | 35.4 48.7 56.6 69.4 |

- The word shares behind our table come from subtitles, the samples from Tatoeba: two different collections.
- The right language is among those given: one word 99.5 % (3 declared), 92.5 % (23).
- Mixed messages: 98.1 % of the words of `mixed.tsv` have the right language among theirs; two sentences on one line 99.7 %.
- A text in a language that was not declared, 3 declared, words taken for a declared one: 34.5 % at one word, 11.4 % at two, 3.5 % at three,
  0.8 % at five.
- Memory: our table 4.5 MB; lingua-go 64 MB (3) and 423 MB (23). Words a second: lingua-go 114,000 and 36,000, whatlanggo 195,000 and 83,000.

## Cost

| | 3 declared | 23 declared |
| --- | --- | --- |
| Open the lists | 17 ms | 46 ms |
| Memory of the lists and the table | 12.0 MB | 32.5 MB |
| A full cache of 50,000 words | 17 MB | 18 MB |
| Words a second in `Prepare`, one goroutine | 312,000 | 243,000 |
| The same without a cache | 92,000 | 73,000 |
| Keys for a word of a text, likeliest language only | 2.29 | 2.29 |
| … every likely language (chosen) | 2.29 | 2.31 |
| … every declared language, no detection | 3.38 | 20.36 |
| Keys for a word of a query with no language named | 4.4 | 37.6 |
