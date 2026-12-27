package sealedfile

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	listForm = "atoom-sealed-headers-v1"
	// MaxHeader is the longest header in a list.
	MaxHeader = 1 << 20
	maxLine   = 512
)

// ListWriter writes a list of newer headers. A list is a new object each time; how files are grouped and what a list is called is the host's.
type ListWriter struct {
	out     io.Writer
	at      int64
	entries int
	err     error
}

// NewListWriter begins a list.
func NewListWriter(out io.Writer) (*ListWriter, error) {
	l := &ListWriter{out: out}
	l.write([]byte(listForm + "\n"))
	return l, l.err
}

func (l *ListWriter) write(p []byte) {
	if l.err == nil {
		var n int
		n, l.err = l.out.Write(p)
		l.at += int64(n)
	}
}

// Add writes the newer header of one file. It returns where the header lies in the list, so that a host that writes this down reads one header and not the whole list.
func (l *ListWriter) Add(header []byte) (offset, length int64, err error) {
	h, err := ReadHeader(header)
	if err != nil {
		return 0, 0, err
	}
	if len(header) > MaxHeader {
		return 0, 0, fmt.Errorf("%w: a header of %d octets", ErrOptions, len(header))
	}
	l.write(fmt.Appendf(nil, "file %s %d\n", b64.EncodeToString([]byte(h.ID)), len(header)))
	offset = l.at
	l.write(header)
	l.entries++
	return offset, int64(len(header)), l.err
}

// Close ends the list. A list without its end is refused by the reader.
func (l *ListWriter) Close() error {
	l.write(fmt.Appendf(nil, "end %d\n", l.entries))
	return l.err
}

// ReadList gives the header of each file in a list to each, in their order. An error of each ends it. The headers are not proven: Open passes over one that does not
// fit its file. When the list was cut, the error comes after the entries before the cut.
func ReadList(src io.Reader, each func(id string, header []byte) error) error {
	in := bufio.NewReader(src)
	line, err := readLine(in)
	if err != nil {
		return err
	}
	if line != listForm {
		return fmt.Errorf("%w: another list", ErrForm)
	}
	for n := 0; ; n++ {
		line, err := readLine(in)
		if err != nil {
			return err
		}
		if line == "end "+strconv.Itoa(n) {
			if _, err := in.ReadByte(); !errors.Is(err, io.EOF) {
				return fmt.Errorf("%w: something after the end of the list", ErrForm)
			}
			return nil
		}
		parts := strings.Split(line, " ")
		if len(parts) != 3 || parts[0] != "file" {
			return fmt.Errorf("%w: entry %d of the list", ErrForm, n+1)
		}
		length, err := strconv.Atoi(parts[2])
		if err != nil || length <= 0 || length > MaxHeader || strconv.Itoa(length) != parts[2] {
			return fmt.Errorf("%w: entry %d of the list", ErrForm, n+1)
		}
		header := make([]byte, length)
		if _, err := io.ReadFull(in, header); err != nil {
			return fmt.Errorf("%w: a list that was cut: %w", ErrForm, err)
		}
		h, err := ReadHeader(header)
		if err != nil {
			return err
		}
		if b64.EncodeToString([]byte(h.ID)) != parts[1] {
			return fmt.Errorf("%w: entry %d of the list has the header of another file", ErrForm, n+1)
		}
		if err := each(h.ID, header); err != nil {
			return err
		}
	}
}

func readLine(in *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		c, err := in.ReadByte()
		switch {
		case err != nil:
			return "", fmt.Errorf("%w: a list that was cut: %w", ErrForm, err)
		case c == '\n':
			return b.String(), nil
		case b.Len() == maxLine:
			return "", fmt.Errorf("%w: a line of the list is too long", ErrForm)
		}
		b.WriteByte(c)
	}
}
