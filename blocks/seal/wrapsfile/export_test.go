package wrapsfile_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"

	"atoom.id/blocks/seal/internal/label"
	"atoom.id/blocks/seal/wrapsfile"
	"atoom.id/store/scoped"
)

func itoa(n int) string { return strconv.Itoa(n) }

func labelOf(k *ecdh.PublicKey) string { return label.Recipient(k) }

// exportOptions are those of a job beside a host: the public keys, the recovery key required, and the statement for a store with no
// snapshot.
func exportOptions(t *testing.T) wrapsfile.ExportOptions {
	t.Helper()
	return wrapsfile.ExportOptions{
		Installation: installation, Keys: []*ecdh.PublicKey{mainKey}, Require: []*ecdh.PublicKey{recoveryKey}, NoChanges: true,
		TempDir: t.TempDir(),
	}
}

// run exports, and holds what is true of every export: no temporary file stays, and a failure hands out nothing and reports nothing.
func run(t *testing.T, s *items, o wrapsfile.ExportOptions) ([]byte, wrapsfile.Report, error) {
	t.Helper()
	var w bytes.Buffer
	report, err := wrapsfile.Export(context.Background(), s.client(t), &w, o)
	if left, _ := os.ReadDir(o.TempDir); len(left) != 0 {
		t.Fatalf("%d temporary files stay", len(left))
	}
	if err != nil && (w.Len() != 0 || report != (wrapsfile.Report{})) {
		t.Fatalf("a failed export handed out %d octets and %+v", w.Len(), report)
	}
	return w.Bytes(), report, err
}

// TestExport writes the example, from a snapshot and from two passes of pages.
func TestExport(t *testing.T) {
	want, err := os.ReadFile(exampleFile)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		items *items
		pages bool
		first string // the first call that reads items
	}{
		{"a snapshot", filled(snapshot), false, "export"},
		{"an interval", filled(interval), false, "query seal/wrap2/"},
		{"no export", filled(none), false, "query seal/wrap2/"},
		{"pages asked for", filled(snapshot), true, "query seal/wrap2/"},
		{"pages of one item", filled(none), false, "query seal/wrap2/"},
	}
	cases[4].items.page = 1
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := exportOptions(t)
			o.Pages = c.pages
			got, report, err := run(t, c.items, o)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("another file:\n%s", got)
			}
			if report.Wraps != 6 || report.Marks != 1 || report.Skipped != (wrapsfile.Skipped{}) || !bytes.Contains(got, []byte(report.Sum)) {
				t.Fatalf("report %+v", report)
			}
			if c.items.calls[0] != c.first {
				t.Fatalf("calls %v", c.items.calls)
			}
		})
	}
}

// A snapshot needs neither the statement nor a required key.
func TestExportSnapshotNeedsNoStatement(t *testing.T) {
	o := exportOptions(t)
	o.NoChanges, o.Require, o.Keys = false, nil, []*ecdh.PublicKey{mainKey, recoveryKey}
	if _, _, err := run(t, filled(snapshot), o); err != nil {
		t.Fatal(err)
	}
}

// Through a handler of one scope, which serves no export unless the host turns it on.
func TestExportThroughAScopedHandler(t *testing.T) {
	under := newItems(none)
	s := filled(none)
	for k, it := range s.all {
		under.put("tenant/"+k, it.GetValue())
	}
	under.put("other/seal/wrap2/-/data/1/x", []byte("not ours"))
	h, err := scoped.New(under.client(t), "tenant/")
	if err != nil {
		t.Fatal(err)
	}
	var w bytes.Buffer
	report, err := wrapsfile.Export(context.Background(), client(t, h), &w, exportOptions(t))
	if err != nil || report.Wraps != 6 {
		t.Fatal(report, err)
	}
}

