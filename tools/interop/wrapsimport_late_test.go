package interop

// A late call: a transaction of an Import or an Abort that is held on its way, answered to its caller as lost, and reaches the store after
// other things have happened. The marker's version cannot stop it, since a version starts at 1 again when an item is made anew; the fence
// item of each run does (atoom.id/blocks/seal/wrapsfile).
//
// What becomes of each late call, by the moment at which it reaches the store:
//
//	the late call                          at once   after an Abort   at any step of the next import   after the next import
//	first write of the marker (Import)     applied   applied          before its first write: applied,  applied (a marker on a full
//	                                                                  later: refused                    store; Abort removes it only)
//	second write, "found empty" (Import)   applied   refused          refused                          refused
//	lines (Import)                         applied   refused          refused                          refused
//	removal of the marker, at the end      applied   refused          refused                          refused
//	removal of the marker, not_empty       applied   refused          refused                          refused
//	taking over (Abort)                    applied   refused          refused                          refused
//	deletes of lines (Abort)               applied   refused          refused                          refused
//	removal of the marker (Abort)          applied   refused          refused                          refused
//
// "At once" is with nothing in between: the call is then what its caller meant, and an Import of the same file or an Abort goes on. The
// first write of a marker holds only that there is no marker, as nothing of its run is in the store yet: applied late it leaves a marker
// that is not yet checked, which says nothing of the store and deletes nothing with it. "Refused" is the store's aborted, version.

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/blocks/seal/wrapsfile"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

// late holds the first Transact that hold names and answers it as lost; deliver sends it to the store later. before runs before each
// other Transact, with its number from 1.
type late struct {
	storev1alpha1connect.ItemServiceClient
	hold   func(*storev1alpha1.TransactRequest) bool
	before func(int)
	n      int
	held   *storev1alpha1.TransactRequest
}

func (l *late) Transact(ctx context.Context, req *connect.Request[storev1alpha1.TransactRequest]) (*connect.Response[storev1alpha1.TransactResponse], error) {
	if l.held == nil && l.hold != nil && l.hold(req.Msg) {
		l.held = proto.Clone(req.Msg).(*storev1alpha1.TransactRequest)
		return nil, errStopped
	}
	l.n++
	if l.before != nil {
		l.before(l.n)
	}
	return l.ItemServiceClient.Transact(ctx, req)
}

func (l *late) deliver(t *testing.T) error {
	t.Helper()
	if l.held == nil {
		t.Fatal("nothing was held")
	}
	_, err := l.ItemServiceClient.Transact(context.Background(), connect.NewRequest(l.held))
	return err
}

func putsMarker(m *storev1alpha1.TransactRequest) bool {
	return len(m.GetPuts()) > 0 && string(m.GetPuts()[0].GetKey()) == "seal/import"
}

func createsMarker(m *storev1alpha1.TransactRequest) bool {
	return putsMarker(m) && m.GetConditions()[0].GetAbsent()
}

func replacesMarker(m *storev1alpha1.TransactRequest) bool {
	return putsMarker(m) && !m.GetConditions()[0].GetAbsent()
}

func putsLines(m *storev1alpha1.TransactRequest) bool { return len(m.GetPuts()) > 0 && !putsMarker(m) }

func removesMarker(m *storev1alpha1.TransactRequest) bool {
	return len(m.GetPuts()) == 0 && len(m.GetDeletes()) > 0 && string(m.GetDeletes()[0].GetKey()) == "seal/import"
}

func deletesLines(m *storev1alpha1.TransactRequest) bool {
	return len(m.GetPuts()) == 0 && len(m.GetDeletes()) > 0 && !strings.HasPrefix(string(m.GetDeletes()[0].GetKey()), "seal/import")
}

// lateCall is one row of the table above: how a call of the file s comes to be held.
type lateCall struct {
	name string
	hold func(*storev1alpha1.TransactRequest) bool
	// first makes the store as the call finds it: full has an item that no file has, partial has an import that stopped.
	full, partial bool
	abort         bool // the held call is of an Abort
}

