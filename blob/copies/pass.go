package copies

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"
)

// saveEvery is after how many new or changed marks of a line the state is written, besides at the end of the line. A pass that dies
// loses at most these, and the next one finds the files there.
const saveEvery = 1000

// Copy makes one pass of copying to every store, side by side, so that a slow or missing store holds up no other. The error joins
// what failed; an alert is not an error.
func (c *Copier) Copy(ctx context.Context, lines []Line) error {
	errs := make([]error, len(c.o.Targets))
	var wg sync.WaitGroup
	for i, t := range c.o.Targets {
		wg.Go(func() { errs[i] = c.CopyStore(ctx, t.Name, lines) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// CopyStore makes one pass of copying to one store: line after line, and in a line file after file. A line stops at the first file
// that cannot be copied, and the next line goes on. A line whose files are all there costs the reading of its marks.
func (c *Copier) CopyStore(ctx context.Context, name string, lines []Line) error {
	s, err := c.store(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	p := &pass{c: c, s: s}
	var errs []error
	for _, l := range lines {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := p.line(ctx, l); err != nil {
			errs = append(errs, fmt.Errorf("copies: store %q, line %q: %w", name, l.Name, err))
		}
	}
	return errors.Join(errs...)
}

// pass is one pass over one store.
type pass struct {
	c *Copier
	s *store
	// there is what the store held when the pass first needed it, for the lines whose state is empty; nil for a store that cannot be
	// listed.
	there  map[string]bool
	listed bool
}

// marked is how many of the marks are those of the line's first files.
func marked(marks []Mark, files []File) int {
	n := 0
	for n < len(marks) && n < len(files) && marks[n].Name == files[n].Name {
		n++
	}
	return n
}

func (p *pass) line(ctx context.Context, l Line) (err error) {
	marks, err := p.c.o.State.Get(ctx, p.s.Name, l.Name)
	if err != nil {
		return err
	}
	n := marked(marks, l.Files)
	changed := 0
	save := func() error {
		if changed == 0 {
			return nil
		}
		changed = 0
		// What was done is kept, also when the pass was told to end.
		return p.c.o.State.Put(context.WithoutCancel(ctx), p.s.Name, l.Name, marks)
	}
	defer func() { err = errors.Join(err, save()) }()

	// First what is gone, in the line's order.
	for i := range n {
		if !marks[i].Missing {
			continue
		}
		m, ok, err := p.file(ctx, l, l.Files[i], false)
		if !ok {
			return err
		}
		marks[i] = m
		changed++
	}
	if n == len(l.Files) {
		return nil
	}
	// The state knows nothing of this line: the store may, and listing it saves sending what is there. A state that is never lost
	// knows that the line is new.
	if len(marks) == 0 && !p.s.LookOnly && !p.c.o.StateKept {
		if err := p.list(ctx); err != nil {
			return err
		}
	}
	// Marks of files the line no longer names at these places are not of this line: they are written over.
	marks = marks[:n]
	for _, f := range l.Files[n:] {
		m, ok, err := p.file(ctx, l, f, p.there[f.Name])
		if !ok {
			return err
		}
		marks = append(marks, m)
		if changed++; changed >= saveEvery {
			if err := save(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *pass) list(ctx context.Context) error {
	if p.listed {
		return nil
	}
	there := map[string]bool{}
	token := ""
	for {
		lctx, cancel := context.WithTimeout(ctx, p.c.o.Idle)
		page, next, err := p.s.Store.List(lctx, token)
		cancel()
		switch {
		case errors.Is(err, ErrAddOnly):
			p.there, p.listed = nil, true
			return nil
		case err != nil:
			return err
		}
		for _, e := range page {
			there[e.Name] = true
		}
		if next == "" {
			p.there, p.listed = there, true
			return nil
		}
		if next == token {
			return errors.New("the store answered the same page token twice")
		}
		token = next
	}
}

// file brings one file to the store. ok says that it is there and right, with its mark; when not, the line stops, with err when
// something failed that no alert says.
func (p *pass) file(ctx context.Context, l Line, f File, there bool) (m Mark, ok bool, err error) {
	w := p.c.watch(ctx)
	defer w.stop()
	defer func() { err = w.why(err) }()
	if p.s.LookOnly || there {
		right, err := p.c.compare(w, p.s, f)
		switch {
		case err == nil && right:
			now := p.c.o.Now()
			return Mark{Name: f.Name, Put: now, Found: now}, true, nil
		case err == nil:
			p.c.alert(Differs, p.s, l, f)
			return m, false, nil
		case !errors.Is(err, ErrAbsent):
			return m, false, err
		case p.s.LookOnly:
			return m, false, nil
		}
		// It was listed and is gone: it is sent.
	}

	switch err := p.c.send(w, p.s, f); {
	case err == nil, errors.Is(err, ErrThere):
		return Mark{Name: f.Name, Put: p.c.o.Now()}, true, nil
	case errors.Is(err, ErrTaken):
		// There already is not enough: the bytes decide.
		right, err := p.c.compare(w, p.s, f)
		switch {
		case err != nil:
			return m, false, err
		case !right:
			p.c.alert(Differs, p.s, l, f)
			return m, false, nil
		}
		now := p.c.o.Now()
		return Mark{Name: f.Name, Put: now, Found: now}, true, nil
	case errors.Is(err, ErrDiffers):
		p.c.alert(Differs, p.s, l, f)
		return m, false, nil
	case errors.Is(err, errSourceMissing):
		p.c.alert(SourceMissing, p.s, l, f)
		return m, false, nil
	case errors.Is(err, errSourceBad):
		p.c.alert(BadSource, p.s, l, f)
		return m, false, nil
	case errors.Is(err, ErrReadOnly):
		return m, false, fmt.Errorf("%w: a store that is only read is a target with LookOnly", err)
	default:
		return m, false, err
	}
}

func (c *Copier) alert(k Kind, s *store, l Line, f File) {
	c.o.Alert(Alert{Kind: k, Store: s.Name, Line: l.Name, File: f.Name})
}

// right reads r to its end and says whether it has the size and the hash of the file.
func right(r io.Reader, f File) (bool, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, f.Size+1))
	if err != nil {
		return false, err
	}
	return n == f.Size && [32]byte(h.Sum(nil)) == f.SHA256, nil
}

// compare reads the copy of a store and says whether it is the file.
func (c *Copier) compare(w *watch, s *store, f File) (bool, error) {
	r, err := s.Store.Open(w.ctx, f.Name)
	if err != nil {
		return false, err
	}
	defer func() { _ = r.Close() }()
	return right(w.reader(r), f)
}

var (
	errSourceMissing = errors.New("copies: the source has no such file")
	errSourceBad     = errors.New("copies: the source is not the file")
)

// send checks the source and then gives it to the store: it is read twice, so that a file that went bad is never sent, and the
// second reading is checked as it goes, so that one that changes in between is not kept.
func (c *Copier) send(w *watch, s *store, f File) error {
	open := func() (io.ReadCloser, error) {
		r, err := c.o.Source.Open(w.ctx, f.Name)
		if errors.Is(err, ErrAbsent) {
			return nil, errSourceMissing
		}
		if err != nil {
			return nil, fmt.Errorf("the source: %w", err)
		}
		return r, nil
	}
	r, err := open()
	if err != nil {
		return err
	}
	ok, err := right(w.reader(r), f)
	_ = r.Close()
	switch {
	case err != nil:
		return fmt.Errorf("the source: %w", err)
	case !ok:
		return errSourceBad
	}
	r, err = open()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	in := &checked{r: r, f: f, h: sha256.New()}
	err = s.Store.Create(w.ctx, f, w.reader(in))
	if in.bad {
		return errSourceBad
	}
	return err
}

// checked passes the file through and fails, before the last of its bytes is handed over, when they are not those of the file.
type checked struct {
	r    io.Reader
	f    File
	h    hash.Hash
	n    int64
	done bool
	bad  bool
}

var errChanged = errors.New("copies: the source changed while it was read")

func (c *checked) Read(p []byte) (int, error) {
	if c.bad {
		return 0, errChanged
	}
	if c.done {
		return 0, io.EOF
	}
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	if c.n < c.f.Size && err == nil {
		return n, nil
	}
	// The end of the file, by its size or by the source: there must be no more, and the bytes must be the file's.
	var more [1]byte
	m := 0
	if err == nil {
		m, err = io.ReadFull(c.r, more[:])
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
	}
	if m != 0 || c.n != c.f.Size || [32]byte(c.h.Sum(nil)) != c.f.SHA256 {
		c.bad = true
		return 0, errChanged
	}
	c.done = true
	return n, io.EOF
}
