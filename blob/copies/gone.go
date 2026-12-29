package copies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Lines gives the host's files of a range of names, for [Copier.FindGone]: every line that has a file whose name is after after and,
// unless last is "", not after last, in byte order. Each line is whole, as for [Copier.Copy]. It gives every file the host knows in
// the range, also one that is on its way: a name the store holds and the host does not give is an alert.
//
// It may give them all at once, or a batch: it is called again with after set to the greatest name of the range that it gave, until
// it gives no name after that. A batch is complete up to its greatest name: every file the host knows after after and up to there
// is in it. With one file a line, that is the next lines in the order of the names.
type Lines func(ctx context.Context, after, last string) ([]Line, error)

// goneAtOnce is after how many copies found gone one call of [Copier.FindGone] stops: a store that lost so much, or came back
// empty, is one thing to say, and not one for each file.
const goneAtOnce = 100

// batchesAtOnce is after how many calls of [Lines] one call of [Copier.FindGone] stops inside a page: a page of few names may reach
// over very many files of the host.
const batchesAtOnce = 10

// position is where FindGone came to: the store's own page token, the last name of the pages before it, and, when a call stopped
// inside the page, the name up to which the names are judged.
type position struct {
	Token  string `json:"t"`
	After  string `json:"a"`
	Judged string `json:"m,omitempty"`
}

func (p position) String() (string, error) {
	b, err := json.Marshal(p)
	return string(b), err
}

