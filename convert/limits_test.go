package convert_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// hasty answers after the source and reads no further.
type hasty struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
}

func (hasty) Convert(_ context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	s.Receive()
	return connect.NewResponse(&convertv1alpha1.ConvertResponse{}), nil
}

// An answer that came before the whole file was sent is no answer: the reader was not read to its end, so a host that judges there
// (a digest) has not judged.
func TestSendTakesNoEarlySuccess(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(convertv1alpha1connect.NewConvertServiceHandler(hasty{}, codec.HandlerOptions()...))
	s := httptest.NewServer(mux)
	defer s.Close()
	c := convertv1alpha1connect.NewConvertServiceClient(s.Client(), s.URL)
	const size = 32 << 20
	res, err := convert.Send(t.Context(), c, source(size), strings.NewReader(strings.Repeat("x", size)))
	if res != nil || err == nil {
		t.Fatalf("Send = %v, %v; want no answer", res, err)
	}
	if class, _ := convert.Classify(err); class != convert.Unexplained {
		t.Errorf("classified %d", class)
	}
}

// Only a refusal that the job made with Refuse and returned as it is speaks of the file. Every other error is the driver's: a
// refusal of another service that the job ran into blames nobody's file.
func TestOnlyAJobsOwnRefusalIsKept(t *testing.T) {
	e, c := serve(t, 8)
	other := refusal.New(connect.CodeFailedPrecondition, "broken", "content of the file: SECRET")
	for name, tc := range map[string]struct {
		returned error
		reason   string
	}{
		"its own":                     {convert.Refuse(convert.ReasonBroken), convert.ReasonBroken},
		"its own, a limit seen late":  {convert.Refuse(convert.ReasonBound), convert.ReasonBound},
		"its own, wrapped":            {fmt.Errorf("staging: %w", convert.Refuse(convert.ReasonBroken)), convert.ReasonEngine},
		"busy is not a job's":         {convert.Refuse(convert.ReasonBusy), convert.ReasonEngine},
		"schema is not a job's":       {convert.Refuse(convert.ReasonSchema), convert.ReasonEngine},
		"another service":             {other, convert.ReasonEngine},
		"another service, wrapped":    {fmt.Errorf("staging store: %w", other), convert.ReasonEngine},
		"a reason made with refusal.": {refusal.New(connect.CodeFailedPrecondition, "encrypted", ""), convert.ReasonEngine},
	} {
		e.fail = tc.returned
		_, err := convert.Send(t.Context(), c, source(2), strings.NewReader("ok"))
		_, reason := convert.Classify(err)
		field, _ := refusal.FieldPath(err)
		if reason != tc.reason || field != "" || strings.Contains(fmt.Sprint(err), "SECRET") {
			t.Errorf("%s: reason %q field %q (%v), want %q and no field", name, reason, field, err, tc.reason)
		}
	}
}

