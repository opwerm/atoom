package words

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The measurements need the release of the word lists (WORDS_LISTS, WORDS_DIGEST) and public corpora (WORDS_CORPORA); measure/README.md
// says which. Without them they are skipped.
func corpora(t testing.TB) string {
	d := os.Getenv("WORDS_CORPORA")
	if d == "" {
		t.Skip("WORDS_CORPORA is not set")
	}
	return d
}

func released(t testing.TB, tags ...string) *Words {
	t.Helper()
	d := os.Getenv("WORDS_LISTS")
	if d == "" {
		t.Skip("WORDS_LISTS is not set")
	}
	w, err := New(Options{Languages: tags, Lists: d, Digest: os.Getenv("WORDS_DIGEST")})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func readLines(t testing.TB, path string, do func(string)) {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // the caller names the file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		if r, err = gzip.NewReader(f); err != nil {
			t.Fatal(err)
		}
	}
	s := bufio.NewScanner(r)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		do(s.Text())
	}
}

// sentences gives n sentences of Tatoeba in a fixed random order; half 0 is for setting numbers, half 1 for measuring.
func sentences(t testing.TB, tag string, half, n int) []string {
	var o []string
	i := 0
	readLines(t, filepath.Join(corpora(t), "tatoeba", tag, tag+".txt.gz"), func(l string) {
		if i++; i%2 == half {
			o = append(o, l)
		}
	})
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // samples of a measurement, drawn with a fixed seed
	r.Shuffle(len(o), func(i, j int) { o[i], o[j] = o[j], o[i] })
	return o[:min(n, len(o))]
}

func common(t testing.TB, tag string, n int) []string {
	type wc struct {
		w string
		n int
	}
	var o []wc
	readLines(t, filepath.Join(os.Getenv("WORDS_PAIRS"), "frequency-"+tag+".tsv.gz"), func(l string) {
		w, c, _ := strings.Cut(l, "\t")
		x := wc{w: Fold(w)}
		_, _ = fmt.Sscan(c, &x.n)
		o = append(o, x)
	})
	slices.SortFunc(o, func(a, b wc) int { return cmp.Or(b.n-a.n, strings.Compare(a.w, b.w)) })
	var ws []string
	seen := map[string]bool{}
	for _, x := range o {
		if !seen[x.w] && len(ws) < n {
			seen[x.w] = true
			ws = append(ws, x.w)
		}
	}
	return ws
}

func meet(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
}

// The schemes that were compared: which keys a word gets in a text and in a query.
type scheme struct {
	name string
	keys func(l language, w string, query bool) []string
}

var schemes = []scheme{
	{"rules alone", func(l language, w string, _ bool) []string { return l.stems(w, Fold(w)) }},
	{"list alone", func(l language, w string, _ bool) []string { return append(l.list.bases(Fold(w)), "="+Fold(w)) }},
	{"both, always (prototype)", func(l language, w string, _ bool) []string {
		return append(append(l.list.bases(Fold(w)), Fold(w)), l.stems(w, Fold(w))...)
	}},
	{"rules only if one is unknown", func(l language, w string, q bool) []string { return append(l.forms(nil, w, Fold(w), q), "="+Fold(w)) }},
}

