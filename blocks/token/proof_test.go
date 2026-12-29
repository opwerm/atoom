package token_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/blocks/token"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/blocks/token/gen/atoom/token/v1alpha1/tokenv1alpha1connect"
	"atoom.id/blocks/token/internal/tokentest"
	"atoom.id/common/call"
	"atoom.id/socket"
)

// eventLog records the untrusted entries the block reports.
type eventLog struct {
	mu        sync.Mutex
	untrusted []string // "purpose/kid"
	states    []string // "kid state"
}

func (l *eventLog) observe(_ context.Context, e token.Event) {
	if e.Action != token.EventUntrustedKey {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.untrusted = append(l.untrusted, e.Purpose+"/"+e.Kid)
	l.states = append(l.states, e.Kid+" "+e.State)
}

func (l *eventLog) seen() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.untrusted)
}

// kids are the kids of the published key set, in its order.
func kids(t *testing.T, c tokenv1alpha1connect.TokenServiceClient) []string {
	t.Helper()
	res, err := c.KeySet(context.Background(), connect.NewRequest(&tokenv1alpha1.KeySetRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, k := range res.Msg.GetKeys() {
		out = append(out, k.GetKid())
	}
	return out
}

// clone is a copy of an entry.
func clone(t *testing.T, k *tokenv1alpha1.RingKey) *tokenv1alpha1.RingKey {
	t.Helper()
	c, ok := proto.Clone(k).(*tokenv1alpha1.RingKey)
	if !ok {
		t.Fatal("a clone of another type")
	}
	return c
}

// The move from a ring with no proofs: a block in EntriesUnproven proves what it can vouch for; then EntriesProven believes what was proven.
func TestTheMoveToProvenEntries(t *testing.T) {
	c := newClock()
	items := tokentest.NewItems()
	p := ringPurpose("")
	s := newStack(t, stackOptions{purposes: []token.Purpose{p}, items: items, clock: c.now, entries: token.EntriesUnproven})
	st := readItem(t, items, slotRingItem)
	genuine := st.GetKeys()[0].GetKid()
	st.Keys[0].Proof = nil // a ring from before there were proofs
	writeItem(t, items, slotRingItem, st)

	mustSign(t, s.client)
	if err := revokeRing(s.client, "some-kid"); err != nil {
		t.Fatal(err)
	}
	for _, k := range readItem(t, items, slotRingItem).GetKeys() {
		if len(k.GetProof()) == 0 {
			t.Fatalf("after the first step the entry %q has no proof", k.GetKid())
		}
	}

	log := &eventLog{}
	b, err := token.New(context.Background(), token.Options{Seal: s.seal, Purposes: []token.Purpose{p}, Rules: token.AllowAll(), Items: s.store, Clock: c.now, Entries: token.EntriesProven, Observe: log.observe})
	if err != nil {
		t.Fatal(err)
	}
	if got := kids(t, serveToken(t, b)); !slices.Equal(got, []string{genuine}) {
		t.Fatalf("published %q, want %q", got, genuine)
	}
	if got := log.seen(); len(got) != 0 {
		t.Fatalf("reported %q", got)
	}
}

// The fact of an entry that is not believed says the entry's state, and one state of a kid does not hide another within the hour.
func TestTheFactOfAnUntrustedEntrySaysItsState(t *testing.T) {
	c := newClock()
	items := tokentest.NewItems()
	log := &eventLog{}
	s := newStack(t, stackOptions{purposes: []token.Purpose{ringPurpose("")}, items: items, clock: c.now, observe: log.observe})
	mustSign(t, s.client)
	for _, state := range []tokenv1alpha1.KeyState{tokenv1alpha1.KeyState_KEY_STATE_DROPPED, tokenv1alpha1.KeyState_KEY_STATE_ACTIVE} {
		st := readItem(t, items, slotRingItem)
		e := clone(t, st.GetKeys()[0])
		e.Kid, e.State, e.Proof = "old", state, nil
		st.Keys = append(st.Keys, e)
		writeItem(t, items, slotRingItem, st)
		for range 2 { // a second read tells nothing new
			mustSign(t, s.client)
			kids(t, s.client)
		}
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if want := []string{"old dropped", "old active"}; !slices.Equal(log.states, want) {
		t.Fatalf("reported %q, want %q", log.states, want)
	}
}

// Options.Revoked holds whatever the item says: a revocation that was taken out of the store does not bring the key back.
func TestOptionsRevokedIsAlwaysRefused(t *testing.T) {
	ctx := context.Background()
	s := newStack(t, stackOptions{purposes: []token.Purpose{ringPurpose("")}})
	res := mustSign(t, s.client)
	for _, mode := range []token.Entries{token.EntriesProven, token.EntriesUnproven} {
		b, err := token.New(ctx, token.Options{Seal: s.seal, Purposes: []token.Purpose{ringPurpose("")}, Rules: token.AllowAll(), Items: s.store, Entries: mode, Revoked: []string{res.GetKid()}})
		if err != nil {
			t.Fatal(err)
		}
		c := serveToken(t, b)
		if got := kids(t, c); len(got) != 0 {
			t.Errorf("%s: published %q", mode, got)
		}
		wantRefusal(t, verifyRing(c, res.GetToken()), connect.CodePermissionDenied, token.ReasonToken)
		_, err = ringSign(t, c)
		wantRefusal(t, err, connect.CodeUnavailable, token.ReasonNotActive)
	}

	e := newWrapped(t, nil)
	tok := e.mustSign()
	srv, err := e.block(token.RoleServer, e.serveRoot, func(o *token.Options) { o.Revoked = []string{tok.GetKid()} })
	if err != nil {
		t.Fatal(err)
	}
	if got := kids(t, srv); slices.Contains(got, tok.GetKid()) {
		t.Errorf("wrapped: published %q", got)
	}
	_, err = srv.Verify(ctx, connect.NewRequest(&tokenv1alpha1.VerifyRequest{Token: tok.GetToken()}))
	wantRefusal(t, err, connect.CodePermissionDenied, token.ReasonToken)
	if res, err := e.sign(srv); err == nil && res.GetKid() == tok.GetKid() {
		t.Error("wrapped: signed with a revoked kid")
	}
}

func serveToken(t *testing.T, b *token.Block) tokenv1alpha1connect.TokenServiceClient {
	t.Helper()
	hc, stop := socket.InProcess(b.Handler())
	t.Cleanup(stop)
	return tokenv1alpha1connect.NewTokenServiceClient(hc, "http://token", call.ClientOptions()...)
}

// countedSeal counts the calls that prove entries, and fails them when told to.
type countedSeal struct {
	sealv1alpha1connect.SealServiceClient
	macs, checks atomic.Int64
	failMac      atomic.Bool
	failCheck    atomic.Bool
}

var errSealDown = connect.NewError(connect.CodeUnavailable, errors.New("down"))

func (s *countedSeal) Mac(ctx context.Context, req *connect.Request[sealv1alpha1.MacRequest]) (*connect.Response[sealv1alpha1.MacResponse], error) {
	s.macs.Add(1)
	if s.failMac.Load() {
		return nil, errSealDown
	}
	return s.SealServiceClient.Mac(ctx, req)
}

func (s *countedSeal) CheckWrapped(ctx context.Context, req *connect.Request[sealv1alpha1.CheckWrappedRequest]) (*connect.Response[sealv1alpha1.CheckWrappedResponse], error) {
	s.checks.Add(1)
	if s.failCheck.Load() {
		return nil, errSealDown
	}
	return s.SealServiceClient.CheckWrapped(ctx, req)
}

// A warm block asks nothing more for Sign, KeySet and Verify. A keyed hash that cannot be made is unavailable, and no entry is called
// untrusted for it.
func TestTheProofsAreRememberedAndAFailedOneIsUnavailable(t *testing.T) {
	ctx := context.Background()
	c := newClock()
	items := tokentest.NewItems()
	p := ringPurpose("")
	s := newStack(t, stackOptions{purposes: []token.Purpose{p}, items: items, clock: c.now})
	counted := &countedSeal{SealServiceClient: s.seal}
	log := &eventLog{}
	b, err := token.New(ctx, token.Options{Seal: counted, Purposes: []token.Purpose{p}, Rules: token.AllowAll(), Items: s.store, Clock: c.now, Entries: token.EntriesProven, Observe: log.observe})
	if err != nil {
		t.Fatal(err)
	}
	client := serveToken(t, b)
	use := func() {
		res := mustSign(t, client)
		kids(t, client)
		if err := verifyRing(client, res.GetToken()); err != nil {
			t.Fatal(err)
		}
	}
	use()
	t.Logf("a ring of one slot key, a cold block: %d Mac calls", counted.macs.Load())
	before := counted.macs.Load()
	for range 10 {
		use()
	}
	if n := counted.macs.Load() - before; n != 0 {
		t.Fatalf("%d Mac calls of a warm block", n)
	}

	counted.failMac.Store(true)
	st := readItem(t, items, slotRingItem)
	e := clone(t, st.GetKeys()[0])
	e.Kid = "another"
	st.Keys = append(st.Keys, e)
	writeItem(t, items, slotRingItem, st)
	_, err = ringSign(t, client)
	wantRefusal(t, err, connect.CodeUnavailable, token.ReasonSeal)
	_, err = client.KeySet(ctx, connect.NewRequest(&tokenv1alpha1.KeySetRequest{}))
	wantRefusal(t, err, connect.CodeUnavailable, token.ReasonSeal)
	if got := log.seen(); len(got) != 0 {
		t.Fatalf("reported %q while the seal block did not answer", got)
	}
	counted.failMac.Store(false)
	mustSign(t, client)
}

// wrappedServer is a server of the environment whose calls to the seal block are counted.
func (e *wrappedEnv) countedServer(mutate func(*token.Options)) (tokenv1alpha1connect.TokenServiceClient, *countedSeal) {
	e.t.Helper()
	host, err := e.sealHost(e.serveRoot, []token.Purpose{e.purpose})
	if err != nil {
		e.t.Fatal(err)
	}
	counted := &countedSeal{SealServiceClient: host}
	srv, err := e.block(token.RoleServer, e.serveRoot, func(o *token.Options) {
		o.Seal = counted
		if mutate != nil {
			mutate(o)
		}
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return srv, counted
}

// A wrapped pair that the seal block cannot check now is neither believed nor called untrusted, and is asked about again.
func TestAPairThatCannotBeCheckedIsAskedAgain(t *testing.T) {
	e := newWrapped(t, nil)
	host, err := e.sealHost(e.serveRoot, []token.Purpose{e.purpose})
	if err != nil {
		t.Fatal(err)
	}
	counted := &countedSeal{SealServiceClient: host}
	counted.failCheck.Store(true)
	e.rewriteRing(func(st *tokenv1alpha1.RingState) { st.Keys[0].Proof = nil }) // a pair as the minter left it
	log := &eventLog{}
	srv, err := e.block(token.RoleServer, e.serveRoot, func(o *token.Options) { o.Seal, o.Observe = counted, log.observe })
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.sign(srv)
	wantRefusal(t, err, connect.CodeUnavailable, token.ReasonSeal)
	if got := log.seen(); len(got) != 0 || counted.checks.Load() != 1 {
		t.Fatalf("reported %q, %d CheckWrapped calls", got, counted.checks.Load())
	}
	counted.failCheck.Store(false)
	e.clock.add(10 * time.Second)
	if _, err := e.sign(srv); err != nil {
		t.Fatal(err)
	}
	t.Logf("a wrapped ring of one pair without a proof: %d CheckWrapped (one of them failed), %d Mac calls", counted.checks.Load(), counted.macs.Load())
	macs, checks := counted.macs.Load(), counted.checks.Load()
	for range 10 {
		res, err := e.sign(srv)
		if err != nil {
			t.Fatal(err)
		}
		kids(t, srv)
		if _, err := srv.Verify(context.Background(), connect.NewRequest(&tokenv1alpha1.VerifyRequest{Token: res.GetToken()})); err != nil {
			t.Fatal(err)
		}
	}
	if counted.macs.Load() != macs || counted.checks.Load() != checks {
		t.Fatalf("a warm block made %d Mac and %d CheckWrapped calls", counted.macs.Load()-macs, counted.checks.Load()-checks)
	}
}

// A minter opens no pair, so it cannot tell a proven entry from another: in EntriesProven it serves no key set and verifies nothing. Its
// revocation, which it cannot prove, still takes the pair from a server.
func TestAMinterOfProvenEntries(t *testing.T) {
	ctx := context.Background()
	e := newWrapped(t, nil)
	tok := e.mustSign()
	_, err := e.minter.KeySet(ctx, connect.NewRequest(&tokenv1alpha1.KeySetRequest{}))
	wantRefusal(t, err, connect.CodeFailedPrecondition, token.ReasonRole)
	_, err = e.minter.Verify(ctx, connect.NewRequest(&tokenv1alpha1.VerifyRequest{Token: tok.GetToken()}))
	wantRefusal(t, err, connect.CodeFailedPrecondition, token.ReasonRole)

	if _, err := e.minter.Revoke(ctx, connect.NewRequest(&tokenv1alpha1.RevokeRequest{Purpose: wrappedName, Kid: tok.GetKid()})); err != nil {
		t.Fatal(err)
	}
	log := &eventLog{}
	srv, _ := e.countedServer(func(o *token.Options) { o.Observe = log.observe })
	for name, c := range map[string]tokenv1alpha1connect.TokenServiceClient{"the running server": e.server, "a new one": srv} {
		if slices.Contains(kids(t, c), tok.GetKid()) {
			t.Errorf("%s publishes the revoked pair", name)
		}
		_, err := c.Verify(ctx, connect.NewRequest(&tokenv1alpha1.VerifyRequest{Token: tok.GetToken()}))
		wantRefusal(t, err, connect.CodePermissionDenied, token.ReasonToken)
	}
	if got := log.seen(); slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, "/"+tok.GetKid()) }) {
		t.Errorf("the minter's revocation is reported: %q", got)
	}
}

// firstForm is a seal block that does not use proven wraps.
type firstForm struct {
	sealv1alpha1connect.SealServiceClient
}

func (f firstForm) Capabilities(ctx context.Context, req *connect.Request[sealv1alpha1.CapabilitiesRequest]) (*connect.Response[sealv1alpha1.CapabilitiesResponse], error) {
	res, err := f.SealServiceClient.Capabilities(ctx, req)
	if err == nil {
		res.Msg.ProvenWraps = false
	}
	return res, err
}

// The seal block moves first: the data key of the proofs is one of proven wraps.
func TestProvenEntriesNeedASealBlockWithProvenWraps(t *testing.T) {
	s := newStack(t, stackOptions{purposes: []token.Purpose{ringPurpose("")}})
	for _, mode := range []token.Entries{token.EntriesProven, token.EntriesUnproven} {
		_, err := token.New(context.Background(), token.Options{
			Seal: firstForm{s.seal}, Purposes: []token.Purpose{ringPurpose("")}, Rules: token.AllowAll(), Items: s.store, Entries: mode,
		})
		if refused := err != nil && strings.Contains(err.Error(), "seal.WrapsProven"); refused != (mode == token.EntriesProven) {
			t.Errorf("%s: %v", mode, err)
		}
	}
}

// The whole move: proofs made while the seal block writes the first form do not hold once it uses proven wraps, so the instances put new
// ones on (EntriesUnproven) before any goes to EntriesProven. A revocation lives through it.
func TestTheProofsAreMadeAgainWhenTheSealBlockMoves(t *testing.T) {
	c := newClock()
	items := tokentest.NewItems()
	p := ringPurpose("")
	first := newStack(t, stackOptions{purposes: []token.Purpose{p}, items: items, clock: c.now, entries: token.EntriesUnproven, wraps: seal.WrapsFirstForm})
	mustSign(t, first.client)
	if err := revokeRing(first.client, "some-kid"); err != nil {
		t.Fatal(err)
	}
	proofs := func() map[string]string {
		out := map[string]string{}
		for _, k := range readItem(t, items, slotRingItem).GetKeys() {
			out[k.GetKid()] = string(k.GetProof())
		}
		return out
	}
	old := proofs()

	moved := newStack(t, stackOptions{purposes: []token.Purpose{p}, items: items, clock: c.now, entries: token.EntriesUnproven, keys: first.keysClient})
	signed := mustSign(t, moved.client)
	for kid, proof := range proofs() {
		if proof == "" || proof == old[kid] {
			t.Fatalf("the entry %q has no new proof", kid)
		}
	}

	log := &eventLog{}
	last := newStack(t, stackOptions{purposes: []token.Purpose{p}, items: items, clock: c.now, keys: first.keysClient, observe: log.observe})
	if err := verifyRing(last.client, signed.GetToken()); err != nil {
		t.Fatal(err)
	}
	if got := log.seen(); len(got) != 0 {
		t.Fatalf("reported %q", got)
	}
	if st := readItem(t, items, slotRingItem); len(st.GetKeys()) != 2 || !slices.ContainsFunc(st.GetKeys(), func(k *tokenv1alpha1.RingKey) bool {
		return k.GetKid() == "some-kid" && k.GetState() == tokenv1alpha1.KeyState_KEY_STATE_REVOKED
	}) {
		t.Fatalf("the revocation is gone: %v", st)
	}
}

// The memory of keyed hashes ends, so that an instance that goes on while the data key changes does not keep the old one's proofs.
func TestTheMemoryOfKeyedHashesEnds(t *testing.T) {
	c := newClock()
	p := ringPurpose("")
	s := newStack(t, stackOptions{purposes: []token.Purpose{p}, clock: c.now})
	counted := &countedSeal{SealServiceClient: s.seal}
	b, err := token.New(context.Background(), token.Options{Seal: counted, Purposes: []token.Purpose{p}, Rules: token.AllowAll(), Items: s.store, Clock: c.now, Entries: token.EntriesProven})
	if err != nil {
		t.Fatal(err)
	}
	client := serveToken(t, b)
	mustSign(t, client)
	before := counted.macs.Load()
	mustSign(t, client)
	if n := counted.macs.Load() - before; n != 0 {
		t.Fatalf("%d Mac calls of a warm block", n)
	}
	c.add(15 * time.Minute)
	mustSign(t, client)
	if n := counted.macs.Load() - before; n == 0 {
		t.Fatal("no Mac call after the memory ended")
	}
}