func TestExportRefusals(t *testing.T) {
	for _, gives := range []struct {
		name  string
		items func() *items
	}{{"snapshot", func() *items { return filled(snapshot) }}, {"pages", func() *items { return filled(none) }}} {
		cases := []struct {
			name    string
			reason  wrapsfile.Reason
			items   func(*items)
			options func(*wrapsfile.ExportOptions)
		}{
			{name: "nothing", reason: "nothing", items: func(s *items) { clear(s.all) }},
			{name: "marks alone", reason: "nothing", items: func(s *items) { clear(s.all); s.mark("-", "data", 1) }},
			{name: "the first form", reason: "first_form", items: func(s *items) { s.put("seal/wrap/-/data/1/x", nil) }},
			{name: "a data key under the root", reason: "under_root", items: func(s *items) { s.put("seal/rootkey/t-17/data/3", []byte{1}) }},
			{name: "a data key under the root and no wrap", reason: "under_root",
				items: func(s *items) { clear(s.all); s.put("seal/rootkey/-/data/1", []byte{1}) }},
			{name: "a data key under the root, the first form skipped", reason: "under_root",
				items:   func(s *items) { clear(s.all); s.put("seal/rootkey/-/data/1", []byte{1}) },
				options: func(o *wrapsfile.ExportOptions) { o.SkipFirstForm, o.SkipUnreadable = true, true }},
			{name: "an unfinished import", reason: "importing", items: func(s *items) { s.put("seal/import", []byte("{}")) }},
			{name: "the marker alone", reason: "importing", items: func(s *items) { clear(s.all); s.put("seal/import", nil) }},
			{name: "a recipient with no key", reason: "unknown_label", options: func(o *wrapsfile.ExportOptions) { o.Require = []*ecdh.PublicKey{otherKey} }},
			{name: "a maker with no key", reason: "unknown_label", options: func(o *wrapsfile.ExportOptions) { o.Keys = nil }},
			{name: "no wrap for a required key", reason: "uncovered", items: func(s *items) { s.delete(wrapKey("t-17", "data", 2, recoveryKey)) }},
			{name: "no wrap for a required key, the first data key", reason: "uncovered", items: func(s *items) { s.delete(wrapKey("-", "data", 1, recoveryKey)) }},
			{name: "wraps beyond the limit", reason: "limit", options: func(o *wrapsfile.ExportOptions) { o.Limits.Wraps = 5 }},
			{name: "marks beyond the limit", reason: "limit", items: func(s *items) { s.mark("t-17", "data", 2) },
				options: func(o *wrapsfile.ExportOptions) { o.Limits.Marks = 1 }},
			{name: "octets of the lines beyond the limit", reason: "limit", options: func(o *wrapsfile.ExportOptions) { o.Limits.Bytes = 1000 }},
		}
		for _, c := range cases {
			t.Run(gives.name+"/"+c.name, func(t *testing.T) {
				s, o := gives.items(), exportOptions(t)
				if c.items != nil {
					c.items(s)
				}
				if c.options != nil {
					c.options(&o)
				}
				_, _, err := run(t, s, o)
				wantReason(t, err, c.reason)
			})
		}
	}
}

