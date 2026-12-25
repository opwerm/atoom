package words

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestNewRefuses(t *testing.T) {
	good := smallDigest(t)
	for name, o := range map[string]Options{
		"no language":       {},
		"unknown language":  {Languages: []string{"xx"}},
		"language twice":    {Languages: []string{"en", "en"}},
		"another digest":    {Languages: []string{"en"}, Lists: "testdata/lists", Digest: strings.Repeat("0", 96)},
		"no digest":         {Languages: []string{"en"}, Lists: "testdata/lists"},
		"digest, no lists":  {Languages: []string{"en"}, Digest: good},
		"a list not there":  {Languages: []string{"en", "de"}, Lists: "testdata/lists", Digest: good},
		"no such directory": {Languages: []string{"en"}, Lists: "testdata/nothing", Digest: good},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func TestNewRefusesAChangedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/lists")); err != nil {
		t.Fatal(err)
	}
	o := Options{Languages: []string{"en"}, Lists: dir, Digest: smallDigest(t)}
	if _, err := New(o); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"detect.awl", "en.awl"} {
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // files of a test
		if err != nil {
			t.Fatal(err)
		}
		b[len(b)/2] ^= 1
		if err = os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil { //nolint:gosec // files of a test
			t.Fatal(err)
		}
		if _, err = New(o); err == nil {
			t.Errorf("a changed %s was taken", name)
		}
		b[len(b)/2] ^= 1
		if err = os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil { //nolint:gosec // files of a test
			t.Fatal(err)
		}
	}
}

// Whatever a file holds, a reader neither walks for ever nor leaves the file.
func TestBrokenFiles(t *testing.T) {
	b, err := os.ReadFile("testdata/lists/nl.awl")
	if err != nil {
		t.Fatal(err)
	}
	for i := range b {
		for _, x := range []byte{1, 0x80, 0xff} {
			c := bytes.Clone(b)
			c[i] ^= x
			if f, err := newFile(c); err == nil {
				for _, w := range []string{"kinderen", "k", "", "gekocht"} {
					f.bases(w)
				}
			}
		}
		if f, err := newFile(b[:i]); err == nil {
			f.bases("kinderen")
		}
	}
}

