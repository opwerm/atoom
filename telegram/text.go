package telegram

// MaxMessage is the longest text of a message, as Telegram states it (Bot API, "sendMessage").
const MaxMessage = 4096

// UTF16Len is the length of s in UTF-16 code units, the unit of Telegram's offsets and the longest way it could count a length: a
// character outside the basic plane, such as an emoji, is two.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}
