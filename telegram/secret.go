package telegram

import (
	"errors"
	"fmt"
	"strings"

	"atoom.id/common/secretfile"
)

const maxSecretBytes = 4 << 10

// ReadSecret reads a secret of one line from a file, such as a systemd credential or a mounted Secret. The line feeds at its end are not
// part of it. Its errors hold neither the path nor a byte of the file (atoom.id/common/secretfile).
func ReadSecret(path string) (string, error) {
	b, err := secretfile.Read(path, maxSecretBytes)
	if err != nil && !errors.Is(err, secretfile.ErrEmpty) {
		return "", fmt.Errorf("telegram: %w", err)
	}
	s := strings.TrimRight(string(b), "\r\n")
	if s == "" || strings.ContainsAny(s, "\x00\r\n") {
		return "", errors.New("telegram: the file does not hold a secret of one line, at most 4 KiB")
	}
	return s, nil
}
