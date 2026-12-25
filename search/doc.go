// Package search is the root of the search library: the search port, the contract for full-text search over documents that change
// (docs/search-port.md, record 0067). It holds the checks of a host's declaration (ParseDeclaration, NewSchema) and of a request
// (Schema.CheckApply, Schema.CheckSearch, Schema.CheckFacets, CheckMark), which every Go driver shares so that one request is refused in
// the same way by each, the limits of the contract, and the interface that a driver takes the language work through (Words).
//
// The contract is the proto package atoom.search.v1alpha1 (SearchWriteService, SearchReadService and their messages), generated into
// gen/atoom/search/v1alpha1 (messages) and gen/atoom/search/v1alpha1/searchv1alpha1connect (the ConnectRPC clients and handlers).
package search
