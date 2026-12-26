package notify

import (
	"regexp"
	"strings"
)

var (
	// The local part has no quoting, no space, and none of "%", "!" and "@", which mail systems have read as routes.
	localForm  = regexp.MustCompile(`\A[A-Za-z0-9_+-]+(\.[A-Za-z0-9_+-]+)*\z`)
	domainForm = regexp.MustCompile(`\A([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z][A-Za-z0-9-]{0,61}[A-Za-z0-9]\z`)
)

// MailAddress checks that s is one plain mail address: ASCII, a local part of letters, digits, ".", "_", "+" and "-", "@", and a
// domain of names; no display name, no angle brackets, no list, no comment, no line break. It returns it with the domain in lower
// case, and the domain.
func MailAddress(s string) (address, domain string, ok bool) {
	if len(s) > 254 {
		return "", "", false
	}
	local, domain, found := strings.Cut(s, "@")
	if !found || len(local) > 64 || !localForm.MatchString(local) || !domainForm.MatchString(domain) {
		return "", "", false
	}
	domain = strings.ToLower(domain)
	return local + "@" + domain, domain, true
}

// MailDomain says that s is a domain of the form [MailAddress] accepts.
func MailDomain(s string) bool { return len(s) <= 253 && domainForm.MatchString(s) }
