package yubikey

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"

	"atoom.id/common/harden"
)

// secretMemory holds one secret (the PIN of an unlock; a PIN, a PUK or a management key of a call of the card service) in a page of
// anonymous memory that is locked into RAM (mlock: it is never swapped) and kept out of core dumps (MADV_DONTDUMP): a harden.Locked, the
// shared page code of record 0049. The driver writes it nowhere else.
//
// A secret has to reach the card as the bytes of one command, and that copy is on the Go heap: it is cleared once it is sent, and a copy
// that the runtime made in between is not. The host locks the Go heap with harden.Process. On a system that is not Linux nothing is
// held, so a driver there stays locked and the card service takes no secret.
type secretMemory struct {
	mu   sync.Mutex
	page *harden.Locked
	n    int
}

var errMemory = errors.New("yubikey: the secret cannot be held in locked memory")

// maxSecret is the longest secret: a management key is 24 octets, a PIN and a PUK are 8 at most.
const maxSecret = 64

// set copies the secret into the locked page. It fails, and holds nothing, when the memory cannot be locked.
func (m *secretMemory) set(secret []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(secret) == 0 || len(secret) > maxSecret {
		return errMemory
	}
	if m.page == nil {
		page, err := harden.NewLocked(os.Getpagesize())
		if err != nil {
			return fmt.Errorf("%w: %w", errMemory, err)
		}
		m.page = page
	}
	b := m.page.Bytes()
	clear(b)
	m.n = copy(b, secret)
	return nil
}

// held reports whether a secret is held.
func (m *secretMemory) held() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.n > 0
}

// get returns a copy of the secret for one call to the card, or false when none is held. The caller wipes the copy.
func (m *secretMemory) get() ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.n == 0 {
		return nil, false
	}
	return bytes.Clone(m.page.Bytes()[:m.n]), true
}

// view returns the secret in its page, with no copy: nil when none is held. It is for the one goroutine that owns the memory, and only
// until wipe or release.
func (m *secretMemory) view() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.n == 0 {
		return nil
	}
	return m.page.Bytes()[:m.n:m.n]
}

// wipe overwrites the secret. The page stays locked for the next one.
func (m *secretMemory) wipe() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.page != nil {
		m.page.Wipe()
	}
	m.n = 0
}

// release wipes the secret and gives the page back.
func (m *secretMemory) release() {
	m.wipe()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.page != nil {
		m.page.Release()
		m.page = nil
	}
}
