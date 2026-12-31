package telegram

import (
	"fmt"

	"atoom.id/common/secretfile"
)

// ReadSecret reads a secret from a file, such as a systemd credential or a mounted Secret, by the one rule of the repository
// (atoom.id/common/secretfile.Secret). Its errors hold neither the path nor a byte of the file.
func ReadSecret(path string) (string, error) {
	s, err := secretfile.Secret(path)
	if err != nil {
		return "", fmt.Errorf("telegram: %w", err)
	}
	return s, nil
}
