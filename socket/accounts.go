package socket

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ServiceAccount is one entry of the list of [AllowServiceAccounts]: a Kubernetes service account and the words the host gives it.
type ServiceAccount struct {
	Namespace string // the namespace, as the token says it
	Name      string // the name of the service account; never "default"
	// Words are words of the host's own choice ("reader", "writer", the name of a component). They mean nothing to this package: the
	// handler reads them with [WordsFromContext] and decides what each may call.
	Words []string
}

type accountID struct{ namespace, name string }

type wordsKey struct{}

// AllowServiceAccounts is [AllowCaller] over a list: it admits a caller whose verified token is of one of the accounts, and refuses
// every other with the reason "caller", as a rule of AllowCaller that returns [ReasonCaller] does. The handler of an admitted call
// reads the words of its caller with [WordsFromContext].
//
// The list names callers and no procedures: what a word may call is the handler's to decide, so a listed account may call every
// procedure that the handler does not refuse.
//
// Only a workload of a token is matched. A process on a UNIX socket, a machine and a workload of a SPIFFE certificate are refused,
// also when their namespace and name read as a listed account. A host with its own Authenticator is matched by the namespace and
// name it returns, when it returns no Host, no Cluster and no "spiffe:" issuer.
//
// It returns an error, for the host to end the start with, for an empty list; a namespace or a name that is no name of Kubernetes,
// a wildcard among them; the account "default", which every pod has that names none; an account listed twice; an account with no word;
// an empty word; and a word twice for one account. Two accounts may have the same word. With an error the Allow it returns admits
// nobody, and [ServeTLS] refuses it. The list is copied: a later change of accounts changes nothing.
func AllowServiceAccounts(accounts []ServiceAccount) (Allow, error) {
	fail := func(format string, args ...any) (Allow, error) {
		return AllowUIDs(), fmt.Errorf("socket: AllowServiceAccounts: "+format, args...)
	}
	if len(accounts) == 0 {
		return AllowUIDs(), errors.New("socket: AllowServiceAccounts: the list is empty")
	}
	list := make(map[accountID][]string, len(accounts))
	for _, a := range accounts {
		switch {
		case !kubernetesName(a.Namespace, false):
			return fail("the namespace %q is not a name of Kubernetes (there are no wildcards)", a.Namespace)
		case !kubernetesName(a.Name, true):
			return fail("the service account %q is not a name of Kubernetes (there are no wildcards)", a.Name)
		case a.Name == "default":
			return fail("%s/%s: the account \"default\" is every pod's that names none: give the caller an account of its own", a.Namespace, a.Name)
		case len(a.Words) == 0:
			return fail("%s/%s has no word", a.Namespace, a.Name)
		}
		id := accountID{a.Namespace, a.Name}
		if _, twice := list[id]; twice {
			return fail("%s/%s is listed twice", a.Namespace, a.Name)
		}
		for i, w := range a.Words {
			if w == "" {
				return fail("%s/%s has an empty word", a.Namespace, a.Name)
			}
			if slices.Contains(a.Words[:i], w) {
				return fail("%s/%s has the word %q twice", a.Namespace, a.Name, w)
			}
		}
		list[id] = slices.Clone(a.Words)
	}
	words := func(c Caller) []string {
		w := c.Workload
		if c.Kind != CallerWorkload || w.Host != "" || w.Cluster != "" || strings.HasPrefix(w.Issuer, "spiffe:") {
			return nil
		}
		return list[accountID{w.Namespace, w.ServiceAccount}]
	}
	allow := AllowCaller(func(c Caller, _ string) string {
		if words(c) == nil {
			return ReasonCaller
		}
		return ""
	})
	allow.words = words
	return allow, nil
}

// kubernetesName says whether s is made of the characters of a Kubernetes name: lower case letters, digits, "-", and for a service
// account "." too. It is what keeps every form of wildcard out of the list.
func kubernetesName(s string, dots bool) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && (r != '.' || !dots) {
			return false
		}
	}
	return true
}

// WordsFromContext returns the words of the caller of the call that ctx belongs to, as the list of [AllowServiceAccounts] gives
// them, in a slice of the caller's own. It is nil outside a handler, and under any other rule.
func WordsFromContext(ctx context.Context) []string {
	words, _ := ctx.Value(wordsKey{}).([]string)
	return slices.Clone(words)
}