var lateCalls = []lateCall{
	{name: "first write", hold: createsMarker},
	{name: "second write", hold: replacesMarker},
	{name: "lines", hold: putsLines},
	{name: "final removal", hold: removesMarker},
	{name: "not_empty removal", hold: removesMarker, full: true},
	{name: "taking over", hold: replacesMarker, partial: true, abort: true},
	{name: "deletes of an abort", hold: deletesLines, partial: true, abort: true},
	{name: "removal of an abort", hold: removesMarker, partial: true, abort: true},
}

// foreignKey is an item that makes a store a full one.
const foreignKey = "seal/count2/-/data/1"

// held makes a store and holds the call of the row over it.
func (c lateCall) held(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient, s *source) (storev1alpha1connect.ItemServiceClient, *late) {
	t.Helper()
	items := target(t)
	if c.full {
		putItem(t, items, foreignKey, []byte("a counter"))
	}
	if c.partial {
		partial(t, items, s.read(t))
	}
	l := &late{ItemServiceClient: items, hold: c.hold}
	call := doImport
	if c.abort {
		call = doAbort
	}
	_, err := call(l, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonStore)
	if l.held == nil {
		t.Fatal("the call was not made")
	}
	return items, l
}

// refusedLate says whether the store refused the late call by its condition.
func refusedLate(t *testing.T, err error) bool {
	t.Helper()
	if err == nil {
		return false
	}
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal(err)
	}
	return true
}

// lateCallsOver holds every row of the table to it, at every moment, over one engine.
func lateCallsOver(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient) {
	keys := keysOfTests(t)
	// Four transactions of lines each.
	s, other := newSource(t, 160, keys...), newSource(t, 170, keys...)
	for _, c := range lateCalls {
		t.Run(c.name+"/at once", func(t *testing.T) {
			items, l := c.held(t, target, s)
			if refusedLate(t, l.deliver(t)) {
				t.Fatal("refused with nothing in between")
			}
			// The same command again ends clean.
			switch {
			case c.full:
				holds(t, items, map[string]string{foreignKey: "a counter"})
			case c.abort:
				if _, err := doAbort(items, s.read(t)); err != nil {
					t.Fatal(err)
				}
				holds(t, items, map[string]string{})
			default:
				if _, err := doImport(items, s.read(t)); err != nil && (state(t, items) != nil || !refused(err, wrapsfile.ReasonNotEmpty)) {
					t.Fatal(err)
				}
				holds(t, items, s.items)
			}
		})
		// The Abort that follows the held call, and then a new store for the next import.
		aborted := func(t *testing.T) (storev1alpha1connect.ItemServiceClient, *late) {
			items, l := c.held(t, target, s)
			if _, err := doAbort(items, s.read(t)); err != nil {
				t.Fatal(err)
			}
			if c.full {
				removeItem(t, items, foreignKey)
			}
			holds(t, items, map[string]string{})
			return items, l
		}
		t.Run(c.name+"/after an abort", func(t *testing.T) {
			items, l := aborted(t)
			applied := !refusedLate(t, l.deliver(t))
			if applied != (c.name == "first write") {
				t.Fatalf("applied: %v", applied)
			}
			if _, err := doAbort(items, s.read(t)); err != nil {
				t.Fatal(err)
			}
			holds(t, items, map[string]string{})
		})
		for name, next := range map[string]*source{"the same file": s, "another file": other} {
			// The late call arrives before the n-th transaction of the next import, for every n, and after its end.
			for n := 1; ; n++ {
				done := false
				t.Run(fmt.Sprintf("%s/next %s, step %d", c.name, name, n), func(t *testing.T) {
					items, l := aborted(t)
					delivered, applied := false, false
					g := &late{ItemServiceClient: items, before: func(step int) {
						if step == n {
							delivered, applied = true, !refusedLate(t, l.deliver(t))
						}
					}}
					_, err := doImport(g, next.read(t))
					if !delivered {
						done = true
						if err != nil {
							t.Fatal(err)
						}
						applied = !refusedLate(t, l.deliver(t))
						if applied != (c.name == "first write") {
							t.Fatalf("after the import, applied: %v", applied)
						}
						if applied {
							// A marker of a run that never looked at the store: Abort takes it, and nothing else.
							if m := state(t, items); m == nil || m.Checked {
								t.Fatalf("marker %+v", m)
							}
							if _, err := doAbort(items, s.read(t)); err != nil {
								t.Fatal(err)
							}
						}
						holds(t, items, next.items)
						return
					}
					if applied != (c.name == "first write" && n == 1) {
						t.Fatalf("applied: %v", applied)
					}
					if applied && next != s {
						wantRefusal(t, err, wrapsfile.ReasonOtherFile)
						if _, err := doAbort(items, s.read(t)); err != nil {
							t.Fatal(err)
						}
						_, err = doImport(items, next.read(t))
					}
					if err != nil {
						t.Fatal(err)
					}
					holds(t, items, next.items)
				})
				if done || t.Failed() {
					break
				}
			}
		}
	}
	// The late "found empty" of an aborted import reaches the marker of an import that somebody tries on a full store.
	t.Run("found empty, on a full store", func(t *testing.T) {
		items, l := lateCall{hold: replacesMarker}.held(t, target, s)
		if _, err := doAbort(items, s.read(t)); err != nil {
			t.Fatal(err)
		}
		for key, value := range s.items {
			putItem(t, items, key, []byte(value))
		}
		g := &late{ItemServiceClient: items, before: func(step int) {
			if step == 2 && !refusedLate(t, l.deliver(t)) {
				t.Error("a full store is marked as found empty")
			}
		}}
		_, err := doImport(g, other.read(t))
		wantRefusal(t, err, wrapsfile.ReasonNotEmpty)
		holds(t, items, s.items)
	})
}

