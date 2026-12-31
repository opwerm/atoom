package dynamodb

import (
	"fmt"

	"connectrpc.com/connect"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/rules"
)

// The limits of this engine. The rules of the item contract that every engine applies in the same way are store/rules.
const (
	// maxActions is the most writes one DynamoDB transaction holds. It is DynamoDB's limit, and lower than the contract's: a Transact that
	// needs more is refused (batch), never split, because a split is not all or none. Each put is one write and one more for each index
	// entry it adds or removes, each delete one and one more for each entry it removes, and a condition on a key that is not written one.
	maxActions = 100
	// maxValue is the longest value a put takes. DynamoDB's item limit is 400 KB for the whole item, attribute names included.
	maxValue = 380 * 1024
	// maxIndexName and maxIndexValue bound an index entry, whose name and value are part of a partition key (at most 2,048 bytes).
	maxIndexName  = 255
	maxIndexValue = 1024
)

var refuse = rules.Refuse

func batch(field string) *connect.Error { return refuse(connect.CodeInvalidArgument, "batch", field) }

func checkEntry(e *commonv1alpha1.IndexEntry, path string) error {
	return rules.CheckEntry(e, path, maxIndexName, maxIndexValue)
}

// noLog refuses a write that asks for a log row: the driver keeps no change log, and it never writes such a change without one.
func noLog(field string) error { return refuse(connect.CodeUnimplemented, "log", field) }

// checkTransact checks a Transact request before anything is read and returns what each condition expects, in order.
func checkTransact(req *storev1alpha1.TransactRequest) ([]rules.Expectation, error) {
	return rules.CheckTransactFor(req, rules.Engine{
		Put: func(i int, p *storev1alpha1.Put) error {
			if p.GetLog() {
				return noLog(fmt.Sprintf("puts[%d].log", i))
			}
			if len(p.GetValue()) > maxValue {
				return batch(fmt.Sprintf("puts[%d].value", i))
			}
			return nil
		},
		Delete: func(i int, d *storev1alpha1.Delete) error {
			if d.GetLog() {
				return noLog(fmt.Sprintf("deletes[%d].log", i))
			}
			return nil
		},
		Entry: checkEntry,
	})
}
