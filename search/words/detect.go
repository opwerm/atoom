package words

import (
	"math"
	"unicode"
	"unicode/utf8"
)

// The detector reads a text as a row of words, each written in one language, where the language seldom changes from one word to the next
// and more often after a line or an empty line (a hidden Markov model). So a short line leans on its neighbours, and a message that
// mixes languages is cut where it changes. Every word gets each language that is likely enough: two, where it cannot tell.

// The first byte of a key of the table says what it is.
const (
	keyWord  = 1 // a common word, and how common it is
	keyTwo   = 2 // a letter after one letter
	keyThree = 3 // a letter after two letters
	keyOne   = 4 // a letter
	keyTag   = 5 // the tag of a language
)

// tuning holds the numbers of the detector. They were set on one half of the test sentences and measured on the other.
type tuning struct {
	rare        float64 // the logarithm of the share of words outside the table
	back        float64 // what it costs to fall back to fewer letters
	floor       float64 // a letter the language does not have
	cap         float64 // the most that one word can say against a language
	scale       float64 // words of a text depend on one another, so each counts for less than its number says
	change      float64 // the chance of another language at the next word
	changeLine  float64 // the same at a new line
	changeBreak float64 // the same after an empty line
	stranger    float64 // the weight of a language that was not asked for, against 1 for one that was
	hint        float64 // the weight of the hint
	enough      float64 // a word gets every language that is at least this likely
}

var defaultTuning = tuning{rare: -2.5, back: -2, floor: -11, cap: 9, scale: 0.8, change: 0.02, changeLine: 0.1, changeBreak: 0.2,
	stranger: 0.02, hint: 5, enough: 0.1}

type detector struct {
	table file
	tags  []string // the languages of the table, in its order
	at    []int    // for each of them its place among the declared languages, or -1
	tuning
}

// evidence is what one word says about its language.
type evidence struct {
	chance []float32 // for each language of the table, against 1 for the best one
	known  uint32    // the declared languages whose list knows the word
}

func newDetector(table file, declared []string) detector {
	d := detector{table: table, tuning: defaultTuning}
	table.values(table.step(table.root, keyTag), make([]byte, 0, 16), func(v []byte) {
		d.tags = append(d.tags, string(v[1:]))
		at := -1
		for i, t := range declared {
			if t == string(v[1:]) {
				at = i
			}
		}
		d.at = append(d.at, at)
	})
	return d
}

// row reads the probabilities of one key, a logarithm for each language; absent ones stay as they are.
func (d *detector) row(kind byte, key string, out []float64) bool {
	n := d.table.step(d.table.find(d.table.step(d.table.root, kind), key), 0)
	if n == 0 {
		return false
	}
	d.table.values(n, make([]byte, 0, 4), func(v []byte) {
		if len(v) == 2 && int(v[0]) <= len(out) {
			out[v[0]-1] = -float64(v[1]) / 12
		}
	})
	return true
}

// word gives, for each language of the table, the chance of a word, against 1 for the best one.
func (d *detector) word(w string) []float32 {
	n := len(d.tags)
	sum, one, common := make([]float64, n), make([]float64, n), make([]float64, n)
	for i := range sum {
		sum[i] = d.rare
	}
	r := []rune("  " + w + " ")
	letters := false
	for k := 2; k < len(r); k++ {
		letters = letters || unicode.IsLetter(r[k])
		for i := range one {
			one[i] = d.floor
		}
		lower := func(kind byte, key string, cost float64) {
			for i := range common {
				common[i] = math.Inf(-1)
			}
			d.row(kind, key, common)
			for i, x := range common {
				if x += cost; x > one[i] || kind == keyThree && !math.IsInf(x, -1) {
					one[i] = x
				}
			}
		}
		lower(keyOne, string(r[k]), 2*d.back)
		lower(keyTwo, string(r[k-1:k+1]), d.back)
		lower(keyThree, string(r[k-2:k+1]), 0)
		for i, x := range one {
			sum[i] += x
		}
	}
	out := make([]float32, n)
	if !letters { // a number says nothing
		for i := range out {
			out[i] = 1
		}
		return out
	}
	for i := range common {
		common[i] = math.Inf(-1)
	}
	d.row(keyWord, w, common)
	best := math.Inf(-1)
	for i := range sum {
		sum[i] = max(sum[i], common[i])
		best = max(best, sum[i])
	}
	for i := range sum {
		out[i] = float32(math.Exp(max(sum[i]-best, -d.cap) * d.scale))
	}
	return out
}

// languages gives each word the declared languages it may be in, as bits. word gives what one word says.
func (d *detector) languages(ws []raw, hint int, word func(string) evidence) []uint32 {
	n := len(d.tags)
	prior := make([]float64, n)
	total := 0.0
	for i := range prior {
		switch at := d.at[i]; {
		case at < 0:
			prior[i] = d.stranger
		case at == hint:
			prior[i] = d.hint
		default:
			prior[i] = 1
		}
		total += prior[i]
	}
	for i := range prior {
		prior[i] /= total
	}
	// forward and backward over the words, each step brought back to a sum of one
	fwd := make([]float64, n*len(ws))
	says := make([]float64, n*len(ws))
	known := make([]evidence, len(ws))
	last := prior
	for t, w := range ws {
		c := d.changeOf(w)
		if t == 0 {
			c = 1
		}
		now, sum := fwd[t*n:(t+1)*n], 0.0
		known[t] = word(w.word)
		for i := range now {
			says[t*n+i] = float64(known[t].chance[i])
			now[i] = ((1-c)*last[i] + c*prior[i]) * says[t*n+i]
			sum += now[i]
		}
		for i := range now {
			now[i] /= sum
		}
		last = now
	}
	out := make([]uint32, len(ws))
	back := make([]float64, n)
	for i := range back {
		back[i] = 1
	}
	for t := len(ws) - 1; t >= 0; t-- {
		sum := 0.0
		for i := range back {
			sum += fwd[t*n+i] * back[i]
		}
		for i := range back {
			if d.at[i] >= 0 && fwd[t*n+i]*back[i] >= d.enough*sum {
				out[t] |= 1 << d.at[i]
			}
		}
		out[t] |= d.visitor(known[t], out[t])
		c, mean, most := d.changeOf(ws[t]), 0.0, 0.0
		for i := range back {
			back[i] *= says[t*n+i]
			mean += prior[i] * back[i]
		}
		for i := range back {
			back[i] = (1-c)*back[i] + c*mean
			most = max(most, back[i])
		}
		for i := range back {
			back[i] /= most
		}
	}
	return out
}

// visitor finds the language of a single word from elsewhere, such as "invoice" in a Dutch message: the lists of the languages of the text
// do not know it, the list of another declared language does, and the word looks more like that one. Of several, the likeliest is taken.
func (d *detector) visitor(e evidence, set uint32) uint32 {
	if set == 0 || e.known == 0 || e.known&set != 0 {
		return 0
	}
	best, bit := float32(0), uint32(0)
	for i, at := range d.at {
		if at >= 0 && (e.known|set)>>at&1 == 1 && e.chance[i] > best {
			best, bit = e.chance[i], 1<<at
		}
	}
	return bit &^ set
}

func (d *detector) changeOf(w raw) float64 {
	switch {
	case w.paragraph:
		return d.changeBreak
	case w.line:
		return d.changeLine
	}
	return d.change
}

func hasLetter(w string) bool {
	for _, r := range w {
		if r < utf8.RuneSelf && (r < 'a' || r > 'z') {
			continue
		}
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}
