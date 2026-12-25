// Package words is the language work of the search. It cuts a text into words, finds the language of each stretch of the text, and
// gives every word the keys by which its other forms meet it: "children" and "child" both have the key "en:child". It knows no database.
//
// The word lists are a release of their own, named by the digest of its manifest; without them the package works by the stemming rules
// alone. No text and no word is ever logged or put into an error.
package words
