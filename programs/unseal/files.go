package unseal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"

	"atoom.id/sealedfile"
)

// result is what became of the files of one run.
type result struct{ opened, refused, other int }

// job opens files. An empty to checks them and writes nothing.
type job struct {
	identities []sealedfile.Identity
	newer      []string // the lists of newer headers, the newest first
	to         string
	out        io.Writer
	total      result
}

// errStop ends the run: a card that does not answer is not the fault of one file.
var errStop = errors.New("unseal: stopped")

// path opens one file, or every file of a directory and those below it. A link is not followed.
func (j *job) path(ctx context.Context, root string) error {
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return j.file(ctx, root, filepath.Base(root))
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			j.total.other++
			j.line("skipped", rel, "not a regular file")
			return nil
		}
		return j.file(ctx, p, rel)
	})
}

func (j *job) line(state, name, rest string) {
	_, _ = fmt.Fprintf(j.out, "%-8s %q %s\n", state, name, rest)
}

// file opens one file. The error is for what ends the run; a file that does not open is a line and a number.
func (j *job) file(ctx context.Context, path, rel string) error {
	f, err := os.Open(path) //nolint:gosec // the path is the caller's
	if err != nil {
		j.total.refused++
		j.line("FAILED", rel, err.Error())
		return nil
	}
	defer func() { _ = f.Close() }()

	in := bufio.NewReaderSize(f, 64<<10)
	if b, _ := in.Peek(len(ageMagic)); string(b) != ageMagic {
		j.total.other++
		j.line("skipped", rel, "not an age file")
		return nil
	}
	var read bytes.Buffer
	raw, err := age.ExtractHeader(io.TeeReader(in, &read))
	if err != nil {
		j.total.refused++
		j.line("FAILED", rel, err.Error())
		return nil
	}
	h, err := sealedfile.ReadHeader(raw)
	if err != nil {
		j.total.refused++
		j.line("FAILED", rel, err.Error())
		return nil
	}
	newer, err := j.newerFor(h.ID)
	if err != nil {
		return err
	}
	s, err := sealedfile.OpenStream(ctx, io.MultiReader(&read, in), h.ID, j.identities, newer...)
	if err != nil {
		j.total.refused++
		j.line("FAILED", rel, err.Error())
		if !errors.Is(err, sealedfile.ErrKey) && !errors.Is(err, sealedfile.ErrForm) && ctx.Err() == nil && isNoAnswer(err) {
			return fmt.Errorf("%w: %w", errStop, err)
		}
		return ctx.Err()
	}
	size, err := j.write(s, rel)
	if err != nil {
		j.total.refused++
		j.line("FAILED", rel, err.Error())
		return ctx.Err()
	}
	j.total.opened++
	fields, err := json.Marshal(s.Fields)
	if err != nil {
		return err
	}
	j.line("ok", rel, fmt.Sprintf("id %q, %d octets, %s", h.ID, size, fields))
	return nil
}

const ageMagic = "age-encryption.org/v1\n"

// newerFor reads the lists again for each file, so that a long list never has to be in memory.
func (j *job) newerFor(id string) ([][]byte, error) {
	var found [][]byte
	for _, name := range j.newer {
		var own [][]byte
		err := func() error {
			f, err := os.Open(name) //nolint:gosec // the path is the caller's
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			return sealedfile.ReadList(bufio.NewReader(f), func(entry string, header []byte) error {
				if entry == id {
					own = append(own, bytes.Clone(header))
				}
				return nil
			})
		}()
		if err != nil {
			return nil, fmt.Errorf("the list %q: %w", name, err)
		}
		found = append(found, own...)
	}
	return found, nil
}

// write reads the content to its end. It writes to a temporary file first, and gives it its name only when the content is complete. The name is the one of the
// sealed file without .age: the fields inside a file may say anything, so they never choose a path.
func (j *job) write(content io.Reader, rel string) (int64, error) {
	if j.to == "" {
		return io.Copy(io.Discard, content)
	}
	final := filepath.Join(j.to, strings.TrimSuffix(rel, ".age"))
	if _, err := os.Lstat(final); !errors.Is(err, fs.ErrNotExist) {
		return 0, errors.New("there is something under this name in the target already")
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(final), ".unseal-*")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, content)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), final)
	}
	return n, err
}
