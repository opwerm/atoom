package openai

import (
	"bytes"
	"encoding/json"
	"errors"
)

// The most elements of the arrays of a server's answer. A small answer can hold millions of empty ones, each of which takes many
// times its bytes when decoded.
const (
	maxChoices  = 16      // one is asked for
	maxSegments = 1 << 16 // a recording of a day in segments of more than a second
	maxUnread   = 1 << 10 // the times without text; the port of transcribe says the same
)

var errTooMany = errors.New("openai: an array of the answer is too long")

// decodeAtMost decodes a JSON array of at most most elements into out; null leaves it empty.
func decodeAtMost[T any](raw []byte, out *[]T, most int) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	switch t, err := d.Token(); {
	case err != nil:
		return err
	case t == nil:
		return nil
	case t != json.Delim('['):
		return errors.New("openai: not an array")
	}
	for d.More() {
		if len(*out) == most {
			return errTooMany
		}
		var v T
		if err := d.Decode(&v); err != nil {
			return err
		}
		*out = append(*out, v)
	}
	return nil
}
