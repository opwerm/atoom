package copies

import (
	"context"
	"time"
)

// FileReport is one file in one store.
type FileReport struct {
	Line, Name, Store string
	Word              Word      // the word the store makes
	Has               bool      // the store gives the file its word: it is there, and so is every earlier file of the line
	Put               time.Time // when it was put there; zero when it was not
	Found             time.Time // when it was last read back and found right; zero when it never was
	Bad               bool      // the word was taken back from this copy
}

// Report is what the library knows of the lines, from the state alone: it calls no store.
type Report struct {
	Files []FileReport // for each line, each file in its order, one for each store
	// OldestNotOutside is the age of the oldest file that does not have the word [Outside], from [File.Completed]; 0 when every file
	// has it. With no store that makes the word, no file has it.
	OldestNotOutside time.Duration
}

// Has says whether a file has a word: every store that makes the word gives it. With no such store, no file has it. It reads the
// whole report.
func (r Report) Has(line, name string, w Word) bool {
	found := false
	for _, f := range r.Files {
		if f.Line == line && f.Name == name && f.Word == w {
			if !f.Has {
				return false
			}
			found = true
		}
	}
	return found
}

// Report makes the report of the lines.
func (c *Copier) Report(ctx context.Context, lines []Line) (Report, error) {
	var r Report
	now := c.o.Now()
	for _, l := range lines {
		marks := make([][]Mark, len(c.o.Targets))
		// has[t] is how many of the line's first files have the word in store t: up to the first that is not there or is bad.
		has := make([]int, len(c.o.Targets))
		outside, anyOutside := len(l.Files), false
		for t, target := range c.o.Targets {
			m, err := c.o.State.Get(ctx, target.Name, l.Name)
			if err != nil {
				return Report{}, err
			}
			marks[t] = m[:marked(m, l.Files)]
			for has[t] < len(marks[t]) && !marks[t][has[t]].Bad {
				has[t]++
			}
			if target.Word == Outside {
				outside, anyOutside = min(outside, has[t]), true
			}
		}
		if !anyOutside {
			outside = 0
		}
		if outside < len(l.Files) {
			if done := l.Files[outside].Completed; !done.IsZero() {
				r.OldestNotOutside = max(r.OldestNotOutside, now.Sub(done))
			}
		}
		for i, f := range l.Files {
			for t, target := range c.o.Targets {
				fr := FileReport{Line: l.Name, Name: f.Name, Store: target.Name, Word: target.Word, Has: i < has[t]}
				if i < len(marks[t]) {
					m := marks[t][i]
					fr.Put, fr.Found, fr.Bad = m.Put, m.Found, m.Bad
				}
				r.Files = append(r.Files, fr)
			}
		}
	}
	return r, nil
}
