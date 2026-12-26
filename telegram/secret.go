package telegram

import (
	"errors"
	"io"
	"os"
	"strings"
)

const maxSecretBytes = 4 << 10

// ReadSecret reads a secret of one line from a file, such as a systemd credential or a mounted Secret. The line feed at its end is not
// part of it. Its errors hold the path and no byte of the file.
func ReadSecret(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a configured file
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil {
		return "", err
	}
	s := strings.TrimRight(string(b), "\r\n")
	if len(b) > maxSecretBytes || s == "" || strings.ContainsAny(s, "\x00\r\n") {
		return "", errors.New("telegram: " + path + " does not hold a secret of one line, at most 4 KiB")
	}
	return s, nil
}
