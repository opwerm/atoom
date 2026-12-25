package model

import "atoom.id/common/cleantext"

// Clean makes text of a model fit an answer, as [cleantext.Clean] does: it removes bytes that are not UTF-8, every control
// character but line feed and tab, and U+115F, U+1160, U+202A to U+202E, U+2060 to U+2064, U+2066 to U+206F, U+3164, U+FEFF,
// U+FFA0, U+1D173 to U+1D17A, U+E0000 to U+E007F and U+E0100 to U+E01EF; U+2028 and U+2029 become a line feed. Everything else
// stays.
func Clean(s string) string { return cleantext.Clean(s) }