// TestTreebanks holds the keys against words whose base a person wrote down (Universal Dependencies).
func TestTreebanks(t *testing.T) {
	for tag, dirs := range map[string][]string{"en": {"en"}, "nl": {"nl", "nl2"}, "ru": {"ru", "ru2"}} {
		l := released(t, tag).langs[0]
		lemmas := map[string]map[string]int{}
		for _, d := range dirs {
			fs, _ := filepath.Glob(filepath.Join(corpora(t), "ud", d, "*.conllu"))
			if len(fs) == 0 {
				t.Fatal("no treebank")
			}
			for _, f := range fs {
				readLines(t, f, func(s string) {
					c := strings.Split(s, "\t")
					if len(c) < 5 || c[3] == "PROPN" || c[3] == "X" || c[3] == "PUNCT" || c[3] == "SYM" || !l.writes(strings.ToLower(c[1])) || !l.writes(strings.ToLower(c[2])) {
						return
					}
					w := strings.ToLower(c[1])
					if lemmas[w] == nil {
						lemmas[w] = map[string]int{}
					}
					lemmas[w][Fold(c[2])]++
				})
			}
		}
		var top []string
		for _, w := range common(t, tag, 4000) {
			if lemmas[w] != nil && len(top) < 2000 {
				top = append(top, w)
			}
		}
		for _, s := range schemes {
			// found: a word of a text and its base in a query, by occurrences and by different words
			hit, all, hitTypes, types := 0, 0, 0, 0
			var missed []string
			for w, ls := range lemmas {
				text := s.keys(l, w, false)
				for b, n := range ls {
					if b == Fold(w) || n < 2 {
						continue
					}
					all += n
					types++
					if meet(text, s.keys(l, b, true)) {
						hit += n
						hitTypes++
					} else {
						missed = append(missed, fmt.Sprintf("%05d %s/%s", n, w, b))
					}
				}
			}
			// wrong: a common word in a query meets a word that shares no base with it
			index := map[string][]string{}
			for w := range lemmas {
				for _, k := range s.keys(l, w, false) {
					index[k] = append(index[k], w)
				}
			}
			bad, joined, right := 0, 0, 0
			var ex []string
			for _, q := range top {
				seen := map[string]bool{}
				wrong := false
				for _, k := range s.keys(l, q, true) {
					for _, v := range index[k] {
						if seen[v] || Fold(v) == Fold(q) {
							continue
						}
						seen[v] = true
						joined++
						share := lemmas[v][Fold(q)] > 0 || lemmas[q][Fold(v)] > 0
						for b := range lemmas[v] {
							share = share || lemmas[q][b] > 0
						}
						if share {
							right++
						} else {
							wrong = true
							ex = append(ex, q+"→"+v)
						}
					}
				}
				if wrong {
					bad++
				}
			}
			t.Logf("%s | %-28s | found %.1f%% of occurrences, %.1f%% of %d pairs | wrong: %.1f%% of %d common words, %.1f%% of what is joined",
				tag, s.name, 100*float64(hit)/float64(all), 100*float64(hitTypes)/float64(types), types, 100*float64(bad)/float64(len(top)), len(top), 100*float64(joined-right)/float64(joined))
			if s.name == schemes[3].name {
				slices.Sort(missed)
				slices.Reverse(missed)
				t.Log("missed", missed[:min(60, len(missed))])
				rand.New(rand.NewPCG(1, 1)).Shuffle(len(ex), func(i, j int) { ex[i], ex[j] = ex[j], ex[i] }) //nolint:gosec // samples of a measurement, drawn with a fixed seed
				t.Log("wrong", ex[:min(60, len(ex))])
			}
		}
	}
}

type sample struct {
	tag  string
	n    int
	text string
}

func samples(t testing.TB, file string) (o []sample) {
	readLines(t, filepath.Join(corpora(t), file), func(l string) {
		c := strings.SplitN(l, "\t", 3)
		s := sample{tag: c[0], text: c[2]}
		_, _ = fmt.Sscan(c[1], &s.n)
		o = append(o, s)
	})
	return o
}

type score struct{ words, in, alone, foreign, sizes, texts, best, none int }

// judge runs the detector over samples of the declared languages. in: the right language is among those of the word; alone: it is the
// only one; best: most words of the text have it at one half or more.
func judge(w *Words, ss []sample, group func(sample) string) map[string]*score {
	o := map[string]*score{}
	half := *w.detect
	half.enough = 0.5
	for _, s := range ss {
		at := slices.IndexFunc(w.langs, func(l language) bool { return l.tag == s.tag })
		k := group(s)
		if at < 0 || k == "" {
			continue
		}
		if o[k] == nil {
			o[k] = &score{}
		}
		x := o[k]
		ws := split(s.text)
		for _, set := range w.detect.languages(ws, -1, w.evidenceOf) {
			x.words++
			n := 0
			for i := range w.langs {
				n += int(set >> i & 1)
			}
			x.sizes += n
			if n == 0 {
				x.none++
			}
			if set>>at&1 == 1 {
				x.in++
				if n == 1 {
					x.alone++
				}
			}
			if set&^(1<<at) != 0 {
				x.foreign++
			}
		}
		right := 0
		for _, set := range half.languages(ws, -1, w.evidenceOf) {
			right += int(set >> at & 1)
		}
		x.texts++
		if 2*right > len(ws) {
			x.best++
		}
	}
	return o
}