func TestWrapsImportLateCalls(t *testing.T) { lateCallsOver(t, memoryItems) }

// A fence item with no marker is what is left when somebody removes a marker by hand. It blocks nothing: State answers nil, Export leaves
// it aside, and the next import of an empty store deletes it, which also stops a call of its run that is still on its way.
func TestWrapsImportLeftOverFence(t *testing.T) {
	keys := keysOfTests(t)
	s := newSource(t, 160, keys...)
	items := memoryItems(t)
	_, l := lateCall{hold: putsLines}.held(t, func(*testing.T) storev1alpha1connect.ItemServiceClient { return items }, s)
	removeItem(t, items, "seal/import")
	left := dump(t, items, "seal/")
	if len(left) != 1 || state(t, items) != nil {
		t.Fatalf("%d items", len(left))
	}
	if _, err := doAbort(items, s.read(t)); err != nil {
		t.Fatal(err)
	}
	holds(t, items, left)

	// With anything else in the store it is not empty, and nothing of it changes.
	putItem(t, items, foreignKey, []byte("a counter"))
	full := dump(t, items, "seal/")
	_, err := doImport(items, s.read(t))
	wantRefusal(t, err, wrapsfile.ReasonNotEmpty)
	holds(t, items, full)
	removeItem(t, items, foreignKey)

	if _, err := doImport(items, s.read(t)); err != nil {
		t.Fatal(err)
	}
	holds(t, items, s.items)
	if !refusedLate(t, l.deliver(t)) {
		t.Fatal("a call of the removed marker wrote")
	}
	holds(t, items, s.items)

	// Beside wraps it is no wrap, to a snapshot and to pages.
	putItem(t, items, "seal/import/left", []byte{1})
	for _, pages := range []bool{false, true} {
		var w bytes.Buffer
		report, err := wrapsfile.Export(context.Background(), items, &w, wrapsfile.ExportOptions{
			Installation: "site-1", Keys: keys, Require: keys[1:], NoChanges: true, Pages: pages,
		})
		if err != nil || report.Wraps != 320 || report.Skipped != (wrapsfile.Skipped{}) {
			t.Fatal(report, err)
		}
	}
}
