package socket_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// The list of callers (AllowServiceAccounts) on the network listener and on the UNIX socket.

// serveWords serves a handler that answers the words of its caller, joined by a space, and changes the slice it was given.
func serveWords(t *testing.T, cfg socket.TLSConfig) network {
	t.Helper()
	ca := sockettest.NewCA(t, "atoom test CA")
	cfg.CertFile, cfg.KeyFile = ca.ServerFiles(t, "127.0.0.1", "localhost")
	if cfg.Authenticator == nil {
		cfg.Authenticator = fakeAuth{}
	}
	cfg.Listener = loopback(t)
	b, err := socket.ListenTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := connect.NewUnaryHandler(procedure, func(ctx context.Context, _ *connect.Request[commonv1alpha1.Refusal]) (*connect.Response[commonv1alpha1.Refusal], error) {
		words := socket.WordsFromContext(ctx)
		out := &commonv1alpha1.Refusal{Reason: strings.Join(words, " ")}
		if len(words) > 0 {
			words[0] = "changed by the handler"
		}
		return connect.NewResponse(out), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, procedure, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return network{addr: b.Addr().String(), ca: ca}
}

func listed(t *testing.T, accounts ...socket.ServiceAccount) socket.Allow {
	t.Helper()
	a, err := socket.AllowServiceAccounts(accounts)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAListedServiceAccountReachesTheHandlerWithItsWords(t *testing.T) {
	words := []string{"reader", "writer"}
	accounts := []socket.ServiceAccount{
		{Namespace: "ns1", Name: "app", Words: words},
		{Namespace: "ns1", Name: "app-renamed.v2", Words: []string{"reader"}},
		{Namespace: "ns2", Name: "app", Words: []string{"other"}},
	}
	allow := listed(t, accounts...)
	// The list is copied: a later change of the host's slices changes nothing.
	words[0], accounts[2].Namespace = "late", "ns9"
	n := serveWords(t, socket.TLSConfig{Allow: allow})
	for token, want := range map[string]string{"ns1/app": "reader writer", "ns1/app-renamed.v2": "reader", "ns2/app": "other"} {
		// Twice: the handler changes the slice it gets, and the next call is not to see that.
		for range 2 {
			got, err := askWith(n.dial(t, token))
			if err != nil {
				t.Fatalf("%s: %v", token, err)
			}
			if got.GetReason() != want {
				t.Fatalf("%s: words %q; want %q", token, got.GetReason(), want)
			}
		}
	}
}

func TestACallerThatIsNotListedIsRefusedAsAllowCallerRefuses(t *testing.T) {
	n := serveWords(t, socket.TLSConfig{Allow: listed(t, socket.ServiceAccount{Namespace: "ns1", Name: "app", Words: []string{"reader"}})})
	for _, token := range []string{"ns1/other", "ns2/app", "ns1/default"} {
		for shape, err := range shapes(n.dial(t, token)) {
			wantRefusal(t, token+", "+shape, err, connect.CodePermissionDenied, socket.ReasonCaller)
		}
	}
}

func TestAListedAccountOfAProjectedTokenGetsItsWords(t *testing.T) {
	iss := sockettest.NewIssuer(t)
	n := serveWords(t, socket.TLSConfig{
		Authenticator: socket.TokenAuthenticator(tokenVerifier(t, iss)),
		Allow:         listed(t, socket.ServiceAccount{Namespace: "ns1", Name: "writer", Words: []string{"w"}}),
	})
	got, err := askWith(n.dial(t, iss.Mint(t, sockettest.Token{Claims: iss.Claims(tokenAudience, "ns1", "writer", time.Now())})))
	if err != nil || got.GetReason() != "w" {
		t.Fatalf("%q %v", got.GetReason(), err)
	}
}

func TestACertificateOfTheSameNamespaceAndNameIsNotAListedServiceAccount(t *testing.T) {
	n := serveSPIFFE(t, listed(t, socket.ServiceAccount{Namespace: "ns1", Name: "writer", Words: []string{"w"}}))
	for shape, err := range shapes(n.dialID(t, n.td, baseID+"/ns/ns1/sa/writer")) {
		wantRefusal(t, shape, err, connect.CodePermissionDenied, socket.ReasonCaller)
	}
}

func TestTheUNIXSocketRefusesEveryCallerOfAListOfServiceAccounts(t *testing.T) {
	r := start(t, socket.Config{Allow: listed(t, socket.ServiceAccount{Namespace: "ns1", Name: "writer", Words: []string{"w"}})})
	_, err := r.ask(t)
	wantCallerRefusal(t, err)
}

func TestABadListOfServiceAccountsIsAnErrorAndAdmitsNobody(t *testing.T) {
	ok := socket.ServiceAccount{Namespace: "ns1", Name: "app", Words: []string{"reader"}}
	one := func(namespace, name string, words ...string) []socket.ServiceAccount {
		return []socket.ServiceAccount{ok, {Namespace: namespace, Name: name, Words: words}}
	}
	for what, c := range map[string]struct {
		list []socket.ServiceAccount
		says string
	}{
		"no list":                {nil, "the list is empty"},
		"an empty list":          {[]socket.ServiceAccount{}, "the list is empty"},
		"a wildcard namespace":   {one("*", "app", "r"), "namespace"},
		"a wildcard in a name":   {one("ns1", "app-*", "r"), "wildcards"},
		"a question mark":        {one("ns1", "app-?", "r"), "wildcards"},
		"no namespace":           {one("", "app", "r"), "namespace"},
		"a dotted namespace":     {one("ns.1", "app", "r"), "namespace"},
		"no name":                {one("ns1", "", "r"), "service account"},
		"a name with a slash":    {one("ns1", "a/b", "r"), "service account"},
		"an upper case name":     {one("ns1", "App", "r"), "service account"},
		"the account default":    {one("ns1", "default", "r"), `"default"`},
		"a caller listed twice":  {one("ns1", "app", "writer"), "listed twice"},
		"a caller with no word":  {one("ns1", "other"), "has no word"},
		"an empty word":          {one("ns1", "other", "r", ""), "empty word"},
		"a word twice, one user": {one("ns1", "other", "r", "w", "r"), `"r" twice`},
	} {
		allow, err := socket.AllowServiceAccounts(c.list)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: error %v; want one that says %q", what, err, c.says)
		}
		if allow.Admits(me(), me()) {
			t.Errorf("%s: the Allow of a bad list admits", what)
		}
		// A host that ignores the error still does not serve.
		ca := sockettest.NewCA(t, "atoom test CA")
		cert, key := ca.ServerFiles(t, "localhost")
		b, err := socket.ListenTLS(socket.TLSConfig{Listen: "127.0.0.1:0", CertFile: cert, KeyFile: key, Authenticator: fakeAuth{}, Allow: allow})
		if err == nil {
			_ = b.Close()
			t.Errorf("%s: ListenTLS took the Allow of a bad list", what)
		}
	}
	// A namespace named "default" is a namespace like any other, and one word may be two accounts'.
	if _, err := socket.AllowServiceAccounts(slices.Concat([]socket.ServiceAccount{ok}, one("default", "app", "reader")[1:])); err != nil {
		t.Fatal(err)
	}
}
