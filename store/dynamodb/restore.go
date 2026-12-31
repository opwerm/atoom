package dynamodb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/rules"
)

// maxItemSize is DynamoDB's limit of one item, attribute names included.
const maxItemSize = 400 * 1024

// checkRestore checks a Restore request whole, before anything is read (store/rules, with the bounds of this engine), and returns its
// items in order. An item is written with its index entries in one transaction, so it has at most maxActions - 1 of them. An item too
// large for DynamoDB is refused here, because a write that DynamoDB refuses would leave the items before it written.
func checkRestore(req *storev1alpha1.RestoreRequest) ([]*stored, error) {
	var items []*stored
	_, err := rules.CheckRestoreFor(req, rules.Engine{
		Item: func(i int, st *storev1alpha1.StoredItem) error {
			if st.GetLogged() {
				// The driver keeps no change log, so the item would lose the mark without a word.
				return noLog(fmt.Sprintf("items[%d].logged", i))
			}
			if len(st.GetItem().GetValue()) > maxValue {
				return batch(fmt.Sprintf("items[%d].item.value", i))
			}
			return nil
		},
		Entry: checkEntry,
		Restored: func(i int, r rules.Restored) error {
			s := &stored{key: []byte(r.Key), version: r.Version, value: r.Value, indexes: entriesOf(r.Indexes), counter: r.Counter}
			if r.Expires != nil {
				s.expMs, s.hasExp = *r.Expires, true
			}
			if len(s.indexes) > maxActions-1 {
				return batch(fmt.Sprintf("items[%d].item.indexes", i))
			}
			if itemSize(s.attributes()) > maxItemSize {
				return batch(fmt.Sprintf("items[%d].item.value", i))
			}
			items = append(items, s)
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// itemSize is the size of an item as DynamoDB counts it (the names and the values of its attributes), rounded up where the count is not
// exact: a number is at most 21 bytes, and a list or a map has 3 bytes, and 1 more for each element.
func itemSize(m map[string]types.AttributeValue) int {
	n := 0
	for name, av := range m {
		n += len(name) + valueSize(av)
	}
	return n
}

func valueSize(av types.AttributeValue) int {
	switch v := av.(type) {
	case *types.AttributeValueMemberB:
		return len(v.Value)
	case *types.AttributeValueMemberS:
		return len(v.Value)
	case *types.AttributeValueMemberN:
		return 21
	case *types.AttributeValueMemberL:
		n := 3
		for _, e := range v.Value {
			n += 1 + valueSize(e)
		}
		return n
	case *types.AttributeValueMemberM:
		return 3 + len(v.Value) + itemSize(v.Value)
	}
	return 0
}

// is reports whether an item of the table is the item of a Restore: the same version, value, expiry, counter and index entries. The
// idempotency keys of adds are not part of it, since no read shows them.
func (s *stored) is(o *stored) bool {
	return s.version == o.version && bytes.Equal(s.value, o.value) && s.hasExp == o.hasExp && (!s.hasExp || s.expMs == o.expMs) &&
		s.counter == o.counter &&
		slices.EqualFunc(s.indexes, o.indexes, func(a, b entry) bool { return a.name == b.name && bytes.Equal(a.value, b.value) })
}

// Restore writes items at the version they had, each only where the table holds nothing under its key (store/docs/store-port.md
// "Restore"). The items are written one after the other, each with its index entries in one write, on the condition that the key is not in
// the table: a conditional PutItem, or a transaction when the item has entries. A call that fails in the middle has restored the items
// before that point; the same request again answers SAME for them.
func (s *Service) Restore(ctx context.Context, req *connect.Request[storev1alpha1.RestoreRequest]) (*connect.Response[storev1alpha1.RestoreResponse], error) {
	if !s.restore {
		return nil, s.refused(ctx, "Restore", refuse(connect.CodeUnimplemented, "restore", ""))
	}
	items, err := checkRestore(req.Msg)
	if err != nil {
		return nil, s.refused(ctx, "Restore", err)
	}
	res := &storev1alpha1.RestoreResponse{Outcomes: make([]storev1alpha1.RestoreOutcome, 0, len(items))}
	for _, it := range items {
		o, err := s.restoreOne(ctx, it)
		if err != nil {
			return nil, s.failed(ctx, "Restore", err)
		}
		res.Outcomes = append(res.Outcomes, o)
	}
	return connect.NewResponse(res), nil
}

// restoreOne writes one item where nothing is. A write that finds something reads what is there and compares; when the read finds nothing
// (DynamoDB freed an expired item in between, or the transaction met another writer that then failed), it writes again. TAKEN is
// always the result of a read, never of the refused write alone.
func (s *Service) restoreOne(ctx context.Context, it *stored) (storev1alpha1.RestoreOutcome, error) {
	cond, names, values := guard(nil)
	actions := []action{{kind: kindPut, item: types.TransactWriteItem{Put: &types.Put{
		TableName: aws.String(""), Item: it.attributes(), ConditionExpression: aws.String(cond),
		ExpressionAttributeNames: names, ExpressionAttributeValues: values,
	}}}}
	for _, e := range it.indexes {
		actions = append(actions, action{kind: kindPut, item: types.TransactWriteItem{Put: &types.Put{
			TableName: aws.String(""), Item: it.entryAttributes(e),
		}}})
	}
	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := sleep(ctx, backoff(attempt)); err != nil {
				return 0, err
			}
		}
		if it.hasExp && it.expMs <= s.nowMs() {
			return storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_EXPIRED, nil
		}
		lost, err := s.write(ctx, actions)
		if err != nil {
			return 0, err
		}
		if !lost {
			return storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_RESTORED, nil
		}
		out, err := s.api.GetItem(ctx, &awsdynamodb.GetItemInput{TableName: aws.String(s.table), Key: itemKey(it.key), ConsistentRead: aws.Bool(true)})
		if err != nil {
			return 0, err
		}
		if len(out.Item) == 0 {
			continue
		}
		held, err := decode(out.Item)
		if err != nil {
			return 0, err
		}
		if held.is(it) {
			return storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_SAME, nil
		}
		return storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_TAKEN, nil
	}
	return 0, errors.New("dynamodb: the restore of an item lost its race eight times")
}
