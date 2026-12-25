package words

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"sync"
)

// The cut: PostgreSQL keeps 255 places of one word, places up to 16383 and less than 1 MiB for one text, so a longer text becomes several
// places, on every database.
const (
	MaxWords      = 4000    // words of one place
	MaxRepeat     = 255     // times one word stands in one place
	MaxPlaceBytes = 500_000 // bytes of one place: every word as written and every different key once, each with WordBytes more
	WordBytes     = 10      // what a database keeps with a word beside its letters
	MaxWordBytes  = 400     // a longer word is known by its beginning
	minPrefix     = 3       // letters before the star of begin*
	defaultCache  = 50000
	rulesVersion  = "1" // any change of this package that changes a key raises it
)

// What a mark between the language and the word says. The keys of a text and of a query are different on purpose: two words that the
// list knows meet by the list alone, and any other two meet by the rules.
const (
	markBase    = ":" // a base word from the list
	markUnknown = "~" // the stem of a word the list does not know
	markKnown   = "^" // the stem of a word it knows
)

var (
	// ErrLanguage says that a language is not declared, or not known.
	ErrLanguage = errors.New("words: no such language")
	// ErrNoWord says that a query has nothing to look for: only signs, or only words to leave out.
	ErrNoWord = errors.New("words: the query names no word to look for")
	// ErrPrefix says that a beginning is too short.
	ErrPrefix = errors.New("words: begin* needs at least 3 letters")
)

// Options says which languages, which lists and how large the cache may be.
type Options struct {
	Languages []string // tags such as "en", "ru", "nl"; at least one, at most 32
	Lists     string   // the directory of a release of the word lists; empty: the rules alone, and no detection
	Digest    string   // the SHA-384 of its manifest.json, in hex
	Cache     int      // the most words in the cache; 0: 50,000; negative: none
}

type language struct {
	tag  string
	list *file // nil without lists
	rules
}

// Words does the language work for one set of languages. Many goroutines may use it.
type Words struct {
	langs  []language
	detect *detector // nil without lists
	build  string
	keys   cache[keyOf, []string]
	says   cache[string, evidence]
}

type keyOf struct {
	word  string
	langs uint32
	query bool
}

// New opens the lists and checks them against the digest.
func New(o Options) (*Words, error) {
	if len(o.Languages) == 0 || len(o.Languages) > 32 {
		return nil, fmt.Errorf("%w: name 1 to 32 languages", ErrLanguage)
	}
	w := &Words{}
	for i, t := range o.Languages {
		r, ok := languages[t]
		if !ok || slices.Contains(o.Languages[:i], t) {
			return nil, fmt.Errorf("%w: %q is unknown or named twice", ErrLanguage, t)
		}
		w.langs = append(w.langs, language{tag: t, rules: r})
	}
	if o.Lists != "" {
		lists, table, err := openLists(o.Lists, o.Digest, o.Languages)
		if err != nil {
			return nil, err
		}
		for i := range lists {
			w.langs[i].list = &lists[i]
		}
		d := newDetector(table, o.Languages)
		for _, t := range o.Languages {
			if !slices.Contains(d.tags, t) {
				return nil, fmt.Errorf("words: the detector of the release does not know %q", t)
			}
		}
		w.detect = &d
	} else if o.Digest != "" {
		return nil, errors.New("words: a digest without a directory of word lists")
	}
	tags := slices.Clone(o.Languages)
	slices.Sort(tags)
	h := sha512.Sum384([]byte("atoom.id/search/words\x00" + rulesVersion + "\x00" + strings.Join(tags, ",") + "\x00" + o.Digest))
	w.build = hex.EncodeToString(h[:])
	n := o.Cache
	if n == 0 {
		n = defaultCache
	}
	w.keys.limit, w.says.limit = n, n
	return w, nil
}

// Languages gives the languages in force.
func (w *Words) Languages() []string {
	var o []string
	for _, l := range w.langs {
		o = append(o, l.tag)
	}
	return o
}