// The worst shapes of an answer: pieces of one byte with everything a piece can carry, and one piece of characters that JSON writes
// twice. Under text_bytes the pieces stay within twice text_bytes, binary and JSON, and the whole answer within the client's limit.
func TestAnAnswerStaysWithinTwiceTextBytes(t *testing.T) {
	score := 0.12345678901234568
	engine := &convertv1alpha1.Engine{Name: strings.Repeat("e", 100), Version: "1", Model: "sha256:" + strings.Repeat("a", 64), Service: strings.Repeat("s", 100), Instructions: strings.Repeat("i", 100), Generated: true}
	shapes := map[string]func(i int) *convertv1alpha1.Piece{
		"a section, a language and both scores": func(int) *convertv1alpha1.Piece {
			return &convertv1alpha1.Piece{Text: `"`, Language: "zh-Hant-CN-x-abcdefgh-ijklmnop", Confidence: &score, NoSpeech: &score,
				Place: &convertv1alpha1.Piece_Section{Section: &convertv1alpha1.Section{Unit: "spreadsheet", Number: math.MaxUint32}}}
		},
		"a time span, a language and both scores": func(int) *convertv1alpha1.Piece {
			return &convertv1alpha1.Piece{Text: `\`, Language: "zh-Hant-CN-x-abcdefgh-ijklmnop", Confidence: &score, NoSpeech: &score,
				Place: &convertv1alpha1.Piece_Time{Time: &convertv1alpha1.TimeSpan{StartMs: math.MaxUint64 - 1, EndMs: math.MaxUint64}}}
		},
		"one text of quotes": nil,
	}
	for name, shape := range shapes {
		for _, textBytes := range []uint64{256 << 10, convert.MaxTextBytes} {
			var pieces []*convertv1alpha1.Piece
			if shape == nil {
				pieces = []*convertv1alpha1.Piece{{Text: strings.Repeat(`"`, int(textBytes)), Place: &convertv1alpha1.Piece_Page{Page: 1}}} //nolint:gosec // at most 16 MiB
			} else {
				for i := range textBytes / convert.PieceBytes {
					pieces = append(pieces, shape(int(i)))
				}
			}
			kept, cut := convert.Cut(pieces, textBytes)
			if !cut || len(kept) == 0 {
				t.Fatalf("%s, %d: cut %v, %d pieces", name, textBytes, cut, len(kept))
			}
			res := &convertv1alpha1.ConvertResponse{Pieces: kept}
			json, err := protojson.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			// protojson puts a space into its output in some builds and not in others: count one after every comma and colon.
			worst := len(json) + strings.Count(string(json), ",") + strings.Count(string(json), ":")
			if binary := proto.Size(res); uint64(binary) > 2*textBytes || uint64(worst) > 2*textBytes { //nolint:gosec // sizes
				t.Errorf("%s, text_bytes %d: %d pieces are %d bytes binary and up to %d in JSON", name, textBytes, len(kept), binary, worst)
			}
			res.Engine, res.Build = engine, strings.Repeat("b", 200)
			res.Extent = &convertv1alpha1.Extent{PagesTotal: math.MaxUint32, PagesRead: math.MaxUint32, TotalMs: math.MaxUint64, ReadMs: math.MaxUint64, InputCut: true, TextCut: true}
			full, err := protojson.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			if len(full)+1024 > convert.ClientReadLimit(textBytes) {
				t.Errorf("%s, text_bytes %d: the answer is %d bytes, the client reads %d", name, textBytes, len(full), convert.ClientReadLimit(textBytes))
			}
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Send gives up at its context's end between two reads, and does not wait for ever on a reader that gives nothing.
func TestSendGivesUpOnASlowOrEmptyReader(t *testing.T) {
	_, c := serve(t, 8<<20)
	stop := time.Now().Add(10 * time.Second)
	for name, tc := range map[string]struct {
		size int
		read readerFunc
	}{
		"a byte at a time": {1 << 20, func(p []byte) (int, error) {
			if time.Now().After(stop) {
				return 0, errors.New("the test gave up")
			}
			time.Sleep(5 * time.Millisecond)
			p[0] = 'a'
			return 1, nil
		}},
		"no byte, and the context ends": {10, func([]byte) (int, error) {
			time.Sleep(10 * time.Millisecond)
			return 0, nil
		}},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		start := time.Now()
		_, err := convert.Send(ctx, c, source(tc.size), tc.read)
		cancel()
		// Well before the reader of the first case would give up by itself (10 s).
		if took := time.Since(start); took > 8*time.Second || connect.CodeOf(err) != connect.CodeDeadlineExceeded || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: after %v: %v", name, took, err)
		}
		if class, _ := convert.Classify(err); class != convert.Unexplained {
			t.Errorf("%s: classified %d", name, class)
		}
	}
	// A reader that gives no byte and no error, in the file and after its end, with no deadline at all.
	for name, r := range map[string]io.Reader{
		"in the file":   readerFunc(func([]byte) (int, error) { return 0, nil }),
		"after the end": io.MultiReader(strings.NewReader("ok"), readerFunc(func([]byte) (int, error) { return 0, nil })),
	} {
		done := make(chan error, 1)
		go func() { _, err := convert.Send(t.Context(), c, source(2), r); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, io.ErrNoProgress) {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(time.Minute):
			t.Fatalf("%s: Send does not return", name)
		}
	}
}
