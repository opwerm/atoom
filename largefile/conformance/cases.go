package conformance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// big is the size of a file that is several messages: over the read limit of a server, and not a whole number of chunks.
const big = 3*largefile.ReadMaxBytes + 12345

// data is size bytes that differ from place to place, so that a wrong range or a swapped chunk is seen.
func data(size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i ^ i>>8 ^ i>>16) //nolint:gosec // any byte of it
	}
	return b
}

func fileOf(path string, d []byte) largefile.File {
	return largefile.File{Path: path, Size: int64(len(d)), SHA256: sha256.Sum256(d)}
}

func (r *run) name(n string) string { return r.prefix + n }

func (r *run) put(path string, d []byte) error {
	return largefile.Put(r.ctx, r.client, fileOf(path, d), bytes.NewReader(d))
}

func (r *run) mustPut(path string, d []byte) {
	if err := r.put(path, d); err != nil {
		r.fatalf("put %d bytes: %v", len(d), err)
	}
}

func (r *run) get(path string, offset, length int64) ([]byte, int64, error) {
	rd, size, err := largefile.Open(r.ctx, r.client, path, offset, length)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rd.Close() }()
	d, err := io.ReadAll(rd)
	return d, size, err
}

// holds says what is wrong when the file at path is not d.
func (r *run) holds(what, path string, d []byte) {
	got, size, err := r.get(path, 0, 0)
	switch {
	case err != nil:
		r.errorf("%s: read: %v", what, err)
	case size != int64(len(d)) || !bytes.Equal(got, d):
		r.errorf("%s: the file has %d bytes of size %d and other bytes than the %d that were put", what, len(got), size, len(d))
	}
}

// nothing says what is wrong when there is something at path.
func (r *run) nothing(what, path string) {
	_, err := r.client.Stat(r.ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: path}))
	r.refused(what+": stat", err, connect.CodeNotFound, "absent")
	_, _, err = r.get(path, 0, 0)
	r.refused(what+": read", err, connect.CodeNotFound, "absent")
	// The path is also the prefix of longer names, which may be there.
	for _, f := range r.list(path, 0) {
		if f.GetPath() == path {
			r.errorf("%s: the file is listed", what)
		}
	}
}

// list is every file under a prefix, over pages of size.
func (r *run) list(prefix string, size uint32) (files []*largefilev1alpha1.Entry) {
	token := ""
	for range 1000 {
		res, err := r.client.List(r.ctx, connect.NewRequest(&largefilev1alpha1.ListRequest{Prefix: prefix, PageToken: token, PageSize: size}))
		if err != nil {
			r.fatalf("list: %v", err)
		}
		if size > 0 && len(res.Msg.GetFiles()) > int(size) {
			r.errorf("a page of %d files for a page size of %d", len(res.Msg.GetFiles()), size)
		}
		files = append(files, res.Msg.GetFiles()...)
		if token = res.Msg.GetNextPageToken(); token == "" {
			return files
		}
	}
	r.fatalf("the listing does not end")
	return nil
}

// send gives a Create these messages and returns its answer.
func (r *run) send(ctx context.Context, msgs ...*largefilev1alpha1.CreateRequest) error {
	stream := r.client.Create(ctx)
	for _, m := range msgs {
		if stream.Send(m) != nil {
			break
		}
	}
	_, err := stream.CloseAndReceive()
	return err
}

func header(f largefile.File) *largefilev1alpha1.CreateRequest {
	return &largefilev1alpha1.CreateRequest{Content: &largefilev1alpha1.CreateRequest_Header{Header: &largefilev1alpha1.Header{
		Path: f.Path, Size: uint64(f.Size), Sha256: f.SHA256[:], //nolint:gosec // a size
	}}}
}

func chunk(d []byte) *largefilev1alpha1.CreateRequest {
	return &largefilev1alpha1.CreateRequest{Content: &largefilev1alpha1.CreateRequest_Chunk{Chunk: d}}
}

