package dynamodb

import (
	"context"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// exportPage is the most items one strongly consistent Query of an Export asks for.
const exportPage = 100

// Export streams the items under the prefixes of the request, or every item, from pages of strongly consistent Queries. DynamoDB has no
// read of a whole table at one moment, so the guarantee is INTERVAL and no other: each item is right by itself, read between the two
// times of the stream, and items of one Transact can be torn; while nobody writes it is one moment. A caller that asks for SNAPSHOT is
// refused. No item carries the logged mark: the driver keeps no change log.
//
// It holds one page at a time and nothing in the engine, so any number of exports run at once. A slow caller holds the reading back.
func (s *Service) Export(ctx context.Context, req *connect.Request[storev1alpha1.ExportRequest], stream *connect.ServerStream[storev1alpha1.ExportResponse]) error {
	prefixes, err := export.CheckRequest(req.Msg, storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_INTERVAL)
	if err != nil {
		return s.refused(ctx, "Export", err)
	}
	if len(prefixes) == 0 {
		prefixes = [][]byte{nil}
	}
	writer := export.NewWriter(stream.Send)
	if err := writer.Start(storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_INTERVAL, timestamppb.New(s.now())); err != nil {
		return err
	}
	for _, prefix := range prefixes {
		expr, names, values := keyCondition([]byte{partItem}, prefix)
		var start map[string]types.AttributeValue
		for {
			out, err := s.api.Query(ctx, &awsdynamodb.QueryInput{
				TableName:                 aws.String(s.table),
				KeyConditionExpression:    aws.String(expr),
				ExpressionAttributeNames:  names,
				ExpressionAttributeValues: values,
				ConsistentRead:            aws.Bool(true),
				ExclusiveStartKey:         start,
				Limit:                     aws.Int32(exportPage),
			})
			if err != nil {
				return s.failed(ctx, "Export", err)
			}
			now := s.nowMs()
			for _, raw := range out.Items {
				it, err := decode(raw)
				if err != nil {
					return s.failed(ctx, "Export", err)
				}
				if !it.live(now) {
					continue
				}
				if err := writer.Add(&storev1alpha1.StoredItem{Item: it.driverItem()}); err != nil {
					return err
				}
			}
			if len(out.LastEvaluatedKey) == 0 {
				break
			}
			start = out.LastEvaluatedKey
		}
	}
	return writer.End(s.now())
}