// At each limit an export is handed out, and Read takes it with the same limits; one octet less and nothing is.
func TestExportAtTheLimits(t *testing.T) {
	whole, _, err := run(t, filled(snapshot), exportOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	o := exportOptions(t)
	o.Limits = wrapsfile.Limits{Wraps: 6, Marks: 1, Bytes: uint64(len(whole))}
	got, _, err := run(t, filled(snapshot), o)
	if err != nil {
		t.Fatal(err)
	}
	x := expectation()
	x.Limits = o.Limits
	if _, err := read(got, x); err != nil {
		t.Fatal(err)
	}
	o.Limits.Bytes--
	_, _, err = run(t, filled(snapshot), o)
	wantReason(t, err, wrapsfile.ReasonLimit)
}

func TestExportWithoutTheStatement(t *testing.T) {
	for _, change := range []func(*wrapsfile.ExportOptions){
		func(o *wrapsfile.ExportOptions) { o.NoChanges = false },
		func(o *wrapsfile.ExportOptions) { o.Keys, o.Require = []*ecdh.PublicKey{mainKey, recoveryKey}, nil },
	} {
		o := exportOptions(t)
		change(&o)
		_, _, err := run(t, filled(interval), o)
		wantReason(t, err, wrapsfile.ReasonExport)
	}
}

func TestExportStoreFails(t *testing.T) {
	for _, prefix := range []string{"wrap2/", "mark2/", "wrap/", "rootkey/"} {
		s := filled(none)
		s.failQuery = prefix
		_, _, err := run(t, s, exportOptions(t))
		wantReason(t, err, wrapsfile.ReasonStore)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var w bytes.Buffer
	if _, err := wrapsfile.Export(ctx, filled(snapshot).client(t), &w, exportOptions(t)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// unknownField is a field that no release of these messages has.
var unknownField = []byte{0x3a, 0x01, 'x'}

// An item that Export cannot read whole refuses it, and the refusal names the data keys.
func TestExportRefusesWhatItCannotReadWhole(t *testing.T) {
	wrapOf := func(s *items) []byte { return s.all[wrapKey("t-17", "data", 2, mainKey)].GetValue() }
	cases := []struct {
		name   string
		change func(*items)
	}{
		{"a wrap with an unknown field", func(s *items) {
			s.put(wrapKey("t-17", "data", 2, mainKey), append(bytes.Clone(wrapOf(s)), unknownField...))
		}},
		{"a wrap that does not decode", func(s *items) { s.put(wrapKey("t-17", "data", 2, mainKey), []byte{0xff}) }},
		{"all wraps of a data key damaged", func(s *items) {
			for _, k := range []*ecdh.PublicKey{mainKey, recoveryKey} {
				s.put(wrapKey("t-17", "data", 2, k), wrapOf(s)[:8])
			}
		}},
		{"a mark with an unknown field", func(s *items) {
			s.put("seal/mark2/t-17/data/2", append([]byte{0x08, 0x01}, unknownField...))
		}},
		{"a mark that does not decode", func(s *items) { s.put("seal/mark2/t-17/data/2", []byte{0xff}) }},
		{"a mark that is none", func(s *items) { s.put("seal/mark2/t-17/data/2", nil) }},
	}
	for _, c := range cases {
		for _, gives := range []func() *items{func() *items { return filled(snapshot) }, func() *items { return filled(none) }} {
			t.Run(c.name, func(t *testing.T) {
				s := gives()
				c.change(s)
				_, _, err := run(t, s, exportOptions(t))
				var r *wrapsfile.Refusal
				if !errors.As(err, &r) || r.Reason != wrapsfile.ReasonUnreadable || r.Count == 0 {
					t.Fatal(err)
				}
				if want := (wrapsfile.DataKey{Scope: "t-17", Purpose: "data", Generation: 2}); len(r.Keys) != 1 || r.Keys[0] != want {
					t.Fatalf("keys %v", r.Keys)
				}
			})
		}
	}
}

// With SkipUnreadable such items are left out and counted, in the report and in the file; a mark that the block takes for one stays.
func TestExportLeavesOutWhatIsNoWrap(t *testing.T) {
	for _, s := range []*items{filled(snapshot), filled(none)} {
		good := wrapValue("data", 3, mainKey, mainKey)
		s.put("seal/wrap2/t-17/data/03/"+labelOf(mainKey), good)        // another spelling of a number
		s.put("seal/wrap2/t-17/data/4/"+labelOf(mainKey), good)         // another generation than its key
		s.put("seal/wrap2/t-17/data/3/"+labelOf(recoveryKey), good)     // another recipient than its key
		s.put("seal/wrap2/t-17/data/3", good)                           // no recipient
		s.put("seal/wrap2/t-17/data/5/"+labelOf(mainKey), []byte{0xff}) // does not decode
		s.put("seal/mark2/t-17/data/0", nil)                            // no generation
		s.put("seal/mark2/t-17/data/7", nil)                            // not compromised
		s.put("seal/mark2/t-17/data/8", []byte{0xff})                   // does not decode: a mark
		_, _, err := run(t, s, exportOptions(t))
		wantReason(t, err, wrapsfile.ReasonUnreadable)
		o := exportOptions(t)
		o.SkipUnreadable = true
		file, report, err := run(t, s, o)
		if err != nil {
			t.Fatal(err)
		}
		// The mark that does not decode has its line: it is not left out, and the file does not count it.
		if report.Wraps != 6 || report.Marks != 2 || report.Unreadable != 7 || report.MarksNotWhole != 1 || report.FirstForm != 0 {
			t.Fatalf("report %+v", report)
		}
		_, err = read(file, expectation())
		if r := refused(t, err, wrapsfile.ReasonUnreadable); r.Count != 7 {
			t.Fatalf("count %d", r.Count)
		}
		x := expectation()
		x.AcceptUnreadable = true
		f, err := read(file, x)
		if err != nil || f.Report.Unreadable != 7 || f.Report.FirstForm != 0 || f.Report.MarksNotWhole != 0 {
			t.Fatal(err)
		}
	}
}

// A mark that cannot be read whole and that the block takes for one is in the file: nothing is left out, and Read needs no word for it.
func TestExportKeepsAMarkNotWhole(t *testing.T) {
	for _, s := range []*items{filled(snapshot), filled(none)} {
		s.put("seal/mark2/t-17/data/2", []byte{0xff})
		_, _, err := run(t, s, exportOptions(t))
		var r *wrapsfile.Refusal
		if !errors.As(err, &r) || r.Reason != wrapsfile.ReasonUnreadable || r.Count != 1 {
			t.Fatal(err)
		}
		o := exportOptions(t)
		o.SkipUnreadable = true
		file, report, err := run(t, s, o)
		if err != nil || report.Marks != 2 || report.Unreadable != 0 || report.MarksNotWhole != 1 {
			t.Fatal(report, err)
		}
		if _, err := read(file, expectation()); err != nil {
			t.Fatal(err)
		}
	}
}

// A data key under the root that is made while the two passes run is seen at their end.
func TestExportSeesAKeyUnderTheRootMadeMeanwhile(t *testing.T) {
	s := filled(none)
	between(s, func() { s.put("seal/rootkey/t-17/data/3", []byte{1}) })
	_, _, err := run(t, s, exportOptions(t))
	wantReason(t, err, wrapsfile.ReasonUnderRoot)
}

// The header holds the keys that the wraps of the file name, and no other: not one that only an item left out named, not one of the
// options that nothing names.
func TestExportHeaderKeysOfTheWrapsAlone(t *testing.T) {
	for _, s := range []*items{filled(snapshot), filled(none)} {
		s.put(wrapKey("t-18", "data", 1, otherKey), append(wrapValue("data", 1, otherKey, otherKey), unknownField...))
		s.put("seal/wrap/-/data/1/"+labelOf(otherKey), []byte{1})
		o := exportOptions(t)
		o.Keys, o.SkipFirstForm, o.SkipUnreadable = []*ecdh.PublicKey{mainKey, otherKey}, true, true
		file, report, err := run(t, s, o)
		if err != nil || report.FirstForm != 1 || report.Unreadable != 1 {
			t.Fatal(report, err)
		}
		if bytes.Contains(file, []byte(labelOf(otherKey))) {
			t.Fatalf("the file names a key that no wrap of it names:\n%s", file)
		}
		x := expectation()
		x.AcceptFirstForm, x.AcceptUnreadable = true, true
		if _, err := read(file, x); err != nil {
			t.Fatal(err)
		}
	}
}

// A data key without a required wrap is also seen when SkipFirstForm leaves the first form out.
func TestExportSkipsTheFirstForm(t *testing.T) {
	for _, s := range []*items{filled(snapshot), filled(none)} {
		s.put("seal/wrap/-/data/1/x", nil)
		o := exportOptions(t)
		o.SkipFirstForm = true
		file, report, err := run(t, s, o)
		if err != nil || report.Wraps != 6 || report.FirstForm != 1 || report.Unreadable != 0 {
			t.Fatal(report, err)
		}
		_, err = read(file, expectation())
		if r := refused(t, err, wrapsfile.ReasonFirstForm); r.Count != 1 {
			t.Fatalf("count %d", r.Count)
		}
		x := expectation()
		x.AcceptFirstForm = true
		if f, err := read(file, x); err != nil || f.Report.FirstForm != 1 || f.Report.Unreadable != 0 {
			t.Fatal(err)
		}
	}
}

// An import that begins while the two passes run is seen at their end.
func TestExportSeesAnImportThatBeganMeanwhile(t *testing.T) {
	s := filled(none)
	between(s, func() { s.put("seal/import", []byte("{}")) })
	_, _, err := run(t, s, exportOptions(t))
	wantReason(t, err, wrapsfile.ReasonImporting)
}

// A first pass that reads nothing is no ground for a file: an import could begin and end before the second, which would read a part of it.
func TestExportAfterAnEmptyFirstPass(t *testing.T) {
	s := newItems(interval)
	between(s, func() { s.key("t-17", "data", 1) })
	_, _, err := run(t, s, exportOptions(t))
	wantReason(t, err, wrapsfile.ReasonNothing)
}

// between runs change once, when the first pass is over and before the second reads its first page.
func between(s *items, change func()) {
	passes := 0
	s.beforeQuery = func(prefix, token string) {
		if prefix == "seal/wrap2/" && token == "" {
			if passes++; passes == 2 {
				change()
			}
		}
	}
}

// TestExportBetweenThePasses: what is written over or deleted between the passes fails the export, what is new is taken.
func TestExportBetweenThePasses(t *testing.T) {
	cases := []struct {
		name   string
		change func(*items)
		reason wrapsfile.Reason // empty: the export holds
		wraps  uint64
		marks  uint64
	}{
		{name: "an overwrite with other bytes", reason: "changed", change: func(s *items) {
			s.put(wrapKey("t-17", "data", 1, mainKey), wrapValue("data", 1, mainKey, recoveryKey))
		}},
		{name: "an overwrite with the same bytes", reason: "changed", change: func(s *items) {
			s.put(wrapKey("t-17", "data", 1, mainKey), wrapValue("data", 1, mainKey, mainKey))
		}},
		{name: "a delete", reason: "changed", change: func(s *items) { s.delete(wrapKey("t-17", "data", 1, mainKey)) }},
		{name: "a delete of the last wrap", reason: "changed", change: func(s *items) {
			s.delete(wrapKey("t-17", "data", 2, mainKey))
			s.delete(wrapKey("t-17", "data", 2, recoveryKey))
		}},
		{name: "a deleted mark", reason: "changed", change: func(s *items) { s.delete("seal/mark2/t-17/data/1") }},
		{name: "a mark written over", reason: "changed", change: func(s *items) { s.mark("t-17", "data", 1) }},
		{name: "an erase and a remake", reason: "changed", change: func(s *items) {
			for _, g := range []int{1, 2} {
				s.delete(wrapKey("t-17", "data", g, mainKey))
				s.delete(wrapKey("t-17", "data", g, recoveryKey))
			}
			s.delete("seal/mark2/t-17/data/1")
			s.key("t-17", "data", 1)
		}},
		{name: "a new key before all others", change: func(s *items) { s.key("-", "cookie", 1) }, wraps: 8, marks: 1},
		{name: "a new key after all others", change: func(s *items) { s.key("z", "data", 1) }, wraps: 8, marks: 1},
		{name: "a mark and a rotation", change: func(s *items) { s.mark("t-17", "data", 2); s.key("t-17", "data", 3) }, wraps: 8, marks: 2},
		{name: "a new key in part", reason: "uncovered", change: func(s *items) {
			s.put(wrapKey("z", "data", 1, mainKey), wrapValue("data", 1, mainKey, mainKey))
		}},
	}
	for _, c := range cases {
		for _, page := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, pages of %d", c.name, page), func(t *testing.T) {
				s := filled(interval)
				s.page = page
				between(s, func() { c.change(s) })
				file, report, err := run(t, s, exportOptions(t))
				if c.reason != "" {
					wantReason(t, err, c.reason)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if report.Wraps != c.wraps || report.Marks != c.marks {
					t.Fatalf("report %+v", report)
				}
				if _, err := read(file, expectation()); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// More items than a page of a Query holds, with a change in a later page.
func TestExportManyPages(t *testing.T) {
	s := newItems(interval)
	for i := range 700 {
		s.key(fmt.Sprintf("s%04d", i), "data", 1)
	}
	file, report, err := run(t, s, exportOptions(t))
	if err != nil || report.Wraps != 1400 {
		t.Fatal(report, err)
	}
	if _, err := read(file, expectation()); err != nil {
		t.Fatal(err)
	}
	between(s, func() { s.delete(wrapKey("s0650", "data", 1, mainKey)) })
	_, _, err = run(t, s, exportOptions(t))
	wantReason(t, err, wrapsfile.ReasonChanged)
}

func TestExportOptionsThatAreNone(t *testing.T) {
	for _, change := range []func(*wrapsfile.ExportOptions){
		func(o *wrapsfile.ExportOptions) { o.Installation = "" },
		func(o *wrapsfile.ExportOptions) { o.Installation = "\xff" },
		func(o *wrapsfile.ExportOptions) { o.KeyPrefix = "seal" },
		func(o *wrapsfile.ExportOptions) { o.Keys = []*ecdh.PublicKey{nil} },
	} {
		o := exportOptions(t)
		change(&o)
		_, _, err := run(t, filled(snapshot), o)
		var r *wrapsfile.Refusal
		if err == nil || errors.As(err, &r) {
			t.Fatal(err)
		}
	}
}