func TestBuild(t *testing.T) {
	a := small(t, Options{Languages: []string{"en", "nl"}})
	b := small(t, Options{Languages: []string{"nl", "en"}, Cache: 10})
	c := small(t, Options{Languages: []string{"nl"}})
	d, err := New(Options{Languages: []string{"en", "nl"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Build() != b.Build() || a.Build() == c.Build() || a.Build() == d.Build() || len(a.Build()) != 96 {
		t.Error("the build does not follow the languages and the lists")
	}
	if !slices.Equal(b.Languages(), []string{"nl", "en"}) {
		t.Error(b.Languages())
	}
}

func TestWithoutLists(t *testing.T) {
	w, err := New(Options{Languages: []string{"en", "ru", "nl"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := w.Tokens("contracts договоры", "")
	if want := []string{"en~contract", "nl~contracts"}; !slices.Equal(ts[0].Forms, want) || !slices.Equal(ts[1].Forms, []string{"ru~договор"}) {
		t.Error(ts)
	}
	if ts = w.Tokens("contracts", "en"); !slices.Equal(ts[0].Forms, []string{"en~contract"}) {
		t.Error("the hint does nothing:", ts)
	}
	e, err := w.Parse("contract")
	if err != nil || len(w.Mark(e, "two contracts", "")) != 1 {
		t.Error(e, err)
	}
}

func TestDetect(t *testing.T) {
	w := small(t, Options{})
	for text, want := range map[string][]string{
		"the children went to the house and we paid the invoice": {"en"},
		"de kinderen gingen naar het huis":                       {"nl"},
		"мы купили дом, the house":                               {"ru", "en"},
		"":                                                       nil,
		"12 : 30":                                                nil,
	} {
		if got := w.Detect(text, ""); !slices.Equal(got, want) {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestPrepare(t *testing.T) {
	w := small(t, Options{})
	p := w.Prepare("De kinderen en het kind", "")
	if len(p) != 1 || !slices.Equal(p[0].Exact, []string{"de", "kinderen", "en", "het", "kind"}) {
		t.Fatal(p)
	}
	if !slices.IsSorted(p[0].Forms) || len(slices.Compact(slices.Clone(p[0].Forms))) != len(p[0].Forms) || !slices.Contains(p[0].Forms, "nl:kind") {
		t.Error(p[0].Forms)
	}
	if p = w.Prepare(" ... ", ""); len(p) != 1 || p[0].Exact != nil || p[0].Forms != nil {
		t.Error(p)
	}
	long := strings.Repeat("ы", 3000)
	p = w.Prepare(long+" "+long, "")
	if x := p[0].Exact; len(x) != 2 || len(x[0]) != MaxWordBytes || x[0] != x[1] {
		t.Error("a long word is not cut the same way twice")
	}
	// no key and no word holds a sign that a database could trip over
	for _, x := range w.Tokens("it's 'a' \\b\\ \"c\" d:e f~g h^i <j> k&l|m!n*o", "") {
		for _, s := range append([]string{x.Exact}, x.Forms...) {
			if strings.ContainsAny(s, "'\"\\ &|!*<>()") {
				t.Errorf("%q", s)
			}
		}
	}
}

func TestCacheHasALimitAndForgets(t *testing.T) {
	w := small(t, Options{Cache: 20})
	for i := range 500 {
		w.Tokens("house"+strings.Repeat("a", i), "")
	}
	if w.keys.size() > 20 || w.says.size() > 20 || w.keys.size() == 0 {
		t.Fatal(w.keys.size(), w.says.size())
	}
	w.Forget()
	if w.keys.size()+w.says.size() != 0 {
		t.Fatal("the cache was not emptied")
	}
	// what was in the making when the cache was emptied does not come back
	w.says.get("house", func() (string, evidence) { w.says.forget(); return "house", evidence{} })
	if w.says.size() != 0 {
		t.Error("a word came back after Forget")
	}
}

func TestManyGoroutines(t *testing.T) {
	w := small(t, Options{Cache: 8})
	texts := []string{"The children went home", "De kinderen gingen naar huis", "Дети шли домой", "we kochten een house"}
	var want [][]Token
	for _, s := range texts {
		want = append(want, w.Tokens(s, ""))
	}
	var g sync.WaitGroup
	for n := range 8 {
		g.Go(func() {
			for i := range 300 {
				k := (i + n) % len(texts)
				if !reflect.DeepEqual(w.Tokens(texts[k], ""), want[k]) {
					t.Error("another answer")
					return
				}
				if i%50 == 0 {
					w.Forget()
				}
			}
		})
	}
	g.Wait()
}

func TestErrorsHoldNoWord(t *testing.T) {
	w := small(t, Options{})
	for _, q := range []string{"-secret", "se*", "!!"} {
		_, err := w.Parse(q)
		if err == nil || strings.Contains(err.Error(), "se") && strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", q, err)
		}
	}
	if _, err := w.Parse("secret", "secret-language"); !errors.Is(err, ErrLanguage) || strings.Contains(err.Error(), "secret") {
		t.Error(err)
	}
}

// Every token stands where it says, in order.
func TestOffsets(t *testing.T) {
	w := small(t, Options{})
	b, err := os.ReadFile("testdata/text.json")
	if err != nil {
		t.Fatal(err)
	}
	var in struct{ Cases []vector }
	if err = json.Unmarshal(b, &in); err != nil {
		t.Fatal(err)
	}
	for _, c := range append(in.Cases, vector{Text: "\xff\xfebad \xc3 bytes\xe2\x82"}) {
		last := 0
		for _, x := range w.Tokens(c.Text, "") {
			if x.Start < last || x.End <= x.Start || x.End > len(c.Text) {
				t.Errorf("%q: %v", c.Text, x)
			}
			last = x.Start
		}
	}
}
