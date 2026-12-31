package postgres

import (
	"bytes"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/rules"
)

// The limits of this engine. The rules of the item contract that every engine applies in the same way are store/rules.
const (
	// maxIndexName and maxIndexValue bound an index entry. Its name, value and key are one row of a B-tree index, whose rows PostgreSQL
	// holds to about 2,700 bytes; the bounds keep the three below that with room to spare. PostgreSQL text holds no NUL, so a name has
	// none. They are the DynamoDB driver's bounds too.
	maxIndexName  = 255
	maxIndexValue = 1024
)

var refuse = rules.Refuse

// engine is what this engine checks besides the contract.
var engine = rules.Engine{
	Entry: func(e *commonv1alpha1.IndexEntry, path string) error {
		return rules.CheckEntry(e, path, maxIndexName, maxIndexValue)
	},
}

// checkTransact checks a Transact request before anything is read and returns what each condition expects, in order.
func checkTransact(req *storev1alpha1.TransactRequest) ([]rules.Expectation, error) {
	return rules.CheckTransactFor(req, engine)
}

// prefixSuccessor is the first key after every key that starts with prefix: the prefix with its last byte raised by one. A key range is
// `key >= prefix AND key < successor`, never LIKE with the consumer's bytes. A key is printable ASCII, so the last byte is at most 0x7e and
// the successor is at most 0x7f, which still orders after every key under the collation "C".
func prefixSuccessor(prefix []byte) []byte {
	if len(prefix) == 0 {
		return nil
	}
	end := bytes.Clone(prefix)
	end[len(end)-1]++
	return end
}