// Build is a digest of everything that decides which keys a word gets: another one needs another index.
func (w *Words) Build() string { return w.build }

// Forget empties the cache, so that no word of a removed text stays in it. The memory is given back at the next garbage collection.
func (w *Words) Forget() {
	w.keys.forget()
	w.says.forget()
}

// Token is one word of a text.
type Token struct {
	Exact      string   // folded
	Forms      []string // the keys by which other forms of the word meet it; shared, not to be changed
	Start, End int      // its bytes in the text as sent
}

// Tokens cuts a text into words, finds the languages of each and gives its keys. hint is a language for what is too short to tell, or "";
// a hint that is not declared is ignored.
func (w *Words) Tokens(text, hint string) []Token {
	ws := split(text)
	sets := w.languagesOf(ws, hint)
	out := make([]Token, 0, len(ws))
	for i, x := range ws {
		if f := Fold(x.word); f != "" {
			out = append(out, Token{f, w.forms(x.word, sets[i], false), x.start, x.end})
		}
	}
	return out
}

// evidenceOf gives what one word says about its language, alone.
func (w *Words) evidenceOf(word string) evidence {
	return w.says.get(word, func() (string, evidence) {
		e := evidence{chance: w.detect.word(word)}
		if folded := Fold(word); hasLetter(word) {
			for i, l := range w.langs {
				if l.writes(word) && l.list.knows(folded) {
					e.known |= 1 << i
				}
			}
		}
		return strings.Clone(word), e
	})
}

func (w *Words) languagesOf(ws []raw, hint string) []uint32 {
	at := slices.IndexFunc(w.langs, func(l language) bool { return l.tag == hint })
	if w.detect != nil {
		return w.detect.languages(ws, at, w.evidenceOf)
	}
	set := uint32(1)<<len(w.langs) - 1
	if at >= 0 {
		set = 1 << at
	}
	out := make([]uint32, len(ws))
	for i := range out {
		out[i] = set
	}
	return out
}

// Detect gives the declared languages of a text, the one with the most words first; words that may be in two count for both. Nothing is
// returned for a text without letters, or in none of the declared languages.
func (w *Words) Detect(text, hint string) []string {
	ws := split(text)
	count := make([]int, len(w.langs))
	for i, set := range w.languagesOf(ws, hint) {
		if hasLetter(ws[i].word) {
			for j := range count {
				count[j] += int(set >> j & 1)
			}
		}
	}
	var at []int
	for j, n := range count {
		if n > 0 {
			at = append(at, j)
		}
	}
	slices.SortStableFunc(at, func(a, b int) int { return count[b] - count[a] })
	var out []string
	for _, j := range at {
		out = append(out, w.langs[j].tag)
	}
	return out
}

// forms gives the keys of a word in some languages, for a text or for a query.
func (w *Words) forms(word string, set uint32, query bool) []string {
	if set == 0 || !hasLetter(word) {
		return nil
	}
	return w.keys.get(keyOf{word, set, query}, func() (keyOf, []string) {
		folded := Fold(word)
		out := make([]string, 0, 3*bits.OnesCount32(set))
		for i, l := range w.langs {
			if set&(1<<i) != 0 && l.writes(word) {
				out = l.forms(out, word, folded, query)
			}
		}
		return keyOf{strings.Clone(word), set, query}, slices.Clip(out)
	})
}

func (l language) forms(out []string, word, folded string, query bool) []string {
	var bases []string
	if l.list != nil {
		bases = l.list.bases(folded)
	}
	for _, b := range bases {
		out = append(out, l.tag+markBase+b)
	}
	for _, s := range l.stems(word, folded) {
		// a word of a text says whether the list knows it; a word of a query looks for the unknown ones, and an unknown one for all
		if query || len(bases) == 0 {
			out = append(out, l.tag+markUnknown+s)
		}
		if len(bases) != 0 && !query || len(bases) == 0 && query {
			out = append(out, l.tag+markKnown+s)
		}
	}
	return out
}

