package socket

import "testing"

// The rule of AllowServiceAccounts with callers that no authenticator of this package hands it: each differs from the listed one in
// one thing only.
func TestOnlyAWorkloadOfATokenIsMatchedByAListedServiceAccount(t *testing.T) {
	allow, err := AllowServiceAccounts([]ServiceAccount{{Namespace: "ns1", Name: "app", Words: []string{"w"}}})
	if err != nil {
		t.Fatal(err)
	}
	token := Caller{Kind: CallerWorkload, Workload: Workload{Issuer: "https://issuer.example", Namespace: "ns1", ServiceAccount: "app"}}
	if got := allow.admitCaller(token, ""); got != "" {
		t.Fatalf("the listed account is refused: %q", got)
	}
	for what, change := range map[string]func(*Caller){
		"a UNIX caller":           func(c *Caller) { c.Kind = CallerUnix },
		"no kind":                 func(c *Caller) { c.Kind = 0 },
		"a machine":               func(c *Caller) { c.Workload.Host = "h1" },
		"a workload of a cluster": func(c *Caller) { c.Workload.Cluster = "prod-1" },
		"a SPIFFE issuer":         func(c *Caller) { c.Workload.Issuer = "spiffe://cluster.example" },
	} {
		c := token
		change(&c)
		if got := allow.admitCaller(c, ""); got != ReasonCaller {
			t.Errorf("%s: %q; want %q", what, got, ReasonCaller)
		}
	}
}
