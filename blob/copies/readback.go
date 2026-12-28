package copies

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ReadBack reads again the copies of one store that are due ([Target.ReadBack]), and says of each what it found: a right one gets a
// new date; one that is damaged or gone loses its word and raises [BadCopy]. A damaged copy stays as it is. One that is gone is added
// again by the next [Copier.Copy]. A store that takes adds only is not read: the library beside it reads it.
func (c *Copier) ReadBack(ctx context.Context, name string, lines []Line) error {
	s, err := c.store(name)
	if err != nil {
		return err
	}
	if s.ReadBack == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []error
	for _, l := range lines {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		err := c.readLine(ctx, s, l)
		if errors.Is(err, ErrAddOnly) {
			break
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("copies: store %q, line %q: %w", name, l.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (c *Copier) readLine(ctx context.Context, s *store, l Line) (err error) {
	marks, err := c.o.State.Get(ctx, s.Name, l.Name)
	if err != nil {
		return err
	}
	changed := 0
	save := func() error {
		if changed == 0 {
			return nil
		}
		changed = 0
		return c.o.State.Put(context.WithoutCancel(ctx), s.Name, l.Name, marks)
	}
	defer func() { err = errors.Join(err, save()) }()
	for i := range marked(marks, l.Files) {
		m := &marks[i]
		if m.Bad || (!m.Found.IsZero() && c.o.Now().Sub(m.Found) < s.ReadBack) {
			continue
		}
		if err := c.look(ctx, s, l, l.Files[i], m); err != nil {
			return err
		}
		if changed++; changed >= saveEvery {
			if err := save(); err != nil {
				return err
			}
		}
	}
	return nil
}

// look reads one copy and writes what it found into its mark.
func (c *Copier) look(ctx context.Context, s *store, l Line, f File, m *Mark) error {
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	right, err := c.compare(ctx, s, f)
	switch {
	case errors.Is(err, ErrAbsent):
		m.Bad, m.Missing = true, true
	case err != nil:
		return err
	case !right:
		m.Bad, m.Missing = true, false
	default:
		m.Bad, m.Missing, m.Found = false, false, c.o.Now()
		return nil
	}
	c.alert(BadCopy, s, l, f)
	return nil
}

// LookAgain looks at one file of one store once more, when the host asks: after it repaired the store, for one. A right copy gets
// its word back with a new date. In a store that takes adds only, the file is sent again. [ErrNotCopied] says the file has no mark in
// that store: the next [Copier.Copy] sends it anyway.
func (c *Copier) LookAgain(ctx context.Context, name string, l Line, file string) error {
	s, err := c.store(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	marks, err := c.o.State.Get(ctx, s.Name, l.Name)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l.Files, func(f File) bool { return f.Name == file })
	if i < 0 || i >= marked(marks, l.Files) {
		return ErrNotCopied
	}
	f, m := l.Files[i], &marks[i]
	err = c.look(ctx, s, l, f, m)
	if errors.Is(err, ErrAddOnly) {
		err = c.sendAgain(ctx, s, l, f, m)
	}
	if err != nil {
		return fmt.Errorf("copies: store %q, line %q: %w", name, l.Name, err)
	}
	return c.o.State.Put(context.WithoutCancel(ctx), s.Name, l.Name, marks)
}

func (c *Copier) sendAgain(ctx context.Context, s *store, l Line, f File, m *Mark) error {
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	switch err := c.send(ctx, s, f); {
	case err == nil, errors.Is(err, ErrThere):
		m.Bad, m.Missing, m.Put = false, false, c.o.Now()
		return nil
	case errors.Is(err, ErrDiffers):
		m.Bad = true
		c.alert(Differs, s, l, f)
		return nil
	case errors.Is(err, errSourceMissing):
		c.alert(SourceMissing, s, l, f)
		return nil
	case errors.Is(err, errSourceBad):
		c.alert(BadSource, s, l, f)
		return nil
	default:
		return err
	}
}
