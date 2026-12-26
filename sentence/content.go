package sentence

import (
	"regexp"
	"unicode"
	"unicode/utf8"
)

// The forms that no text that is sent may have (record 0073: no link, code, token or secret). They are a guess by patterns: a short
// code, a password or a secret with no known form passes a loose template. The rule that holds is what a caller puts into a field.
var links = []*regexp.Regexp{
	// A scheme with an authority, and the schemes without one that a client makes clickable.
	regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://`),
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:mailto|tel|sms|tg|data|javascript|magnet|geo|xmpp|sips?|facetime|skype|otpauth|file|bitcoin|ethereum|intent|market):[^\s]`),
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])www[.。．｡]`),
	// A name that a client makes clickable: labels and a last label of letters. An IP address and a version end in digits.
	regexp.MustCompile(`(?i)[\p{L}\p{N}_-][.。．｡](?:xn--[a-z0-9-]{2,}|\p{L}{2,})`),
	// A name of a person or a bot that a chat client makes clickable.
	regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])@[A-Za-z][A-Za-z0-9_]{3,}`),
}

var secrets = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,40}-----`),                         // PEM, private keys among it
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*`), // JSON web token
	regexp.MustCompile(`(?:^|[^A-Za-z0-9])gh[pousr]_[A-Za-z0-9]{20,}`),            // GitHub
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),                            // GitHub
	regexp.MustCompile(`glpat-[A-Za-z0-9_-]{16,}`),                                // GitLab
	regexp.MustCompile(`(?:^|[^A-Z0-9])(?:AKIA|ASIA)[0-9A-Z]{16}(?:$|[^A-Z0-9])`), // AWS access key id
	regexp.MustCompile(`xox[abposr]-[A-Za-z0-9-]{10,}`),                           // Slack
	regexp.MustCompile(`(?:^|[^0-9])[0-9]{5,12}:[A-Za-z0-9_-]{30,}`),              // Telegram bot token
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`),                                  // Google API key
	regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-[A-Za-z0-9_-]{20,}`),                 // model providers
	regexp.MustCompile(`(?:^|[^A-Za-z0-9])[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`),  // Stripe
	regexp.MustCompile(`(?i)AGE-SECRET-KEY-1[0-9A-Z]{20,}`),                       // age
}

// Unsafe says that text has the form of a link or of a well-known token or private key.
func Unsafe(text string) bool {
	for _, set := range [][]*regexp.Regexp{links, secrets} {
		for _, r := range set {
			if r.MatchString(text) {
				return true
			}
		}
	}
	return false
}

// Printable says that s is valid UTF-8 and holds printable characters only, and line feeds when lines is set: no other control
// character, no line or paragraph separator, no character that turns the direction of text or has no width.
func Printable(s string, lines bool) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '\n' && lines {
			continue
		}
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
