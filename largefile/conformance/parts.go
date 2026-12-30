package conformance

import (
	"bytes"
	"crypto/sha256"
	"sync"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// The cases of an upload in pieces. A driver that Capabilities gives none is held to answering the calls unimplemented, and
// every other case of this file is skipped for it.

func init() { cases = append(cases, partCases...) }

// pieces is a file in pieces of the smallest size the driver takes, at least a chunk, with the last one shorter.
type pieces struct {
	path string
	data []byte
	sums largefile.Sums
}

func (p pieces) piece(n int) []byte {
	from := int64(n-1) * p.sums.PieceBytes
	return p.data[from:min(from+p.sums.PieceBytes, int64(len(p.data)))]
}

func (p pieces) list() (out [][]byte) {
	for i := range p.sums.Pieces {
		out = append(out, p.sums.Pieces[i][:])
	}
	return out
}

func (r *run) capabilities() *largefilev1alpha1.CapabilitiesResponse {
	res, err := r.client.Capabilities(r.ctx, connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		r.fatalf("capabilities: %v", err)
	}
	return res.Msg
}

// inPieces is a file of three pieces; shift makes other bytes. It skips the case for a driver with no upload in pieces.
func (r *run) inPieces(name string, shift byte) pieces {
	c := r.capabilities()
	if c.GetMaxPieces() == 0 {
		r.skip("the driver has no upload in pieces")
	}
	piece := max(int64(c.GetMinPieceBytes()), largefile.ChunkBytes) //nolint:gosec // a size
	d := data(int(2*piece) + 12345)
	for i := range d {
		d[i] += shift
	}
	h := largefile.NewHasher(piece)
	_, _ = h.Write(d)
	return pieces{path: r.name(name), data: d, sums: h.Sum()}
}

func (r *run) begin(p pieces, token []byte) *largefilev1alpha1.BeginResponse {
	res, err := r.client.Begin(r.ctx, connect.NewRequest(&largefilev1alpha1.BeginRequest{
		Path: p.path, Size: uint64(p.sums.Size), Sha256: p.sums.SHA256[:], PieceBytes: uint64(p.sums.PieceBytes), Token: token, //nolint:gosec // sizes
	}))
	if err != nil {
		r.fatalf("begin: %v", err)
	}
	if len(res.Msg.GetToken()) == 0 {
		r.fatalf("begin gave no token")
	}
	return res.Msg
}

// part sends bytes as the piece that the header says.
func (r *run) part(path string, token []byte, number int, size int, sum [32]byte, d []byte) error {
	stream := r.client.Part(r.ctx)
	msgs := []*largefilev1alpha1.PartRequest{{Content: &largefilev1alpha1.PartRequest_Header{Header: &largefilev1alpha1.PartHeader{
		Path: path, Token: token, Number: uint32(number), Size: uint64(size), Sha256: sum[:], //nolint:gosec // small
	}}}}
	for len(d) > 0 {
		n := min(len(d), largefile.ChunkBytes)
		msgs = append(msgs, &largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Chunk{Chunk: d[:n]}})
		d = d[n:]
	}
	for _, m := range msgs {
		if stream.Send(m) != nil {
			break
		}
	}
	_, err := stream.CloseAndReceive()
	return err
}

func (r *run) mustPart(p pieces, token []byte, n int) {
	d := p.piece(n)
	if err := r.part(p.path, token, n, len(d), sha256.Sum256(d), d); err != nil {
		r.fatalf("part %d: %v", n, err)
	}
}

func (r *run) commit(path string, token []byte, list [][]byte) (largefilev1alpha1.Checked, error) {
	res, err := r.client.Commit(r.ctx, connect.NewRequest(&largefilev1alpha1.CommitRequest{Path: path, Token: token, Pieces: list}))
	if err != nil {
		return 0, err
	}
	return res.Msg.GetChecked(), nil
}

func (r *run) abort(path string, token []byte) {
	if _, err := r.client.Abort(r.ctx, connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: path, Token: token})); err != nil {
		r.errorf("abort: %v", err)
	}
}

// heldAre requires that the upload of token holds exactly these pieces of p.
func (r *run) heldAre(what string, p pieces, token []byte, numbers ...int) {
	res := r.begin(p, token)
	if !bytes.Equal(res.GetToken(), token) {
		r.errorf("%s: begin started a new upload", what)
		return
	}
	var got []int
	for _, h := range res.GetHeld() {
		n := int(h.GetNumber())
		got = append(got, n)
		if sum := sha256.Sum256(p.piece(n)); !bytes.Equal(h.GetSha256(), sum[:]) {
			r.errorf("%s: piece %d is held with another hash", what, n)
		}
	}
	if len(got) != len(numbers) {
		r.errorf("%s: held %v, want %v", what, got, numbers)
		return
	}
	for i := range got {
		if got[i] != numbers[i] {
			r.errorf("%s: held %v, want %v", what, got, numbers)
			return
		}
	}
}

