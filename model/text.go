package model

import "atoom.id/common/cleantext"

// Clean makes text of a model fit an answer, as [cleantext.Clean] says: no control character but line feed and tab, none of the
// characters that turn the direction of text or that show as nothing.
func Clean(s string) string { return cleantext.Clean(s) }