var cases = []testCase{
	{"capabilities_name_the_largest_file", func(r *run) {
		if r.max < big {
			r.errorf("the largest file is %d bytes; a driver of large files takes more", r.max)
		}
	}},

	{"a_file_larger_than_a_message_goes_in_and_comes_out", func(r *run) {
		d, path := data(big), r.name("a")
		r.mustPut(path, d)
		r.holds("after the put", path, d)
		st, err := r.client.Stat(r.ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: path}))
		if err != nil {
			r.fatalf("stat: %v", err)
		}
		if st.Msg.GetSize() != uint64(len(d)) || st.Msg.GetTimeMs() <= 0 {
			r.errorf("stat: size %d, time %d", st.Msg.GetSize(), st.Msg.GetTimeMs())
		}
		if sum := sha256.Sum256(d); len(st.Msg.GetSha256()) != 0 && !bytes.Equal(st.Msg.GetSha256(), sum[:]) {
			r.errorf("stat says a hash that is not the file's")
		}
	}},

	{"an_empty_file_is_a_file", func(r *run) {
		path := r.name("empty")
		r.mustPut(path, nil)
		r.holds("an empty file", path, []byte{})
		if files := r.list(path, 0); len(files) != 1 || files[0].GetSize() != 0 {
			r.errorf("listed: %v", len(files))
		}
	}},

	{"a_name_is_never_replaced", func(r *run) {
		path, d := r.name("a"), data(100)
		r.mustPut(path, d)
		r.refused("the same bytes again", r.put(path, d), connect.CodeAlreadyExists, "taken")
		r.refused("other bytes", r.put(path, data(2*largefile.ChunkBytes)), connect.CodeAlreadyExists, "taken")
		r.refused("an empty file over it", r.put(path, nil), connect.CodeAlreadyExists, "taken")
		r.holds("after three puts", path, d)
	}},

	{"of_many_writers_of_one_name_exactly_one_wins", func(r *run) {
		const writers = 8
		for _, n := range []string{"a", "b", "c"} {
			path := r.name(n)
			files := make([][]byte, writers)
			errs := make([]error, writers)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range writers {
				files[i] = bytes.Repeat([]byte{byte('a' + i)}, largefile.ChunkBytes+i)
				wg.Go(func() {
					<-start
					errs[i] = r.put(path, files[i])
				})
			}
			close(start)
			wg.Wait()
			winner := -1
			for i, err := range errs {
				switch {
				case err == nil && winner >= 0:
					r.fatalf("two writers of one name won")
				case err == nil:
					winner = i
				case !largefile.Refused(err, "taken"):
					r.errorf("a writer that lost: %v", err)
				}
			}
			if winner < 0 {
				r.fatalf("no writer won")
			}
			r.holds("after the race", path, files[winner])
		}
	}},

	{"a_body_that_is_short_long_or_another_leaves_nothing", func(r *run) {
		d := data(2*largefile.ChunkBytes + 7)
		other := slices.Clone(d)
		other[len(other)-1] ^= 1
		for name, sent := range map[string][]byte{"short": d[:len(d)-1], "shorter": d[:10], "long": append(slices.Clone(d), 0), "other": other, "none": nil} {
			path := r.name(name)
			r.refused(name, largefile.Put(r.ctx, r.client, fileOf(path, d), bytes.NewReader(sent)), connect.CodeInvalidArgument, "digest")
			r.nothing(name, path)
			// The name is still free.
			r.mustPut(path, d)
			r.holds(name+", put again", path, d)
		}
		path := r.name("empty")
		r.refused("a byte for an empty file", largefile.Put(r.ctx, r.client, fileOf(path, nil), strings.NewReader("x")), connect.CodeInvalidArgument, "digest")
		r.nothing("a byte for an empty file", path)
	}},

	{"a_stream_that_breaks_leaves_nothing", func(r *run) {
		d := data(big)
		broke := errors.New("the source broke")
		for name, at := range map[string]int{"at once": 0, "in the middle": big / 2, "before the last byte": big - 1, "after the last byte": big} {
			path := r.name(strings.ReplaceAll(name, " ", "-"))
			err := largefile.Put(r.ctx, r.client, fileOf(path, d), io.MultiReader(bytes.NewReader(d[:at]), &broken{broke}))
			if !errors.Is(err, broke) {
				r.errorf("%s: %v", name, err)
			}
			r.nothing(name, path)
		}
		// The caller's context ends in the middle.
		path := r.name("cancelled")
		ctx, cancel := context.WithCancel(r.ctx)
		defer cancel()
		stream := r.client.Create(ctx)
		if err := errors.Join(stream.Send(header(fileOf(path, d))), stream.Send(chunk(d[:largefile.ChunkBytes]))); err != nil {
			r.fatalf("send: %v", err)
		}
		cancel()
		if _, err := stream.CloseAndReceive(); err == nil {
			r.errorf("a cancelled upload was answered")
		}
		r.nothing("cancelled", path)
	}},

	{"a_stream_out_of_order_is_refused", func(r *run) {
		path, d := r.name("a"), []byte("abc")
		f := fileOf(path, d)
		short := header(f)
		short.GetHeader().Sha256 = short.GetHeader().GetSha256()[:31]
		for name, msgs := range map[string][]*largefilev1alpha1.CreateRequest{
			"nothing":        nil,
			"an empty one":   {{}},
			"a chunk first":  {chunk(d), header(f)},
			"two headers":    {header(f), chunk(d[:1]), header(f), chunk(d[1:])},
			"a header after": {header(f), chunk(d), header(f)},
			"a short hash":   {short, chunk(d)},
		} {
			r.refused(name, r.send(r.ctx, msgs...), connect.CodeInvalidArgument, "schema")
			r.nothing(name, path)
		}
	}},

	{"a_file_over_the_largest_is_refused_before_its_bytes", func(r *run) {
		path := r.name("a")
		h := header(largefile.File{Path: path})
		h.GetHeader().Size = r.max + 1
		r.refused("one byte over", r.send(r.ctx, h), connect.CodeInvalidArgument, "bound")
		r.nothing("one byte over", path)
	}},

	{"a_range_is_read", func(r *run) {
		d, path := data(big), r.name("a")
		r.mustPut(path, d)
		size := int64(len(d))
		const c = largefile.ChunkBytes
		for name, g := range map[string]struct{ offset, length, from, to int64 }{
			"the first byte":         {0, 1, 0, 1},
			"the start":              {0, 100, 0, 100},
			"across chunks":          {c - 3, 2 * c, c - 3, 3*c - 3},
			"to the end":             {size - 10, 0, size - 10, size},
			"past the end":           {size - 10, 1000, size - 10, size},
			"at the end":             {size, 0, size, size},
			"at the end with length": {size, 5, size, size},
			"all with a long length": {0, 1 << 62, 0, size},
		} {
			got, said, err := r.get(path, g.offset, g.length)
			switch {
			case err != nil:
				r.errorf("%s: %v", name, err)
			case said != size || !bytes.Equal(got, d[g.from:g.to]):
				r.errorf("%s: %d bytes of size %d; want those from %d to %d of %d", name, len(got), said, g.from, g.to, size)
			}
		}
		_, _, err := r.get(path, size+1, 0)
		r.refused("an offset past the end", err, connect.CodeOutOfRange, "bound")
	}},

	{"a_file_that_is_not_there_is_absent", func(r *run) {
		r.mustPut(r.name("dir/a"), []byte("x"))
		for _, path := range []string{r.name("none"), r.name("dir"), r.name("dir/a/below"), r.name("none/a")} {
			_, err := r.client.Stat(r.ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: path}))
			r.refused("stat", err, connect.CodeNotFound, "absent")
			_, _, err = r.get(path, 0, 0)
			r.refused("read", err, connect.CodeNotFound, "absent")
		}
	}},

	{"a_path_that_is_not_one_is_refused", func(r *run) {
		for _, p := range []string{"", "/a", "a/", "a//b", "../a", "a/../../b", ".a", "a/.tmp-1", "a\x00b", strings.Repeat("x", 256),
			strings.Repeat("a/", 32) + "a", strings.Repeat("abcdefg/", 130)} {
			r.refused("create", r.put(p, []byte("x")), connect.CodeInvalidArgument, "path")
			_, _, err := r.get(p, 0, 0)
			r.refused("read", err, connect.CodeInvalidArgument, "path")
			_, err = r.client.Stat(r.ctx, connect.NewRequest(&largefilev1alpha1.StatRequest{Path: p}))
			r.refused("stat", err, connect.CodeInvalidArgument, "path")
		}
		for _, p := range []string{"/a", "a//", "../", "a/.", strings.Repeat("a/", 32)} {
			_, err := r.client.List(r.ctx, connect.NewRequest(&largefilev1alpha1.ListRequest{Prefix: p}))
			r.refused("list", err, connect.CodeInvalidArgument, "path")
		}
	}},

	{"a_listing_is_in_byte_order_over_pages_with_sizes", func(r *run) {
		// "a-b" is before "a/b", and "a0" after it.
		names := []string{"a-b", "a/b", "a/c/d", "a/e", "a0", "b/a", "b/b", "c"}
		for i, n := range slices.Backward(names) {
			r.mustPut(r.name(n), data(i))
		}
		for _, size := range []uint32{0, 1, 3, 8} {
			files := r.list(r.prefix, size)
			got := make([]string, len(files))
			for i, f := range files {
				got[i] = strings.TrimPrefix(f.GetPath(), r.prefix)
				if f.GetSize() != uint64(i) || f.GetTimeMs() <= 0 {
					r.errorf("%s: size %d, time %d", got[i], f.GetSize(), f.GetTimeMs())
				}
			}
			if !slices.Equal(got, names) {
				r.errorf("pages of %d: %v; want %v", size, got, names)
			}
		}
		for prefix, want := range map[string]string{"a": "a-b a/b a/c/d a/e a0", "a/": "a/b a/c/d a/e", "a/c": "a/c/d", "b/b": "b/b", "d": ""} {
			var got []string
			for _, f := range r.list(r.name(prefix), 2) {
				got = append(got, strings.TrimPrefix(f.GetPath(), r.prefix))
			}
			if strings.Join(got, " ") != want {
				r.errorf("the prefix %q: %v; want %q", prefix, got, want)
			}
		}
	}},

	{"a_refusal_holds_no_value", func(r *run) {
		const secret = "value-that-must-not-come-back"
		path := r.name(secret)
		r.mustPut(path, []byte("x"))
		sum := fileOf(path+"2", []byte(secret))
		_, _, absent := r.get(r.name(secret+"-none"), 0, 0)
		_, _, past := r.get(path, 1000, 0)
		for i, err := range []error{
			r.put(path, []byte("x")),
			largefile.Put(r.ctx, r.client, sum, strings.NewReader(secret+" other")),
			r.put("../"+secret, []byte("x")),
			absent, past,
		} {
			if err == nil {
				r.errorf("call %d was not refused", i)
				continue
			}
			r.holdsNoValue(i, err, secret)
		}
	}},
}

