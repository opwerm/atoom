package otel

import "strings"

// services are the services of atoom's contracts and their methods: with the procedures that a main names itself, the only words
// that rpc.method can be. A test reads the .proto files of the repository and fails when one is missing here.
var services = map[string]string{
	"atoom.ask.v1alpha1.AskService":                   "Ask Cancel Capabilities Get",
	"atoom.blob.v1alpha1.BlobService":                 "Create Get List Put",
	"atoom.convert.v1alpha1.ConvertService":           "Capabilities Convert Draw",
	"atoom.describe.v1alpha1.DescribeService":         "Capabilities Describe",
	"atoom.destination.v1alpha1.DestinationService":   "Delete List Purge Put ReadBack",
	"atoom.directory.v1alpha1.DirectoryService":       "Capabilities GetAccount GetGroup GetTenant ListAccounts ListGroups ListGroupsOf",
	"atoom.embed.v1alpha1.EmbedService":               "Capabilities Embed EmbedPicture",
	"atoom.index.v1alpha2.IndexReadService":           "Search",
	"atoom.index.v1alpha2.IndexService":               "Apply GetCursor",
	"atoom.key.card.v1alpha1.CardService":             "ChangePin ChangePuk CheckManagementKey CheckPuk DeleteKey Describe MakeKey ReadCertificate ReadUnacceptedAttestation SetManagementKey UnblockPin WriteCertificate",
	"atoom.key.pinrelease.v1alpha1.PinReleaseService": "Begin Finish Seal",
	"atoom.key.v1alpha1.KeyStoreService":              "Attest Capabilities Decrypt Ecdh Encrypt Ensure GenerateDataKey GenerateDataKeyPairWithoutPlaintext PublicKey Sign VerifyAttestation",
	"atoom.key.v1alpha1.UnlockService":                "Lock Status Unlock",
	"atoom.largefile.v1alpha1.LargeFileDeleteService": "Delete",
	"atoom.largefile.v1alpha1.LargeFileService":       "Abort Begin Capabilities Commit Create List Part Read Stat",
	"atoom.notify.v1alpha1.NotifyService":             "Capabilities Send",
	"atoom.rerank.v1alpha1.RerankService":             "Capabilities Rerank",
	"atoom.seal.v1alpha1.SealService":                 "Capabilities CheckWrapped Erase Mac MarkCompromised Open PublicKey RevokeWrapped Rewrap Rotate Seal Sign SignWrapped",
	"atoom.search.v1alpha1.SearchReadService":         "Facets Mark Search",
	"atoom.search.v1alpha1.SearchVectorReadService":   "Nearest",
	"atoom.search.v1alpha1.SearchVectorWriteService":  "DropSpace Pending PutVectors",
	"atoom.search.v1alpha1.SearchWriteService":        "Apply Capabilities Erase GetCursor",
	"atoom.source.v1alpha1.SourceService":             "Capabilities Read Watch",
	"atoom.state.v1alpha1.StateService":               "Count Describe Export Get List ListTenants Restore Watch Write",
	"atoom.store.v1alpha1.ItemService":                "Add Capabilities Export Get Query Restore TailLog Transact",
	"atoom.token.v1alpha1.TokenService":               "Capabilities ConfirmPublished KeySet Reconcile Revoke Ring Sign Verify",
	"atoom.transcribe.v1alpha1.TranscribeService":     "Capabilities Transcribe",
	"atoom.transport.v1alpha1.TransportService":       "Ack Capabilities Emit Receive",
}

// atoomProcedures is every procedure of services, such as atoom.store.v1alpha1.ItemService/Get.
func atoomProcedures() map[string]bool {
	out := map[string]bool{}
	for service, methods := range services {
		for _, m := range strings.Fields(methods) {
			out[service+"/"+m] = true
		}
	}
	return out
}

// portClass says how a call of a procedure is counted.
type portClass uint8

const (
	classFast portClass = iota
	classModel
	// classKey: the ports that use keys. No span and no sum of durations.
	classKey
	// classPINRelease: a count by outcome and nothing else.
	classPINRelease
)

// classOf goes by the name as it came, so that a procedure that is not in the list is counted no less carefully than one that is.
func classOf(procedure string) portClass {
	switch {
	case strings.HasPrefix(procedure, "atoom.key.pinrelease."):
		return classPINRelease
	case strings.HasPrefix(procedure, "atoom.key."), strings.HasPrefix(procedure, "atoom.seal."), strings.HasPrefix(procedure, "atoom.token."):
		return classKey
	}
	for _, p := range []string{"atoom.embed.", "atoom.rerank.", "atoom.describe.", "atoom.transcribe.", "atoom.convert."} {
		if strings.HasPrefix(procedure, p) {
			return classModel
		}
	}
	return classFast
}
