package words

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// file is a word list or the detector's table: a minimal automaton over the bytes of its keys (FORMAT.md of the word lists).
type file struct {
	arcs []byte
	root uint32
}

const (
	fileMagic = "atomwl\x00\x01"
	lastArc   = 1 << 8
	endOfKey  = 1 << 9
	toShift   = 10
)

var errFile = errors.New("words: not a word list of this format")

func newFile(b []byte) (file, error) {
	if len(b) < 20 || string(b[:8]) != fileMagic || len(b)%4 != 0 {
		return file{}, errFile
	}
	f := file{b[16:], binary.LittleEndian.Uint32(b[12:])}
	n := uint32(len(f.arcs) / 4) //nolint:gosec // labels and numbers of an arc are cut out of 32 bits on purpose
	if n != binary.LittleEndian.Uint32(b[8:]) || f.root == 0 || f.root >= n {
		return file{}, errFile
	}
	// no arc may lead outside, forward or to itself, and the last one must close its node: then every walk ends
	at := uint32(1)
	for i := uint32(1); i < n; i++ {
		u := f.arc(i)
		if u>>toShift >= at {
			return file{}, errFile
		}
		if u&lastArc != 0 {
			at = i + 1
		}
	}
	if at != n {
		return file{}, errFile
	}
	return f, nil
}

func (f file) arc(i uint32) uint32 { return binary.LittleEndian.Uint32(f.arcs[4*i:]) }

// step follows one byte; 0 is nowhere.
func (f file) step(node uint32, c byte) uint32 {
	if node == 0 {
		return 0
	}
	for ; ; node++ {
		u := f.arc(node)
		if byte(u) == c { //nolint:gosec // labels and numbers of an arc are cut out of 32 bits on purpose
			return u >> toShift
		}
		if u&lastArc != 0 || byte(u) > c { //nolint:gosec // labels and numbers of an arc are cut out of 32 bits on purpose
			return 0
		}
	}
}

func (f file) find(node uint32, key string) uint32 {
	for i := 0; i < len(key) && node != 0; i++ {
		node = f.step(node, key[i])
	}
	return node
}

// values calls do with every value under a node, in order. The value is good until do returns.
func (f file) values(node uint32, buf []byte, do func([]byte)) {
	if node == 0 {
		return
	}
	for ; ; node++ {
		u := f.arc(node)
		v := append(buf, byte(u)) //nolint:gosec // labels and numbers of an arc are cut out of 32 bits on purpose
		if u&endOfKey != 0 {
			do(v)
		}
		if to := u >> toShift; to != 0 {
			f.values(to, v, do)
		}
		if u&lastArc != 0 {
			return
		}
	}
}

// knows reports whether the list holds a folded word.
func (f file) knows(w string) bool { return f.step(f.find(f.root, w), 0) != 0 }

// bases gives the base words of a folded word, or nothing if the list does not know the word.
func (f file) bases(w string) (out []string) {
	f.values(f.step(f.find(f.root, w), 0), make([]byte, 0, 48), func(v []byte) {
		if len(v) < 2 || int(v[0])+int(v[1]) > len(w) {
			return
		}
		out = append(out, w[v[0]:len(w)-int(v[1])]+string(v[2:]))
	})
	slices.Sort(out)
	return out
}

type manifestFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

type manifest struct {
	Format int          `json:"format"`
	Fold   int          `json:"fold"`
	Detect manifestFile `json:"detect"`
	Lists  []struct {
		Language string `json:"language"`
		manifestFile
	} `json:"lists"`
}

func (m manifestFile) open(dir string) (file, error) {
	if m.Name == "" || filepath.Base(m.Name) != m.Name {
		return file{}, errFile
	}
	b, err := os.ReadFile(filepath.Join(dir, m.Name)) //nolint:gosec // the caller names the file
	if err != nil {
		return file{}, err
	}
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != m.SHA256 {
		return file{}, fmt.Errorf("words: %s is not the file its manifest names", m.Name)
	}
	return newFile(b)
}

// openLists reads the lists of some languages from a release, and the detector's table.
func openLists(dir, digest string, tags []string) (lists []file, detect file, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json")) //nolint:gosec // the caller names the file
	if err != nil {
		return nil, file{}, err
	}
	if h := sha512.Sum384(b); hex.EncodeToString(h[:]) != digest {
		return nil, file{}, fmt.Errorf("words: the word lists in %s have another digest than the one asked for", dir)
	}
	var m manifest
	if err = json.Unmarshal(b, &m); err != nil {
		return nil, file{}, err
	}
	if m.Format != 1 || m.Fold != foldVersion {
		return nil, file{}, fmt.Errorf("words: word lists of format %d and folding %d; this package reads 1 and %d", m.Format, m.Fold, foldVersion)
	}
	for _, t := range tags {
		i := slices.IndexFunc(m.Lists, func(l struct {
			Language string `json:"language"`
			manifestFile
		}) bool {
			return l.Language == t
		})
		if i < 0 {
			return nil, file{}, fmt.Errorf("words: the release has no list for %q", t)
		}
		f, err := m.Lists[i].open(dir)
		if err != nil {
			return nil, file{}, err
		}
		lists = append(lists, f)
	}
	detect, err = m.Detect.open(dir)
	return lists, detect, err
}