var partCases = []testCase{
	{"the_bounds_of_a_piece_agree", func(r *run) {
		c := r.capabilities()
		if c.GetMaxPieces() == 0 {
			if c.GetResume() || c.GetMinPieceBytes() != 0 || c.GetMaxPieceBytes() != 0 || c.GetMaxUploadBytes() != 0 {
				r.errorf("bounds without pieces")
			}
			_, err := r.client.Begin(r.ctx, connect.NewRequest(&largefilev1alpha1.BeginRequest{Path: r.name("a"), Size: 1, Sha256: make([]byte, 32), PieceBytes: 1}))
			if connect.CodeOf(err) != connect.CodeUnimplemented {
				r.errorf("begin without pieces: %v", err)
			}
			return
		}
		if !c.GetResume() || c.GetMinPieceBytes() == 0 || c.GetMinPieceBytes() > c.GetMaxPieceBytes() || c.GetMaxPieceBytes() > 5<<30 ||
			c.GetMaxUploadBytes() < c.GetMaxFileBytes() || c.GetMaxPieces() > largefile.MaxPieces {
			r.errorf("the bounds: %v", c)
		}
	}},

	{"a_file_goes_in_in_pieces_and_comes_out", func(r *run) {
		p := r.inPieces("a", 0)
		if _, err := largefile.PutPieces(r.ctx, r.client, p.path, p.sums, bytes.NewReader(p.data), largefile.PiecesOptions{}); err != nil {
			r.fatalf("put in pieces: %v", err)
		}
		r.holds("after the commit", p.path, p.data)
		_, err := largefile.PutPieces(r.ctx, r.client, p.path, p.sums, bytes.NewReader(p.data), largefile.PiecesOptions{})
		r.refused("the same file again", err, connect.CodeAlreadyExists, "taken")
		r.holds("after the second", p.path, p.data)
	}},

	{"an_unfinished_upload_is_not_seen", func(r *run) {
		p := r.inPieces("a", 0)
		token := r.begin(p, nil).GetToken()
		for n := 1; n <= 3; n++ {
			r.mustPart(p, token, n)
		}
		r.nothing("with every piece and no commit", p.path)
		if files := r.list(r.prefix, 0); len(files) != 0 {
			r.errorf("%d files are listed", len(files))
		}
		r.abort(p.path, token)
	}},

	{"a_resumed_upload_holds_what_it_said", func(r *run) {
		p := r.inPieces("a", 0)
		first := r.begin(p, nil)
		if len(first.GetHeld()) != 0 {
			r.errorf("a new upload holds pieces")
		}
		token := first.GetToken()
		r.mustPart(p, token, 1)
		r.mustPart(p, token, 3)
		r.heldAre("after two pieces", p, token, 1, 3)
		other := r.inPieces("a", 1)
		if res := r.begin(other, token); bytes.Equal(res.GetToken(), token) || len(res.GetHeld()) != 0 {
			r.errorf("the token of one file went on for another")
		}
		r.heldAre("after the other file", p, token, 1, 3)
		if _, err := largefile.PutPieces(r.ctx, r.client, p.path, p.sums, bytes.NewReader(p.data), largefile.PiecesOptions{Token: token}); err != nil {
			r.fatalf("go on: %v", err)
		}
		r.holds("after going on", p.path, p.data)
	}},

	{"a_piece_sent_again_is_taken", func(r *run) {
		p := r.inPieces("a", 0)
		token := r.begin(p, nil).GetToken()
		r.mustPart(p, token, 1)
		r.mustPart(p, token, 1)
		r.mustPart(p, token, 2)
		r.mustPart(p, token, 2)
		r.mustPart(p, token, 3)
		r.heldAre("after each piece", p, token, 1, 2, 3)
		if _, err := r.commit(p.path, token, p.list()); err != nil {
			r.fatalf("commit: %v", err)
		}
		r.holds("after the commit", p.path, p.data)
	}},

	{"a_piece_that_is_wrong_is_not_held", func(r *run) {
		p := r.inPieces("a", 0)
		token := r.begin(p, nil).GetToken()
		d := p.piece(1)
		sum := sha256.Sum256(d)
		other := bytes.Clone(d)
		other[len(other)/2]++
		r.refused("other bytes", r.part(p.path, token, 1, len(d), sum, other), connect.CodeInvalidArgument, "digest")
		r.refused("short", r.part(p.path, token, 1, len(d), sum, d[:len(d)-1]), connect.CodeInvalidArgument, "digest")
		r.refused("long", r.part(p.path, token, 1, len(d), sum, append(bytes.Clone(d), 0)), connect.CodeInvalidArgument, "digest")
		r.refused("the wrong size for its place", r.part(p.path, token, 3, len(d), sum, d), connect.CodeInvalidArgument, "digest")
		r.heldAre("after four wrong pieces", p, token)
		r.abort(p.path, token)
	}},

	{"a_commit_with_another_list_is_refused", func(r *run) {
		p := r.inPieces("a", 0)
		token := r.begin(p, nil).GetToken()
		r.mustPart(p, token, 1)
		r.mustPart(p, token, 2)
		_, err := r.commit(p.path, token, p.list())
		r.refused("a piece is missing", err, connect.CodeInvalidArgument, "digest")
		r.mustPart(p, token, 3)
		list := p.list()
		for what, l := range map[string][][]byte{
			"one too few": list[:2], "one too many": append(p.list(), list[0]), "another order": {list[1], list[0], list[2]},
		} {
			_, err := r.commit(p.path, token, l)
			r.refused(what, err, connect.CodeInvalidArgument, "digest")
		}
		r.nothing("after the refused commits", p.path)
		if _, err := r.commit(p.path, token, list); err != nil {
			r.fatalf("commit: %v", err)
		}
		r.holds("after the commit", p.path, p.data)
	}},

	{"a_token_that_names_no_upload_is_absent", func(r *run) {
		p := r.inPieces("a", 0)
		d := p.piece(1)
		for _, token := range [][]byte{[]byte("x"), []byte("../../etc"), bytes.Repeat([]byte("0"), 32), bytes.Repeat([]byte{1}, 60)} {
			r.refused("part", r.part(p.path, token, 1, len(d), sha256.Sum256(d), d), connect.CodeNotFound, "absent")
			_, err := r.commit(p.path, token, p.list())
			r.refused("commit", err, connect.CodeNotFound, "absent")
			r.abort(p.path, token)
			if res := r.begin(p, token); bytes.Equal(res.GetToken(), token) || len(res.GetHeld()) != 0 {
				r.errorf("begin went on with a token that it did not make")
			} else {
				r.abort(p.path, res.GetToken())
			}
		}
		r.nothing("after all", p.path)
	}},

	{"a_token_of_one_path_names_no_upload_of_another", func(r *run) {
		p := r.inPieces("a", 0)
		other := p
		other.path = r.name("b")
		token := r.begin(p, nil).GetToken()
		r.mustPart(p, token, 1)
		d := p.piece(2)
		r.refused("a part under another path", r.part(other.path, token, 2, len(d), sha256.Sum256(d), d), connect.CodeNotFound, "absent")
		r.mustPart(p, token, 2)
		r.mustPart(p, token, 3)
		_, err := r.commit(other.path, token, p.list())
		r.refused("a commit under another path", err, connect.CodeNotFound, "absent")
		r.nothing("after the commit under another path", other.path)
		r.abort(other.path, token)
		if res := r.begin(other, token); bytes.Equal(res.GetToken(), token) || len(res.GetHeld()) != 0 {
			r.errorf("the upload of one path went on for another")
		} else {
			r.abort(other.path, res.GetToken())
		}
		r.heldAre("after the calls under another path", p, token, 1, 2, 3)
		if _, err := r.commit(p.path, token, p.list()); err != nil {
			r.fatalf("commit: %v", err)
		}
		r.holds("after the commit", p.path, p.data)
	}},

	{"an_abort_ends_an_upload_and_removes_no_file", func(r *run) {
		p := r.inPieces("a", 0)
		token := r.begin(p, nil).GetToken()
		r.mustPart(p, token, 1)
		r.abort(p.path, token)
		r.abort(p.path, token)
		d := p.piece(2)
		r.refused("part after the abort", r.part(p.path, token, 2, len(d), sha256.Sum256(d), d), connect.CodeNotFound, "absent")
		token = r.begin(p, token).GetToken()
		for n := 1; n <= 3; n++ {
			r.mustPart(p, token, n)
		}
		if _, err := r.commit(p.path, token, p.list()); err != nil {
			r.fatalf("commit: %v", err)
		}
		r.abort(p.path, token)
		r.holds("after an abort of a committed upload", p.path, p.data)
	}},

	{"of_many_commits_of_one_name_exactly_one_wins", func(r *run) {
		const uploads = 4
		var all []pieces
		var tokens [][]byte
		for i := range uploads {
			p := r.inPieces("a", byte(i))
			token := r.begin(p, nil).GetToken()
			for n := 1; n <= 3; n++ {
				r.mustPart(p, token, n)
			}
			all, tokens = append(all, p), append(tokens, token)
		}
		single := data(1000)
		errs := make([]error, uploads+1)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range uploads {
			wg.Go(func() {
				<-start
				_, errs[i] = r.commit(all[i].path, tokens[i], all[i].list())
			})
		}
		wg.Go(func() {
			<-start
			errs[uploads] = r.put(all[0].path, single)
		})
		close(start)
		wg.Wait()
		winner := -1
		for i, err := range errs {
			switch {
			case err == nil && winner >= 0:
				r.fatalf("two writers of one name won")
			case err == nil:
				winner = i
			case largefile.Refused(err, "absent") && i < uploads:
				// A store may end an upload whose completion ran beside another write, as S3 does. Asked again, it is taken.
				p := all[i]
				_, err := r.client.Begin(r.ctx, connect.NewRequest(&largefilev1alpha1.BeginRequest{
					Path: p.path, Size: uint64(p.sums.Size), Sha256: p.sums.SHA256[:], PieceBytes: uint64(p.sums.PieceBytes), Token: tokens[i],
				}))
				r.refused("a loser that was absent, asked again", err, connect.CodeAlreadyExists, "taken")
			case !largefile.Refused(err, "taken"):
				r.errorf("a writer that lost: %v", err)
			}
		}
		switch {
		case winner < 0:
			r.fatalf("no writer won")
		case winner == uploads:
			r.holds("after the race", all[0].path, single)
		default:
			r.holds("after the race", all[0].path, all[winner].data)
		}
		for i := range uploads {
			r.abort(all[i].path, tokens[i])
		}
	}},

	{"an_upload_request_that_is_wrong_is_refused", func(r *run) {
		p := r.inPieces("a", 0)
		c := r.capabilities()
		begin := func(change func(*largefilev1alpha1.BeginRequest)) error {
			m := &largefilev1alpha1.BeginRequest{Path: p.path, Size: uint64(p.sums.Size), Sha256: p.sums.SHA256[:], PieceBytes: uint64(p.sums.PieceBytes)}
			change(m)
			_, err := r.client.Begin(r.ctx, connect.NewRequest(m))
			return err
		}
		r.refused("a path", begin(func(m *largefilev1alpha1.BeginRequest) { m.Path = "a/.b" }), connect.CodeInvalidArgument, "path")
		r.refused("a short hash", begin(func(m *largefilev1alpha1.BeginRequest) { m.Sha256 = m.Sha256[1:] }), connect.CodeInvalidArgument, "schema")
		r.refused("no size", begin(func(m *largefilev1alpha1.BeginRequest) { m.Size = 0 }), connect.CodeInvalidArgument, "bound")
		r.refused("too large", begin(func(m *largefilev1alpha1.BeginRequest) { m.Size = c.GetMaxUploadBytes() + 1 }), connect.CodeInvalidArgument, "bound")
		r.refused("pieces too small", begin(func(m *largefilev1alpha1.BeginRequest) { m.PieceBytes = c.GetMinPieceBytes() - 1 }), connect.CodeInvalidArgument, "bound")
		r.refused("pieces too large", begin(func(m *largefilev1alpha1.BeginRequest) { m.PieceBytes = c.GetMaxPieceBytes() + 1 }), connect.CodeInvalidArgument, "bound")
		token := r.begin(p, nil).GetToken()
		d := p.piece(1)
		r.refused("number 0", r.part(p.path, token, 0, len(d), sha256.Sum256(d), d), connect.CodeInvalidArgument, "bound")
		r.refused("a path", r.part("a/.b", token, 1, len(d), sha256.Sum256(d), d), connect.CodeInvalidArgument, "path")
		stream := r.client.Part(r.ctx)
		_ = stream.Send(&largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Chunk{Chunk: d[:1]}})
		_, err := stream.CloseAndReceive()
		r.refused("a chunk first", err, connect.CodeInvalidArgument, "schema")
		_, err = r.commit(p.path, token, [][]byte{{1}})
		r.refused("a short hash in the list", err, connect.CodeInvalidArgument, "schema")
		r.abort(p.path, token)
	}},
}
