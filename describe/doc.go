// Package describe is the describe port: a picture goes in, a description of it for search comes out (record 0071). The contract is
// atoom.describe.v1alpha1.DescribeService.
//
// A host sends a picture with [Send] and sorts an error with [Classify] and [AttemptOf]. A driver serves itself with [NewHandler],
// reads the request with [Start], holds it to its limits with the gate of atoom.id/model, and makes its answer with [Response] and
// its refusal with [Refusal].
package describe
