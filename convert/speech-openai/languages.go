package speechopenai

import "strings"

// languages are the codes and English names of the languages a server may name. Another language is sent as none and reported
// as none.
var languages = map[string]string{
	"ar": "arabic", "az": "azerbaijani", "be": "belarusian", "bg": "bulgarian", "bn": "bengali", "ca": "catalan", "cs": "czech",
	"da": "danish", "de": "german", "el": "greek", "en": "english", "es": "spanish", "et": "estonian", "fa": "persian",
	"fi": "finnish", "fr": "french", "he": "hebrew", "hi": "hindi", "hr": "croatian", "hu": "hungarian", "hy": "armenian",
	"id": "indonesian", "it": "italian", "ja": "japanese", "ka": "georgian", "kk": "kazakh", "ko": "korean", "lt": "lithuanian",
	"lv": "latvian", "nl": "dutch", "no": "norwegian", "pl": "polish", "pt": "portuguese", "ro": "romanian", "ru": "russian",
	"sk": "slovak", "sl": "slovenian", "sr": "serbian", "sv": "swedish", "th": "thai", "tr": "turkish", "uk": "ukrainian",
	"ur": "urdu", "uz": "uzbek", "vi": "vietnamese", "zh": "chinese",
}

func known(code string) bool {
	_, ok := languages[code]
	return ok
}

// code is the tag of a language as the server names it, or "".
func code(named string) string {
	named = strings.ToLower(named)
	if known(named) {
		return named
	}
	for c, name := range languages {
		if name == named {
			return c
		}
	}
	return ""
}
