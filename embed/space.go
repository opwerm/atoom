package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Model is what makes the vectors of one space. A driver that lists a model never edits its entry: a new revision is a new entry.
type Model struct {
	Name, Revision, Pooling string
	Dimensions              uint32
	// The prefixes are put before each text of their role.
	QuestionPrefix, DocumentPrefix string
}

// normalising is fixed by the contract: every vector has length 1.
const normalising = "l2"

// SpaceName is the name of the space of a model: "emb1-" and 16 hex digits of the SHA-256 of seven fields, each written as its length
// in bytes, ":" and its bytes. No release may rename a space: hosts would have to embed everything again. So nothing else goes in,
// and a change of this form needs a new prefix for models listed from then on.
func SpaceName(m Model) string {
	h := sha256.New()
	for _, f := range []string{
		m.Name, m.Revision, m.Pooling, strconv.FormatUint(uint64(m.Dimensions), 10), normalising, m.QuestionPrefix, m.DocumentPrefix,
	} {
		_, _ = h.Write([]byte(strconv.Itoa(len(f)) + ":" + f))
	}
	return "emb1-" + hex.EncodeToString(h.Sum(nil)[:8])
}
