package ctaphid

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func FuzzFrames(f *testing.F) {
	one := newFrame(1, hidCBOR, []byte{0x00})
	long := make([]byte, frameSize)
	copy(long, []byte{0, 0, 0, 1, hidCBOR | initFlag, 0, 100})
	next := make([]byte, frameSize)
	copy(next, []byte{0, 0, 0, 1, 0})
	f.Add(one[:])
	f.Add(append(bytes.Clone(long), next...))
	f.Add([]byte{0, 0, 0, 1, hidCBOR | initFlag, 0xFF, 0xFF})
	f.Fuzz(func(t *testing.T, b []byte) {
		var a assembler
		for len(b) > 0 {
			n := min(len(b), frameSize)
			m, done, err := a.feed(b[:n])
			if err == nil && done && len(m.data) > maxMessage {
				t.Fatalf("a message of %d bytes", len(m.data))
			}
			if len(a.buf) > maxMessage {
				t.Fatalf("%d bytes are held", len(a.buf))
			}
			b = b[n:]
		}
	})
}

func FuzzSerial(f *testing.F) {
	f.Add([]byte{6, 2, 4, 1, 2, 3, 4})
	f.Add([]byte{10, 1, 2, 2, 0x3F, 2, 4, 1, 2, 3, 4})
	f.Add([]byte{3, 2, 0x81, 0xFF})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		n, ok := parseSerial(b)
		if ok && (n == 0 || len(b) < 7 || int(b[0]) != len(b)-1) {
			t.Fatalf("accepted %x", b)
		}
	})
}

func TestFrameRules(t *testing.T) {
	first := func(cmd byte, n int) []byte {
		f := make([]byte, frameSize)
		copy(f, []byte{0, 0, 0, 1, cmd | initFlag})
		binary.BigEndian.PutUint16(f[5:], uint16(n)) //nolint:gosec // a test's lengths fit in 16 bits
		return f
	}
	cont := func(seq byte) []byte {
		f := make([]byte, frameSize)
		f[4] = seq
		return f
	}
	t.Run("a rest of an earlier message is ignored", func(t *testing.T) {
		var a assembler
		if _, done, err := a.feed(cont(0)); done || err != nil {
			t.Error(done, err)
		}
	})
	t.Run("a wrong length is an error", func(t *testing.T) {
		var a assembler
		for _, n := range []int{0, 4, 63, 65} {
			if _, _, err := a.feed(make([]byte, n)); err == nil {
				t.Error(n)
			}
		}
	})
	t.Run("a first frame in the middle", func(t *testing.T) {
		var a assembler
		if _, _, err := a.feed(first(hidCBOR, 100)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.feed(first(hidKeepalive, 1)); err == nil {
			t.Error("accepted")
		}
	})
	t.Run("an error ends the message", func(t *testing.T) {
		var a assembler
		if _, _, err := a.feed(first(hidCBOR, 100)); err != nil {
			t.Fatal(err)
		}
		m, done, err := a.feed(first(hidError, 1))
		if err != nil || !done || m.cmd != hidError {
			t.Error(m.cmd, done, err)
		}
	})
	t.Run("the longest message", func(t *testing.T) {
		var a assembler
		_, done, err := a.feed(first(hidCBOR, maxMessage))
		for seq := 0; seq < 128 && err == nil; seq++ {
			if done {
				t.Fatal("done too early")
			}
			_, done, err = a.feed(cont(byte(seq)))
		}
		if err != nil || !done {
			t.Error(done, err)
		}
		if _, _, err := a.feed(first(hidCBOR, maxMessage+1)); err == nil {
			t.Error("longer than a message")
		}
	})
}