func (s score) String() string {
	p := func(a, b int) float64 { return 100 * float64(a) / float64(max(b, 1)) }
	return fmt.Sprintf("best %5.1f%% | right among them %5.1f%% | alone %5.1f%% | a wrong one %5.1f%% | none %4.1f%% | languages %.2f",
		p(s.best, s.texts), p(s.in, s.words), p(s.alone, s.words), p(s.foreign, s.words), p(s.none, s.words), float64(s.sizes)/float64(max(s.words, 1)))
}

func TestDetector(t *testing.T) {
	file := cmp.Or(os.Getenv("WORDS_SAMPLES"), "test.tsv")
	ss := samples(t, file)
	for _, tags := range [][]string{{"en", "ru", "nl"}, Known()} {
		w := released(t, tags...)
		for _, main := range []string{"en", "nl", "ru", ""} {
			m := judge(w, ss, func(s sample) string {
				if main != "" && s.tag != main {
					return ""
				}
				return fmt.Sprintf("%2d", s.n)
			})
			for _, n := range []string{" 1", " 2", " 3", " 5", " 8", "13", "20", "40"} {
				t.Logf("%2d declared | %-3s | %s words | %s", len(tags), cmp.Or(main, "all"), n, m[n])
			}
		}
		if len(tags) > 3 {
			m := judge(w, ss, func(s sample) string {
				if s.n != 5 {
					return ""
				}
				return s.tag
			})
			for _, l := range tags {
				t.Logf("%s at 5 words | %s", l, m[l])
			}
		}
	}
}

type labelled struct {
	text string
	tags []string // of each word
}

func (x *labelled) add(tag, text string) {
	if text != "" {
		x.text += text
		for range split(text) {
			x.tags = append(x.tags, tag)
		}
	}
}

// TestMixed measures messages of two languages: the ones of measure/mixed.tsv, and two sentences of Tatoeba on one line.
func TestMixed(t *testing.T) {
	groups := map[string][]labelled{}
	readLines(t, "measure/mixed.tsv", func(l string) {
		tag, s, ok := strings.Cut(l, "\t")
		if !ok || l[0] == '#' {
			return
		}
		var x labelled
		for s != "" {
			a, rest, _ := strings.Cut(s, "[")
			x.add(tag, a)
			in, rest, _ := strings.Cut(rest, "]")
			other, piece, _ := strings.Cut(in, ":")
			x.add(other, piece)
			s = rest
		}
		groups["written"] = append(groups["written"], x)
	})
	for _, p := range [][2]string{{"en", "nl"}, {"nl", "en"}, {"ru", "en"}, {"nl", "ru"}} {
		a, b := sentences(t, p[0], 1, 1000), sentences(t, p[1], 1, 1000)
		for i := range a {
			var x labelled
			x.add(p[0], a[i]+" ")
			x.add(p[1], b[i])
			groups["two sentences"] = append(groups["two sentences"], x)
		}
	}
	for _, tags := range [][]string{{"en", "ru", "nl"}, Known()} {
		w := released(t, tags...)
		for _, g := range []string{"written", "two sentences"} {
			var words, in, alone, foreign, sizes int
			for _, x := range groups[g] {
				for i, set := range w.languagesOf(split(x.text), "") {
					at := slices.Index(tags, x.tags[i])
					n := 0
					for j := range tags {
						n += int(set >> j & 1)
					}
					words++
					sizes += n
					has := set>>at&1 == 1
					if has {
						in++
					}
					if has && n == 1 {
						alone++
					}
					if set&^(1<<at) != 0 {
						foreign++
					}
					if g == "written" && !has && len(tags) == 3 {
						t.Logf("missed: %s in %q", split(x.text)[i].word, x.text)
					}
				}
			}
			p := func(a int) float64 { return 100 * float64(a) / float64(words) }
			t.Logf("%2d declared | %-13s | %d texts, %d words | right among them %.1f%% | alone %.1f%% | a wrong one %.1f%% | languages %.2f",
				len(tags), g, len(groups[g]), words, p(in), p(alone), p(foreign), float64(sizes)/float64(words))
		}
	}
}

