package receiver

import "io"

// SetWriteError makes every write of a new file fail with err, as a full disk does, and returns the function that puts the write
// back. For the tests only.
func SetWriteError(err error) (restore func()) {
	old := writeData
	writeData = func(io.Writer, []byte) error { return err }
	return func() { writeData = old }
}
