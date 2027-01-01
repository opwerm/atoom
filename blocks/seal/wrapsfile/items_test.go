package wrapsfile_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/internal/label"
	"atoom.id/common/refusal"
	"atoom.id/socket"
	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

const (
	snapshot = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT
	interval = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_INTERVAL
	none     = storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_UNSPECIFIED
)

// items is a stand-in of the store port: items in a map, in key order and in pages, with an export of the guarantee it is given. A block
// may require no driver, so the tests over store/memory are in tools/interop.
type items struct {
	storev1alpha1connect.UnimplementedItemServiceHandler
	mu    sync.Mutex
	all   map[string]*storev1alpha1.DriverItem
	gives storev1alpha1.ExportGuarantee // none: it serves no export
	page  int                           // the most items of a page of a Query; 0 is what is asked for
	// beforeQuery runs before a Query is answered, with its prefix and page token.
	beforeQuery func(prefix, token string)
	failQuery   string // a Query whose prefix ends in it fails
	calls       []string
}

func newItems(gives storev1alpha1.ExportGuarantee) *items {
	return &items{all: map[string]*storev1alpha1.DriverItem{}, gives: gives}
}

func (s *items) client(t *testing.T) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	return client(t, s)
}

func client(t *testing.T, h storev1alpha1connect.ItemServiceHandler) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	path, handler := storev1alpha1connect.NewItemServiceHandler(h)
	hc, stop := socket.InProcess(path, handler)
	t.Cleanup(stop)
	return storev1alpha1connect.NewItemServiceClient(hc, "http://store")
}

// put writes an item, at the version after the one it had.
func (s *items) put(key string, value []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	version := uint64(1)
	if old, ok := s.all[key]; ok {
		version = old.GetVersion() + 1
	}
	s.all[key] = &storev1alpha1.DriverItem{Key: []byte(key), Version: version, Value: value}
}

func (s *items) delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.all, key)
}

// under returns the items under a prefix after a key, in key order. The caller holds the lock.
func (s *items) under(prefix, after string) []*storev1alpha1.DriverItem {
	var keys []string
	for k := range s.all {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := make([]*storev1alpha1.DriverItem, len(keys))
	for i, k := range keys {
		out[i] = s.all[k]
	}
	return out
}

func (s *items) Get(_ context.Context, req *connect.Request[storev1alpha1.ItemGetRequest]) (*connect.Response[storev1alpha1.ItemGetResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.all[string(req.Msg.GetKey())]
	if !ok {
		return nil, refusal.New(connect.CodeNotFound, "absent", "key")
	}
	return connect.NewResponse(&storev1alpha1.ItemGetResponse{Item: it}), nil
}

func (s *items) Query(_ context.Context, req *connect.Request[storev1alpha1.QueryRequest]) (*connect.Response[storev1alpha1.QueryResponse], error) {
	prefix, token := string(req.Msg.GetPrefix()), string(req.Msg.GetPageToken())
	if s.beforeQuery != nil {
		s.beforeQuery(prefix, token)
	}
	if s.failQuery != "" && strings.HasSuffix(prefix, s.failQuery) {
		return nil, refusal.New(connect.CodeUnavailable, "engine", "")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "query "+prefix)
	size := int(req.Msg.GetPageSize())
	if s.page != 0 {
		size = min(size, s.page)
	}
	res := &storev1alpha1.QueryResponse{}
	for _, it := range s.under(prefix, token) {
		if len(res.Items) == size {
			res.NextPageToken = res.Items[size-1].GetKey()
			break
		}
		res.Items = append(res.Items, it)
	}
	return connect.NewResponse(res), nil
}

func (s *items) Export(_ context.Context, req *connect.Request[storev1alpha1.ExportRequest], stream *connect.ServerStream[storev1alpha1.ExportResponse]) error {
	if s.gives == none {
		return refusal.New(connect.CodeUnimplemented, "export", "")
	}
	prefixes, err := export.CheckRequest(req.Msg, s.gives)
	if err != nil {
		return err
	}
	s.mu.Lock()
	var all []*storev1alpha1.StoredItem
	for _, p := range prefixes {
		for _, it := range s.under(string(p), "") {
			all = append(all, &storev1alpha1.StoredItem{Item: it})
		}
	}
	s.calls = append(s.calls, "export")
	s.mu.Unlock()
	w := export.NewWriter(stream.Send)
	if err := w.Start(s.gives, nil); err != nil {
		return err
	}
	for _, it := range all {
		if err := w.Add(it); err != nil {
			return err
		}
	}
	return w.EndAt(nil)
}

func wrapKey(scope, purpose string, generation int, recipient *ecdh.PublicKey) string {
	return "seal/wrap2/" + scope + "/" + purpose + "/" + itoa(generation) + "/" + label.Recipient(recipient)
}

func marshal(m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

// wrapValue is the item of wrapLine.
func wrapValue(purpose string, generation int, recipient, maker *ecdh.PublicKey) []byte {
	return marshal(&sealv1alpha1.DataKeyWrap{
		Purpose: purpose, Generation: uint32(generation), Recipient: label.Recipient(recipient), Maker: label.Recipient(maker), //nolint:gosec // the small numbers of a test
		EphemeralPublic: fixedKey(4).Bytes(), WrappedKey: bytes.Repeat([]byte{byte(generation)}, 40), //nolint:gosec // the same
	})
}

// key writes the wraps of a data key for the main and the recovery key, as the block does.
func (s *items) key(scope, purpose string, generation int) {
	for _, r := range []*ecdh.PublicKey{mainKey, recoveryKey} {
		s.put(wrapKey(scope, purpose, generation, r), wrapValue(purpose, generation, r, mainKey))
	}
}

func (s *items) mark(scope, purpose string, generation int) {
	s.put("seal/mark2/"+scope+"/"+purpose+"/"+itoa(generation), marshal(&sealv1alpha1.GenerationMark{Compromised: true}))
}

// filled is a store with what the file of example holds.
func filled(gives storev1alpha1.ExportGuarantee) *items {
	s := newItems(gives)
	s.key("-", "data", 1)
	s.key("t-17", "data", 1)
	s.key("t-17", "data", 2)
	s.mark("t-17", "data", 1)
	return s
}
