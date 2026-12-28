// Package embed is the embed port: texts go in, a vector for each comes out, for a search by meaning (record 0078). A driver may
// also take a picture into the same space (record 0088). The contract is atoom.embed.v1alpha1.EmbedService.
//
// A host sorts an error with [Classify] and [AttemptOf], and sends a picture with [SendPicture]. A driver makes a [Service] with
// [New] and gives it a [Backend], which asks the model server (a [PictureBackend] also for pictures), and, when it has them, the
// reference vectors of its model. The service holds the rest of the contract: the request, the reach, the limits, the places of
// questions and documents, the space and its checks, the preparation of a picture and the form of the vectors.
package embed
