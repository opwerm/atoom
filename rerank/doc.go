// Package rerank is the rerank port: a question and candidate texts go in, a score for each candidate comes out, to order the hits
// of a search (record 0078). The contract is atoom.rerank.v1alpha1.RerankService.
//
// A host sorts an error with [Classify] and [AttemptOf]. A driver makes a [Service] with [New] and gives it a [Backend], which asks
// the model server, and, when it has them, a few plain questions whose answer is beyond doubt. The service holds the rest of the
// contract: the request, the reach, the limits, the places, the check of the order, and the form of the scores.
package rerank