// FindGone looks for copies of one store that are gone or have another size, without reading them: one page of the store's listing.
// from is "" or what the last call returned; a position that is lost starts from the beginning, and "" comes back after the last
// page. A store that takes adds only cannot be listed, and is left alone.
//
// One call asks lines at most 10 times. A page of few names over very many files takes several calls, each of which lists it again
// and goes on behind the names that are judged; an unknown name is told of once.
//
// A file that was put before the listing began, is not in its page, and is not found when asked for by name, loses its word
// ([BadCopy]) and the next [Copier.Copy] adds it. A copy of another size is damaged: it loses its word and stays, unless it was put
// after the listing began. A name that the host does not know raises [Unknown], and stays.
//
// A call that has found 100 copies gone stops there, raises [MuchGone] and returns from as it was with [ErrMuchGone], so that a host
// that calls until "" comes back stops too. It has taken back the words of
// those 100 only, each asked for by name; the rest keep theirs, and no name is called unknown. The next call goes on behind them,
// for they are not asked for again.
//
// A name whose question fails does not stop the listing: its word stays, the call goes on, and it returns where it came to together
// with what failed. The next listing asks for it again. So an error does not say that the returned position is from: take it, and go
// on. When 100 names fail in one call the store is failing: the call stops there and returns from.
func (c *Copier) FindGone(ctx context.Context, name, from string, lines Lines) (string, error) {
	s, err := c.store(name)
	if err != nil {
		return from, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var t tally
	next, err := c.findGone(ctx, s, from, lines, &t)
	switch {
	case errors.Is(err, ErrAddOnly):
		return "", nil
	case err != nil:
		next = from
	}
	if err = errors.Join(err, errors.Join(t.failed...)); err != nil {
		return next, fmt.Errorf("copies: store %q: %w", name, err)
	}
	return next, nil
}

// tally is what one call of FindGone counts: the copies found gone, and the questions for a name that failed.
type tally struct {
	gone   int
	failed []error
}

// errFailing stops a call in which the store failed for name after name.
var errFailing = errors.New("copies: the store fails for name after name")

func (c *Copier) findGone(ctx context.Context, s *store, from string, lines Lines, t *tally) (string, error) {
	var at position
	if from != "" && json.Unmarshal([]byte(from), &at) != nil {
		at = position{}
	}
	began := c.o.Now()
	lctx, cancel := context.WithTimeout(ctx, c.o.Idle)
	page, token, err := s.Store.List(lctx, at.Token)
	cancel()
	if err != nil {
		return "", err
	}
	if token != "" && token == at.Token {
		return "", errors.New("the store answered the same page token twice")
	}
	there := make(map[string]Entry, len(page))
	last := at.After
	for _, e := range page {
		if e.Name <= last {
			return "", errors.New("the store did not list its names in byte order")
		}
		last = e.Name
		there[e.Name] = e
	}
	// The names up to start are judged: those of the pages before, and those of this one that an earlier call came to.
	start := max(at.After, at.Judged)
	end, next := "", ""
	if token != "" {
		end = last
		p := position{Token: token, After: last}
		if at.Judged > last {
			p.Judged = at.Judged
		}
		if next, err = p.String(); err != nil {
			return "", err
		}
		if len(page) == 0 {
			return next, nil // no range yet: nothing can be said of a name
		}
	}
	known := make(map[string]bool, len(page)) // the names of the page that the host gave
	stopped := ""                             // the name that the call stops at inside the page; "" when it comes to the end
	for after, batch := start, 1; ; batch++ {
		ls, err := lines(ctx, after, end)
		if err != nil {
			return "", err
		}
		came := after // the greatest name of the range that was given
		for _, l := range ls {
			for _, f := range l.Files {
				if _, ok := there[f.Name]; ok {
					known[f.Name] = true
				}
				if f.Name > came && (end == "" || f.Name <= end) {
					came = f.Name
				}
			}
			if err := c.findInLine(ctx, s, l, there, began, start, end, t); err != nil {
				return "", err
			}
			if t.gone >= goneAtOnce {
				c.o.Alert(Alert{Kind: MuchGone, Store: s.Name})
				return from, ErrMuchGone
			}
			if len(t.failed) >= goneAtOnce {
				return from, errFailing
			}
		}
		// Nothing further: also the end of a host that gives the same lines whatever after is.
		if came == after || came == end {
			break
		}
		after = came
		if batch == batchesAtOnce {
			stopped = came
			break
		}
	}
	for _, e := range page {
		if !known[e.Name] && e.Name > start && (stopped == "" || e.Name <= stopped) {
			c.o.Alert(Alert{Kind: Unknown, Store: s.Name, File: e.Name})
		}
	}
	if stopped != "" {
		return position{Token: at.Token, After: at.After, Judged: stopped}.String()
	}
	return next, nil
}

func (c *Copier) findInLine(ctx context.Context, s *store, l Line, there map[string]Entry, began time.Time, after, end string, t *tally) (err error) {
	marks, err := c.o.State.Get(ctx, s.Name, l.Name)
	if err != nil {
		return err
	}
	changed := false
	defer func() {
		if changed {
			err = errors.Join(err, c.o.State.Put(context.WithoutCancel(ctx), s.Name, l.Name, marks))
		}
	}()
	for i := range marked(marks, l.Files) {
		if t.gone >= goneAtOnce || len(t.failed) >= goneAtOnce {
			break
		}
		f, m := l.Files[i], &marks[i]
		if f.Name <= after || (end != "" && f.Name > end) || m.Missing {
			continue
		}
		e, listed := there[f.Name]
		if !listed {
			if !m.Put.Before(began) {
				continue // put while the store was listed
			}
			var gone bool
			e, gone, err = c.byName(ctx, s, f.Name)
			switch {
			case err != nil && ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				t.failed = append(t.failed, fmt.Errorf("file %q: %w", f.Name, err))
				continue
			case gone:
				m.Bad, m.Missing, changed = true, true, true
				c.alert(BadCopy, s, l, f)
				t.gone++
				continue
			}
		}
		// A copy put since the listing began may have been replaced: the size of the page is that of the one before.
		if !m.Bad && m.Put.Before(began) && e.Size != UnknownSize && e.Size != f.Size {
			m.Bad, changed = true, true
			c.alert(BadCopy, s, l, f)
		}
	}
	return nil
}

// byName asks the store for one name, without reading it.
func (c *Copier) byName(ctx context.Context, s *store, name string) (e Entry, gone bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.o.Idle)
	defer cancel()
	if f, ok := s.Store.(Finder); ok {
		e, err = f.Find(ctx, name)
	} else {
		e = Entry{Name: name, Size: UnknownSize}
		r, oerr := s.Store.Open(ctx, name)
		if oerr == nil {
			_ = r.Close()
		}
		err = oerr
	}
	if errors.Is(err, ErrAbsent) {
		return e, true, nil
	}
	return e, false, err
}

// Forget takes a line out of the state of every store, for a line the host does not have any more. It changes nothing in a store.
func (c *Copier) Forget(ctx context.Context, line string) error {
	names := make([]string, 0, len(c.o.Targets))
	for _, t := range c.o.Targets {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	var errs []error
	for _, name := range names {
		s := c.stores[name]
		s.mu.Lock()
		if err := c.o.State.Forget(ctx, name, line); err != nil {
			errs = append(errs, fmt.Errorf("copies: store %q, line %q: %w", name, line, err))
		}
		s.mu.Unlock()
	}
	return errors.Join(errs...)
}