// Piece is one place of a text, ready for a database.
type Piece struct {
	Exact []string // the folded words in order
	Forms []string // their keys, sorted, each once
}

// Cut splits the words of a text into places: a place ends before the word that would be its MaxWords+1st, or the MaxRepeat+1st that is
// written the same, or that would take it over MaxPlaceBytes. A cut is between two words, so never inside a character. No words, no place;
// a word is in a place also when it alone is larger than the cut, which MaxWordBytes leaves to a word of thousands of keys.
func Cut(ts []Token) (places [][]Token) {
	begin := 0
	var f Filling
	for i, t := range ts {
		if !f.take(t) {
			places = append(places, ts[begin:i])
			begin = i
			f.Reset()
			f.take(t)
		}
	}
	if begin < len(ts) {
		places = append(places, ts[begin:])
	}
	return places
}

// Filling is one place that is being filled, for a caller that puts several texts into one. The zero value is empty.
type Filling struct {
	words, size int
	count       map[string]int
	seen        map[string]bool
}

// Reset empties the place.
func (f *Filling) Reset() { *f = Filling{} }

// take adds a word, unless the place is full. An empty place takes any word.
func (f *Filling) take(t Token) bool {
	n := len(t.Exact) + WordBytes
	for _, k := range t.Forms {
		if !f.seen[k] {
			n += len(k) + WordBytes
		}
	}
	if f.words > 0 && (f.words == MaxWords || f.count[t.Exact] == MaxRepeat || f.size+n > MaxPlaceBytes) {
		return false
	}
	if f.count == nil {
		f.count, f.seen = map[string]int{}, map[string]bool{}
	}
	f.words++
	f.size += n
	f.count[t.Exact]++
	for _, k := range t.Forms {
		f.seen[k] = true
	}
	return true
}

// Add puts a whole text into the place, or says that it does not fit; the place is then full and only Reset makes it usable again.
func (f *Filling) Add(ts []Token) bool {
	for _, t := range ts {
		if !f.take(t) {
			return false
		}
	}
	return true
}

// Prepare turns a text into places: one, or more where it is longer than the cut (Cut). A text without a word is one empty place.
func (w *Words) Prepare(text, hint string) []Piece {
	places := Cut(w.Tokens(text, hint))
	if places == nil {
		return []Piece{{}}
	}
	out := make([]Piece, len(places))
	for i, ts := range places {
		p, seen := &out[i], map[string]bool{}
		for _, t := range ts {
			p.Exact = append(p.Exact, t.Exact)
			for _, f := range t.Forms {
				if !seen[f] {
					seen[f] = true
					p.Forms = append(p.Forms, f)
				}
			}
		}
		slices.Sort(p.Forms)
	}
	return out
}

// cache keeps at most limit entries: when half of them are new, the older half is dropped. An entry that is used stays.
type cache[K comparable, V any] struct {
	mu       sync.RWMutex
	limit    int
	forgets  int
	now, old map[K]entry[K, V]
}

type entry[K, V any] struct {
	key   K // shares no memory with a text
	value V
}

// get gives the value of k; fill gives a key that shares no memory with k, and the value.
func (c *cache[K, V]) get(k K, fill func() (K, V)) V {
	if c.limit < 2 {
		_, v := fill()
		return v
	}
	c.mu.RLock()
	e, fresh := c.now[k]
	ok := fresh
	if !fresh {
		e, ok = c.old[k]
	}
	forgets := c.forgets
	c.mu.RUnlock()
	if fresh {
		return e.value
	}
	if !ok {
		e.key, e.value = fill()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forgets != forgets { // the cache was emptied in between: this word must not come back
		return e.value
	}
	if len(c.now) >= c.limit/2 {
		c.old, c.now = c.now, nil
	}
	if c.now == nil {
		c.now = map[K]entry[K, V]{}
	}
	c.now[e.key] = e
	return e.value
}

func (c *cache[K, V]) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgets++
	c.now, c.old = nil, nil
}

func (c *cache[K, V]) size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.now) + len(c.old)
}
