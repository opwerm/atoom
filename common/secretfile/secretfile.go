// Package secretfile reads a secret that lies in a file, such as a systemd credential or a mounted Secret, so that a secret is never a
// flag or an environment variable: those show up in process lists, manifests and crash reports.
//
// # The one rule of a secret
//
// A password, a token, a PIN or a passphrase that a setting names by its file is read with [Secret], by every driver and program. The
// file has at most [MaxSecret] bytes. Exactly one line end ("\n" or "\r\n") is cut from its end, if there is one. What is left is
// the secret: it is not empty and it holds no other line end and no zero byte. Nothing else is changed: spaces are part of it. A
// caller that knows more about its secret (a token that goes into a header) may refuse more, and never changes the bytes. The Rust
// twin is atoom_common::secretfile, and both are held to common/testdata/secretfile.json.
//
// [Read] and [ReadLine] are for what is not such a secret.
//
// No error holds the path or a byte of the content. A person may give the secret itself where the path of its file belongs, so the
// caller says which setting it was, never what was given. errors.Is still sees the cause, such as fs.ErrNotExist.
//
// A symbolic link is followed: the files of a mounted Kubernetes Secret are links. The mode and the owner of the file are not checked,
// because a mount sets them and not the program; who can read the file is the deployment's.
//
// Each call reads the file anew, so a secret that the deployment replaces is taken without a restart when the caller reads at each use.
// The content is an ordinary Go value: a caller that wants the bytes of [Read] gone clears them, and a string of [ReadLine] cannot be
// cleared.
package secretfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// ErrEmpty is the error of a file with nothing in it, or with a line end alone for [ReadLine].
var ErrEmpty = errors.New("secret file: empty")

// Read returns the bytes of the file as they are, at most limit of them. An empty file and a longer one are refused.
func Read(path string, limit int) ([]byte, error) {
	if path == "" {
		return nil, errors.New("secret file: no path given")
	}
	if limit <= 0 {
		return nil, errors.New("secret file: no limit given")
	}
	f, err := os.Open(path) //nolint:gosec // the path is the operator's own setting
	if err != nil {
		return nil, bare(err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	switch {
	case err != nil:
		err = bare(err)
	case len(b) > limit:
		err = fmt.Errorf("secret file: larger than %d bytes", limit)
	case len(b) == 0:
		err = ErrEmpty
	}
	if err != nil {
		clear(b)
		return nil, err
	}
	return b, nil
}

// MaxSecret is the most bytes of the file of a secret, its line end among them.
const MaxSecret = 64 << 10

// Secret reads a secret by the one rule of the package: [ReadLine] with [MaxSecret].
func Secret(path string) (string, error) { return ReadLine(path, MaxSecret) }

// ReadLine returns a secret of one line: the content of the file without the one line end ("\n" or "\r\n") that it may have. A file
// with another line end, or with a zero byte, is refused. Spaces are part of the secret. limit counts the bytes of the file, the line
// end among them.
func ReadLine(path string, limit int) (string, error) {
	b, err := Read(path, limit)
	if err != nil {
		return "", err
	}
	defer clear(b)
	s := string(b)
	if rest, ok := strings.CutSuffix(s, "\n"); ok {
		s = strings.TrimSuffix(rest, "\r")
	}
	switch {
	case s == "":
		return "", ErrEmpty
	case strings.ContainsAny(s, "\x00\r\n"):
		return "", errors.New("secret file: more than one line end, a carriage return alone, or a zero byte")
	}
	return s, nil
}

// bare takes the file name out of an error of the file system.
func bare(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("secret file: %w", err)
}
