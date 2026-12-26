// Package embed is the embed port: texts go in, a vector for each comes out, for a search by meaning (record 0078). The contract is
// atoom.embed.v1alpha1.EmbedService.
//
// A host sorts an error with [Classify] and [AttemptOf]. A driver makes a [Service] with [New] and gives it a [Backend], which asks
// the model server, and, when it has them, the reference vectors of its model. The service holds the rest of the contract: the
// request, the reach, the limits, the places of questions and documents, the space and its check, and the form of the vectors.
package embed