// TestStrangers measures texts in languages that were not declared: every key they get is a wrong one.
func TestStrangers(t *testing.T) {
	ss := samples(t, cmp.Or(os.Getenv("WORDS_SAMPLES"), "test.tsv"))
	w := released(t, "en", "ru", "nl")
	words, keyed := map[string]int{}, map[string]int{}
	for _, s := range ss {
		if slices.Contains([]string{"en", "ru", "nl"}, s.tag) {
			continue
		}
		for _, set := range w.languagesOf(split(s.text), "") {
			for _, k := range []string{fmt.Sprintf("%2d words", s.n), s.tag} {
				words[k]++
				if set != 0 {
					keyed[k]++
				}
			}
		}
	}
	var ks []string
	for k := range words {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	for _, k := range ks {
		t.Logf("3 declared, a text in another language | %s | %.1f%% of the words are taken for a declared one", k, 100*float64(keyed[k])/float64(words[k]))
	}
	for i, l := range []string{"Привіт, як справи? Завтра йдемо в кіно", "Kaip sekasi? Rytoj einame į kiną", "Ek het gister 'n nuwe huis gekoop"} {
		t.Log(i, l, w.Detect(l, ""))
	}
}

// TestTuning walks the numbers of the detector one by one on the half of the samples that is for it.
func TestTuning(t *testing.T) {
	if os.Getenv("WORDS_TUNE") == "" {
		t.Skip("WORDS_TUNE is not set")
	}
	ss := samples(t, "dev.tsv")
	ss = slices.DeleteFunc(ss, func(s sample) bool { return s.n > 8 || slices.Contains([]string{"bs", "hr", "sr"}, s.tag) })
	three, all := released(t, "en", "ru", "nl"), released(t, slices.DeleteFunc(Known(), func(t string) bool { return t == "bs" || t == "hr" })...)
	try := func(name string, set func(*tuning, float64), values ...float64) {
		for _, v := range values {
			x := defaultTuning
			set(&x, v)
			for _, w := range []*Words{three, all} {
				w.detect.tuning = x
				w.Forget()
				m := judge(w, ss, func(sample) string { return "all" })
				t.Logf("%-8s %6.2f | %2d | %s", name, v, len(w.langs), m["all"])
			}
		}
	}
	try("rare", func(x *tuning, v float64) { x.rare = v }, -4, -3, -2.5, -2, -1)
	try("back", func(x *tuning, v float64) { x.back = v }, -3, -2, -1)
	try("cap", func(x *tuning, v float64) { x.cap = v }, 5, 7, 9, 12)
	try("scale", func(x *tuning, v float64) { x.scale = v }, 0.6, 0.8, 1)
	try("change", func(x *tuning, v float64) { x.change = v }, 0.005, 0.01, 0.02, 0.05)
	try("stranger", func(x *tuning, v float64) { x.stranger = v }, 0.005, 0.02, 0.05, 0.1)
	try("enough", func(x *tuning, v float64) { x.enough = v }, 0.03, 0.05, 0.1, 0.2)
}

// TestPairs asks whether a text with a form of a word is found by a query with the word, end to end: the text goes through detection,
// and the query is in every declared language. The form stands in a sentence of Tatoeba that holds it, and alone where there is none.
func TestPairs(t *testing.T) {
	type pair struct{ tag, form, base, text string }
	read := func(file string) (ps []pair) {
		readLines(t, "measure/"+file, func(l string) {
			if c := strings.Split(l, "\t"); len(c) == 3 {
				ps = append(ps, pair{c[0], c[1], c[2], ""})
			}
		})
		return ps
	}
	tests := map[string][]pair{"research": read("pairs.tsv"), "everyday": read("everyday.tsv")}
	want := map[string]map[string]string{}
	for _, ps := range tests {
		for _, p := range ps {
			if want[p.tag] == nil {
				want[p.tag] = map[string]string{}
			}
			want[p.tag][strings.ToLower(p.form)] = ""
		}
	}
	for tag, forms := range want {
		for _, s := range sentences(t, tag, 1, 1<<30) {
			for _, x := range split(s) {
				if v, ok := forms[x.word]; ok && v == "" {
					forms[x.word] = s
				}
			}
		}
	}
	for _, tags := range [][]string{{"en", "ru", "nl"}, {"en", "ru", "nl", "es", "de"}, Known()} {
		rulesOnly, err := New(Options{Languages: tags})
		if err != nil {
			t.Fatal(err)
		}
		for name, w := range map[string]*Words{"rules alone": rulesOnly, "with lists": released(t, tags...)} {
			for _, test := range []string{"research", "everyday"} {
				for _, alone := range []bool{false, true} {
					found, all := map[string]int{}, map[string]int{}
					var missed []string
					for _, p := range tests[test] {
						if !slices.Contains(tags, p.tag) {
							continue
						}
						text := want[p.tag][strings.ToLower(p.form)]
						if alone || text == "" {
							text = p.form
						}
						e, err := w.Parse(p.base)
						if err != nil {
							t.Fatal(err)
						}
						ok := false
						for _, s := range w.Mark(e, text, "") {
							ok = ok || strings.EqualFold(text[s.Start:s.End], strings.Split(p.form, "'")[0]) && !strings.EqualFold(p.form, p.base)
						}
						all[p.tag]++
						if ok {
							found[p.tag]++
						} else {
							missed = append(missed, p.tag+":"+p.form+"/"+p.base)
						}
					}
					f, a := 0, 0
					for _, tag := range tags {
						f, a = f+found[tag], a+all[tag]
					}
					if name != "with lists" {
						missed = nil
					}
					t.Logf("%2d declared | %-8s | %-11s | alone %-5v | %d of %d | en %d/%d ru %d/%d nl %d/%d | missed %v", len(tags), test, name, alone, f, a,
						found["en"], all["en"], found["ru"], all["ru"], found["nl"], all["nl"], missed)
				}
			}
		}
	}
}

// TestForeignBases asks the question of the research again, with detection on: of the 2,000 most common words of a language, how many are
// joined to a wrong word of the same language by a key of another language? The research counted up to 25 % with five lists and up to 55 %
// with 34.
func TestForeignBases(t *testing.T) {
	five := []string{"en", "ru", "nl", "es", "de"}
	for _, tags := range [][]string{{"en", "ru", "nl"}, five, Known()} {
		w := released(t, tags...)
		all := uint32(1)<<len(tags) - 1
		for _, tag := range five {
			at := slices.Index(tags, tag)
			if at < 0 {
				continue
			}
			vocabulary := common(t, tag, 50000)
			index := map[string][]string{} // a key of a query, and the words that have it
			for _, v := range vocabulary {
				for _, k := range w.forms(v, all, true) {
					if !strings.HasPrefix(k, tag) {
						index[k] = append(index[k], v)
					}
				}
			}
			own := func(v string) []string {
				l := w.langs[at]
				return append(append(l.list.bases(v), v), l.stems(v, v)...)
			}
			context := map[string]string{}
			for _, v := range vocabulary[:2000] {
				context[v] = ""
			}
			for _, s := range sentences(t, tag, 1, 200000) {
				for _, x := range split(s) {
					f := Fold(x.word)
					if v, ok := context[f]; ok && v == "" {
						context[f] = s
					}
				}
			}
			out := []string{}
			for _, how := range []string{"in a sentence", "alone", "no detection"} {
				bad, n := 0, 0
				var ex []string
				for _, v := range vocabulary[:2000] {
					text := v
					if how == "in a sentence" {
						if text = context[v]; text == "" {
							continue
						}
					}
					n++
					var keys []string
					if how == "no detection" {
						keys = w.forms(v, all, false)
					} else {
						for _, x := range w.Tokens(text, "") {
							if x.Exact == v {
								keys = x.Forms
								break
							}
						}
					}
					mine := own(v)
				found:
					for _, k := range keys {
						for _, q := range index[k] {
							if q != v && !meet(mine, own(q)) {
								bad++
								ex = append(ex, v+"→"+q+" ("+k+")")
								break found
							}
						}
					}
				}
				out = append(out, fmt.Sprintf("%s %.2f%% of %d", how, 100*float64(bad)/float64(n), n))
				if how == "in a sentence" {
					t.Log(tag, ex[:min(12, len(ex))])
				}
			}
			t.Logf("%2d declared | %s | wrong joins: %s", len(tags), tag, strings.Join(out, " | "))
		}
	}
}

// TestCost counts the keys that a text gets: with the detector as it is, with one language for each word, and with all of them.
func TestCost(t *testing.T) {
	for _, tags := range [][]string{{"en", "ru", "nl"}, Known()} {
		w := released(t, tags...)
		var ws [][]raw
		for _, tag := range []string{"en", "ru", "nl"} {
			for _, s := range sentences(t, tag, 1, 5000) {
				ws = append(ws, split(s))
			}
		}
		for _, enough := range []float64{0.5, 0.1, 0.03, -1} {
			w.detect.enough = enough
			words, keys, bytes := 0, 0, 0
			for _, s := range ws {
				for i, set := range w.languagesOf(s, "") {
					words++
					for _, k := range w.forms(s[i].word, set, false) {
						keys++
						bytes += len(k)
					}
				}
			}
			t.Logf("%2d declared | a language from %.2f on | %.2f keys and %.1f bytes of keys for each word", len(tags), enough, float64(keys)/float64(words), float64(bytes)/float64(words))
		}
		n, keys := 0, 0
		for _, v := range common(t, "nl", 2000) {
			e, err := w.Parse(v)
			if err == nil {
				n++
				keys += len(e.All[0][0].Forms)
			}
		}
		t.Logf("%2d declared | a word of a query, in every language: %.1f keys", len(tags), float64(keys)/float64(n))
	}
}

// TestLoad measures the time to open the lists and what they take in memory.
func TestLoad(t *testing.T) {
	if os.Getenv("WORDS_LISTS") == "" {
		t.Skip("WORDS_LISTS is not set")
	}
	for _, tags := range [][]string{{"en", "ru", "nl"}, Known()} {
		heap := func() uint64 {
			runtime.GC()
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.HeapAlloc
		}
		before := heap()
		var took []time.Duration
		var w *Words
		for range 5 {
			at := time.Now()
			w = released(t, tags...)
			took = append(took, time.Since(at))
		}
		slices.Sort(took)
		loaded := heap()
		seen := map[string]bool{}
		for _, tag := range []string{"en", "ru", "nl"} {
			for _, s := range sentences(t, tag, 1, 100000) {
				w.Tokens(s, "")
				if len(seen) < 200000 {
					for _, x := range split(s) {
						seen[x.word] = true
					}
				}
			}
		}
		n := len(seen)
		seen = nil //nolint:ineffassign // so that heap does not count it
		a, b := w.keys.size(), w.says.size()
		full := heap()
		w.Forget()
		after := heap()
		t.Logf("%2d declared | opened in %v (median of 5) | lists %.1f MB | cache of %d and %d entries (%d words seen) %.1f MB | after Forget %.1f MB more than at first", len(tags),
			took[2].Round(100*time.Microsecond), float64(loaded-before)/1e6, a, b, n, float64(full-loaded)/1e6, (float64(after)-float64(loaded))/1e6)
		runtime.KeepAlive(w)
	}
}

func BenchmarkPrepare(b *testing.B) {
	for _, tags := range [][]string{{"en", "ru", "nl"}, Known()} {
		w := released(b, tags...)
		var texts []string
		words := 0
		for _, tag := range []string{"en", "ru", "nl"} {
			ss := sentences(b, tag, 1, 20000)
			for i := 0; i+10 <= len(ss); i += 10 {
				texts = append(texts, strings.Join(ss[i:i+10], " "))
				words += len(split(texts[len(texts)-1]))
			}
		}
		for _, cache := range []int{defaultCache, -1} {
			b.Run(fmt.Sprintf("languages=%d/cache=%d", len(tags), cache), func(b *testing.B) {
				w.keys.limit, w.says.limit = cache, cache
				w.Forget()
				n := 0
				for i := 0; b.Loop(); i++ {
					for _, p := range w.Prepare(texts[i%len(texts)], "") {
						n += len(p.Exact)
					}
				}
				b.ReportMetric(float64(n)/b.Elapsed().Seconds(), "words/s")
			})
		}
	}
}