func init() { cases = append(cases, deleteCases...) }

// The cases of deleting (record 0093, section 8).

func (r *run) delete(path string) error {
	_, err := r.o.Delete.Delete(r.ctx, connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: path}))
	return err
}

// deleting ends the case when the driver was not asked for the delete service.
func (r *run) deleting() {
	switch {
	case r.o.Delete == nil:
		r.skip("no client of the delete service")
	case !r.o.Deletes:
		r.skip("the driver was not asked for the delete service")
	}
}

var deleteCases = []testCase{
	{"without_the_delete_service_every_delete_is_refused", func(r *run) {
		switch {
		case r.o.Delete == nil:
			r.skip("no client of the delete service")
		case r.o.Deletes:
			r.skip("the driver was asked for the delete service")
		}
		path, d := r.name("a"), []byte("x")
		r.mustPut(path, d)
		for name, p := range map[string]string{"a file": path, "no file": r.name("none")} {
			if err := r.delete(p); connect.CodeOf(err) != connect.CodeUnimplemented {
				r.errorf("%s: %v; want %v", name, err, connect.CodeUnimplemented)
			}
		}
		r.holds("after the deletes", path, d)
	}},

	{"a_delete_removes_the_file_and_no_other", func(r *run) {
		r.deleting()
		kept := []string{"a-b", "a.b", "a0", "b/a"}
		for i, n := range kept {
			r.mustPut(r.name(n), data(i+1))
		}
		path := r.name("a")
		r.mustPut(path, data(100))
		if err := r.delete(path); err != nil {
			r.fatalf("delete: %v", err)
		}
		r.nothing("after the delete", path)
		// Absent is success: the same again, a name that never was, a name that others are below, and a name below a file.
		for _, n := range []string{"a", "none", "none/a", "b", "a-b/below"} {
			if err := r.delete(r.name(n)); err != nil {
				r.errorf("delete of %q, which holds no file: %v", n, err)
			}
		}
		var listed []string
		for _, f := range r.list(r.prefix, 0) {
			listed = append(listed, strings.TrimPrefix(f.GetPath(), r.prefix))
		}
		if !slices.Equal(listed, kept) {
			r.errorf("listed %v; want %v", listed, kept)
		}
		for i, n := range kept {
			r.holds(n, r.name(n), data(i+1))
		}
		// The name is free again.
		d := data(200)
		r.mustPut(path, d)
		r.holds("put again", path, d)
	}},

	{"a_delete_of_a_path_that_is_not_one_is_refused", func(r *run) {
		r.deleting()
		for _, p := range []string{"", "/a", "a/", "a//b", "../a", "a/../../b", ".a", "a/.tmp-1", "a\x00b", strings.Repeat("x", 256),
			strings.Repeat("a/", 32) + "a", strings.Repeat("abcdefg/", 130)} {
			r.refused("delete", r.delete(p), connect.CodeInvalidArgument, "path")
		}
	}},

	{"deletes_of_one_file_at_once_all_succeed", func(r *run) {
		r.deleting()
		for _, n := range []string{"a", "b", "c"} {
			path := r.name(n)
			r.mustPut(path, data(100))
			errs := make([]error, 8)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range errs {
				wg.Go(func() {
					<-start
					errs[i] = r.delete(path)
				})
			}
			close(start)
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				r.errorf("delete: %v", err)
			}
			r.nothing("after the deletes", path)
		}
	}},

	{"a_refused_delete_holds_no_value", func(r *run) {
		r.deleting()
		const secret = "value-that-must-not-come-back"
		err := r.delete("../" + secret)
		r.refused("delete", err, connect.CodeInvalidArgument, "path")
		r.holdsNoValue(0, err, secret)
	}},

	{"a_locked_file_is_locked_and_stays", func(r *run) {
		r.deleting()
		if r.o.Lock == nil {
			r.skip("the driver cannot show locked")
		}
		const secret = "value-that-must-not-come-back"
		path, d := r.name(secret), []byte(secret)
		r.mustPut(path, d)
		if err := r.o.Lock(r.ctx, path); err != nil {
			r.fatalf("lock: %v", err)
		}
		for range 2 {
			err := r.delete(path)
			r.refused("delete", err, connect.CodeFailedPrecondition, "locked")
			r.holdsNoValue(0, err, secret)
		}
		r.holds("after the refused deletes", path, d)
	}},
}

// holdsNoValue says what is wrong when the refusal of call i repeats secret, or a name of the case.
func (r *run) holdsNoValue(i int, err error, secret string) {
	if err == nil {
		return
	}
	text := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		for _, d := range ce.Details() {
			text += fmt.Sprintf(" %q", d.Bytes())
		}
	}
	if strings.Contains(text, secret) || strings.Contains(text, r.prefix) {
		r.errorf("call %d echoes a value", i)
	}
}

type broken struct{ err error }

func (b *broken) Read([]byte) (int, error) { return 0, b.err }
