package wrapsfile_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/internal/label"
	"atoom.id/blocks/seal/wrapsfile"
)

const (
	installation = "demo-1"
	domain       = "atoom-wrap-v2"
	exampleFile  = "testdata/example.jsonl"
)

// fixedKey is a P-384 key of a made-up scalar, so that the files of the tests are the same at every run.
func fixedKey(n byte) *ecdh.PublicKey {
	scalar := make([]byte, 48)
	scalar[47] = n
	k, err := ecdh.P384().NewPrivateKey(scalar)
	if err != nil {
		panic(err)
	}
	return k.PublicKey()
}

var (
	mainKey     = fixedKey(1)
	recoveryKey = fixedKey(2)
	otherKey    = fixedKey(3)
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func keyEntry(k *ecdh.PublicKey) string {
	return fmt.Sprintf(`{"label":%q,"public":%q}`, label.Recipient(k), b64(k.Bytes()))
}

func headerLine(wraps, marks int, keys ...*ecdh.PublicKey) string {
	slices.SortFunc(keys, func(a, b *ecdh.PublicKey) int { return strings.Compare(label.Recipient(a), label.Recipient(b)) })
	entries := make([]string, len(keys))
	for i, k := range keys {
		entries[i] = keyEntry(k)
	}
	return fmt.Sprintf(`{"format":%q,"installation":%q,"domain":%q,"keys":[%s],"wraps":%d,"marks":%d,"first_form":0,"unreadable":0}`,
		wrapsfile.Format, installation, domain, strings.Join(entries, ","), wraps, marks)
}

func markLine(scope, purpose string, generation int) string {
	return fmt.Sprintf(`{"mark":{"scope":%q,"purpose":%q,"generation":%d}}`, scope, purpose, generation)
}

func wrapLine(scope, purpose string, generation int, recipient, maker *ecdh.PublicKey) string {
	wrapped := bytes.Repeat([]byte{byte(generation)}, 40) //nolint:gosec // the small numbers of a test
	return fmt.Sprintf(`{"wrap":{"scope":%q,"purpose":%q,"generation":%d,"recipient":%q,"maker":%q,"ephemeral":%q,"wrapped":%q}}`,
		scope, purpose, generation, label.Recipient(recipient), label.Recipient(maker), b64(fixedKey(4).Bytes()), b64(wrapped))
}

// both are the lines of the wraps of one data key, made by the main key for itself and for the recovery key, in the order of the file.
func both(scope, purpose string, generation int) []string {
	pair := []*ecdh.PublicKey{mainKey, recoveryKey}
	slices.SortFunc(pair, func(a, b *ecdh.PublicKey) int { return strings.Compare(label.Recipient(a), label.Recipient(b)) })
	return []string{wrapLine(scope, purpose, generation, pair[0], mainKey), wrapLine(scope, purpose, generation, pair[1], mainKey)}
}

// example is the lines of a file without its end line: the header (0), a mark (1) and the wraps of three data keys (2 to 7).
func example() []string {
	lines := []string{headerLine(6, 1, mainKey, recoveryKey), markLine("t-17", "data", 1)}
	lines = append(lines, both("-", "data", 1)...)
	lines = append(lines, both("t-17", "data", 1)...)
	return append(lines, both("t-17", "data", 2)...)
}

// summed is a file of the lines, with the end line that holds for them.
func summed(lines []string) []byte {
	body := []byte(strings.Join(lines, "\n") + "\n")
	sum := sha256.Sum256(body)
	return append(body, fmt.Sprintf("{\"end\":\"%s\"}\n", hex.EncodeToString(sum[:]))...)
}

func expectation() wrapsfile.Expect {
	return wrapsfile.Expect{Installation: installation, Recipients: []*ecdh.PublicKey{mainKey, recoveryKey}}
}

func read(file []byte, x wrapsfile.Expect) (*wrapsfile.File, error) {
	return wrapsfile.Read(bytes.NewReader(file), x)
}

func asRefusal(err error, r **wrapsfile.Refusal) bool { return errors.As(err, r) }

func refused(t *testing.T, err error, reason wrapsfile.Reason) *wrapsfile.Refusal {
	t.Helper()
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatalf("got %v, want the refusal %q", err, reason)
	}
	return r
}

func wantReason(t *testing.T, err error, reason wrapsfile.Reason) {
	t.Helper()
	var r *wrapsfile.Refusal
	if !errors.As(err, &r) || r.Reason != reason {
		t.Fatalf("got %v, want the refusal %q", err, reason)
	}
}

func TestDefaults(t *testing.T) {
	if domain != seal.DefaultProvenWrapDomain || seal.DefaultKeyPrefix != "seal/" {
		t.Fatal("the defaults of wrapsfile are not the block's")
	}
}

// TestExample holds the form: the file under testdata is the one that the lines above make, and it is taken.
func TestExample(t *testing.T) {
	want, err := os.ReadFile(exampleFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := summed(example()); !bytes.Equal(got, want) {
		t.Fatalf("%s is not the example of the tests, which is:\n%s", exampleFile, got)
	}
	f, err := read(want, expectation())
	if err != nil {
		t.Fatal(err)
	}
	if r := f.Report; r.Wraps != 6 || r.Marks != 1 || r.Skipped != (wrapsfile.Skipped{}) || !strings.Contains(string(want), r.Sum) {
		t.Fatalf("report %+v", r)
	}
}

// change replaces old with other, once, in line i of the example.
func change(i int, old, other string) func([]string) []string {
	return func(l []string) []string {
		if !strings.Contains(l[i], old) {
			panic("line " + fmt.Sprint(i) + " does not hold " + old)
		}
		l[i] = strings.Replace(l[i], old, other, 1)
		return l
	}
}

// value replaces the value of a member of line i, a string.
func value(i int, member, other string) func([]string) []string {
	return func(l []string) []string {
		start := strings.Index(l[i], `"`+member+`":"`) + len(member) + 4
		end := start + strings.IndexByte(l[i][start:], '"')
		l[i] = l[i][:start] + other + l[i][end:]
		return l
	}
}

// offCurve is 97 octets that begin as an uncompressed point and are none.
var offCurve = b64(append([]byte{4}, bytes.Repeat([]byte{1}, 96)...))

func TestRefusals(t *testing.T) {
	recovery := label.Recipient(recoveryKey)
	recoveryOnly := func(x *wrapsfile.Expect) {
		x.Recipients, x.FormerMakers = []*ecdh.PublicKey{recoveryKey}, []*ecdh.PublicKey{mainKey}
	}
	cases := []struct {
		name   string
		reason wrapsfile.Reason
		line   int // from 1; -1 is not looked at
		lines  func([]string) []string
		raw    func([]byte) []byte // on the summed file
		expect func(*wrapsfile.Expect)
	}{
		{name: "another format", reason: "format", line: 1, lines: change(0, "wraps.v1", "wraps.v2")},
		{name: "a newer format with other members", reason: "format", line: 1, lines: change(0, `wraps.v1",`, `wraps.v2","extra":1,`)},

		{name: "not UTF-8", reason: "encoding", line: 2, lines: change(1, "t-17", "t-\xff")},
		{name: "not an object", reason: "encoding", line: 2, lines: change(1, `{"mark"`, `[{"mark"`)},
		{name: "an array line", reason: "encoding", line: 2, lines: func(l []string) []string { l[1] = "[1]"; return l }},
		{name: "two objects on a line", reason: "encoding", line: 2, lines: func(l []string) []string { l[1] += l[1]; return l }},
		{name: "an empty line", reason: "encoding", line: 2, lines: func(l []string) []string { return slices.Insert(l, 1, "") }},
		{name: "a member twice", reason: "encoding", line: 3, lines: change(2, `"scope":"-"`, `"scope":"-","scope":"-"`)},

		{name: "no format", reason: "member", line: 1, lines: change(0, `"format"`, `"formal"`)},
		{name: "an unknown member of the header", reason: "member", line: 1, lines: change(0, `"wraps":6`, `"wraps":6,"x":1`)},
		{name: "a member of the header missing", reason: "member", line: 1, lines: change(0, `,"marks":1`, ``)},
		{name: "an unknown member of a key", reason: "member", line: 1, lines: change(0, `{"label"`, `{"x":1,"label"`)},
		{name: "an unknown member of a mark", reason: "member", line: 2, lines: change(1, `"scope"`, `"x":1,"scope"`)},
		{name: "an unknown member of a wrap", reason: "member", line: 3, lines: change(2, `"scope"`, `"x":1,"scope"`)},
		{name: "a member now, which v1 has not", reason: "member", line: 3, lines: change(2, `"}}`, `","now":true}}`)},
		{name: "no maker", reason: "member", line: 3, lines: change(2, `"maker"`, `"made"`)},
		{name: "an unknown kind of line", reason: "member", line: 2, lines: change(1, `"mark"`, `"note"`)},
		{name: "two kinds on a line", reason: "member", line: 2, lines: change(1, `{"mark"`, `{"wrap":1,"mark"`)},
		{name: "a second header", reason: "member", line: 2, lines: func(l []string) []string { return slices.Insert(l, 1, l[0]) }},

		{name: "generation 0", reason: "value", line: 2, lines: change(1, `"generation":1`, `"generation":0`)},
		{name: "generation above 32 bits", reason: "value", line: 2, lines: change(1, `"generation":1`, `"generation":4294967296`)},
		{name: "a generation that is no integer", reason: "value", line: 2, lines: change(1, `"generation":1`, `"generation":1.0`)},
		{name: "a generation as a string", reason: "value", line: 2, lines: change(1, `"generation":1`, `"generation":"1"`)},
		{name: "a scope with a slash", reason: "value", line: 2, lines: change(1, "t-17", "t/17")},
		{name: "an empty scope", reason: "value", line: 2, lines: change(1, "t-17", "")},
		{name: "a purpose outside its pattern", reason: "value", line: 2, lines: change(1, `"data"`, `"Data"`)},
		{name: "a purpose too long", reason: "value", line: 2, lines: change(1, `"data"`, `"`+strings.Repeat("p", 65)+`"`)},
		{name: "a recipient that is no label", reason: "value", line: 3, lines: value(2, "recipient", strings.Repeat("A", 52))},
		{name: "a short wrapped key", reason: "value", line: 3, lines: value(2, "wrapped", b64(make([]byte, 39)))},
		{name: "a short ephemeral key", reason: "value", line: 3, lines: value(2, "ephemeral", b64(make([]byte, 96)))},
		{name: "base64 with padding", reason: "value", line: 3, lines: change(2, `"}}`, `=="}}`)},
		{name: "base64 with an end of line in it", reason: "value", line: 3, lines: value(2, "wrapped", b64(make([]byte, 39))+`\n\n`)},
		{name: "a body that is no object", reason: "value", line: 2, lines: func(l []string) []string { l[1] = `{"mark":1}`; return l }},
		{name: "an empty installation", reason: "value", line: 1, lines: value(0, "installation", "")},
		{name: "a negative count", reason: "value", line: 1, lines: change(0, `"marks":1`, `"marks":-1`)},
		{name: "keys that are no list", reason: "value", line: 1, lines: func(l []string) []string {
			before, _, _ := strings.Cut(l[0], `"keys":`)
			_, after, _ := strings.Cut(l[0], `],`)
			l[0] = before + `"keys":1,` + after
			return l
		}},
		{name: "the same label twice", reason: "order", line: 1, lines: func(l []string) []string {
			first := keyEntry(mainKey)
			if label.Recipient(recoveryKey) < label.Recipient(mainKey) {
				first = keyEntry(recoveryKey)
			}
			return change(0, first, first+","+first)(l)
		}},
		{name: "the keys in the wrong order", reason: "order", line: 1, lines: func(l []string) []string {
			a, b := keyEntry(mainKey), keyEntry(recoveryKey)
			if label.Recipient(recoveryKey) < label.Recipient(mainKey) {
				a, b = b, a
			}
			return change(0, a+","+b, b+","+a)(l)
		}},
		{name: "a key that no wrap names", reason: "label", line: 1, lines: func(l []string) []string {
			l[0] = headerLine(6, 1, mainKey, recoveryKey, otherKey)
			return l
		}},
		{name: "a sum in upper case", reason: "value", line: 9, raw: func(f []byte) []byte {
			i := bytes.LastIndex(f, []byte(`{"end":"`)) + 8
			return append(f[:i:i], append(bytes.ToUpper(f[i:i+64]), f[i+64:]...)...)
		}},

		{name: "a long line", reason: "limit", line: 2, lines: change(1, `{"mark"`, `{`+strings.Repeat(" ", 4096)+`"mark"`)},
		{name: "a long header", reason: "limit", line: 1, lines: change(0, `{`, `{`+strings.Repeat(" ", 128<<10))},
		{name: "257 keys", reason: "limit", line: 1, lines: change(0, `"keys":[`, `"keys":[`+strings.Repeat(`1,`, 255))},
		{name: "wraps beyond the limit", reason: "limit", line: 1, expect: func(x *wrapsfile.Expect) { x.Limits.Wraps = 5 }},
		{name: "marks beyond the limit", reason: "limit", line: 3,
			lines:  func(l []string) []string { return slices.Insert(l, 2, markLine("t-17", "data", 2)) },
			expect: func(x *wrapsfile.Expect) { x.Limits.Marks = 1 }},
		{name: "more wraps than the header and the limit", reason: "limit", line: 8,
			lines:  change(0, `"wraps":6`, `"wraps":5`),
			expect: func(x *wrapsfile.Expect) { x.Limits.Wraps = 5 }},
		{name: "octets beyond the limit", reason: "limit", line: 9, expect: func(x *wrapsfile.Expect) { x.Limits.Bytes = uint64(len(summed(example()))) - 1 }},

		{name: "another installation", reason: "installation", line: 1, expect: func(x *wrapsfile.Expect) { x.Installation = "demo-2" }},
		{name: "another domain", reason: "domain", line: 1, expect: func(x *wrapsfile.Expect) { x.Domain = "atoom-wrap-v3" }},

		{name: "two wraps swapped", reason: "order", line: 4, lines: func(l []string) []string { l[2], l[3] = l[3], l[2]; return l }},
		{name: "a wrap twice", reason: "order", line: 4, lines: func(l []string) []string { return slices.Insert(l, 3, l[2]) }},
		{name: "a mark twice", reason: "order", line: 3, lines: func(l []string) []string { return slices.Insert(l, 2, l[1]) }},
		{name: "a mark after a wrap", reason: "order", line: 4, lines: func(l []string) []string { l[1], l[2] = l[2], l[1]; l[2], l[3] = l[3], l[2]; return l }},
		{name: "generation 10 after 9", reason: "order", line: 3, lines: func(l []string) []string {
			return slices.Insert(slices.Delete(l, 1, 2), 1, markLine("t-17", "data", 9), markLine("t-17", "data", 10))
		}},

		{name: "a wrap less than the header says", reason: "count", line: 8, lines: func(l []string) []string { return l[:7] }},
		{name: "another count of marks", reason: "count", line: 9, lines: change(0, `"marks":1`, `"marks":2`)},

		{name: "an empty file", reason: "cut", line: 1, raw: func([]byte) []byte { return nil }},
		{name: "no end line", reason: "cut", line: 9, raw: func(f []byte) []byte { return f[:bytes.LastIndex(f, []byte(`{"end"`))] }},
		{name: "no last end of line", reason: "cut", line: 9, raw: func(f []byte) []byte { return f[:len(f)-1] }},

		{name: "a line changed after the sum", reason: "sum", line: 9, raw: func(f []byte) []byte { return bytes.Replace(f, []byte("t-17"), []byte("t-18"), 1) }},
		{name: "an octet after the end", reason: "trailing", line: 9, raw: func(f []byte) []byte { return append(f, ' ') }},
		{name: "a second end", reason: "trailing", line: 9, raw: func(f []byte) []byte { return append(f, f[bytes.LastIndex(f, []byte(`{"end"`)):]...) }},
		{name: "not the recorded sum", reason: "expected_sum", line: -1, expect: func(x *wrapsfile.Expect) { x.Sum = strings.Repeat("0", 64) }},

		{name: "a label that is not its key's", reason: "label", line: 1, lines: change(0, b64(recoveryKey.Bytes()), b64(otherKey.Bytes()))},
		{name: "a recipient with no key", reason: "label", line: 3, lines: value(2, "recipient", label.Recipient(otherKey))},
		{name: "a maker with no key", reason: "label", line: 3, lines: value(2, "maker", label.Recipient(otherKey))},

		{name: "a public key off the curve", reason: "key", line: 1, lines: change(0, b64(recoveryKey.Bytes()), offCurve)},
		{name: "an ephemeral key off the curve", reason: "key", line: 3, lines: value(2, "ephemeral", offCurve)},

		{name: "an empty maker, the first form", reason: "maker", line: 3, lines: value(2, "maker", "")},
		{name: "a maker that is not trusted", reason: "maker", line: -1, expect: func(x *wrapsfile.Expect) { x.Recipients = []*ecdh.PublicKey{recoveryKey} }},

		{name: "first form left out, not accepted", reason: "first_form", line: 0, lines: change(0, `"first_form":0`, `"first_form":2`)},
		{name: "unreadable left out, not accepted", reason: "unreadable", line: 0, lines: change(0, `"unreadable":0`, `"unreadable":2`)},
		{name: "first form left out, the other accepted", reason: "first_form", line: 0, lines: change(0, `"first_form":0`, `"first_form":2`),
			expect: func(x *wrapsfile.Expect) { x.AcceptUnreadable = true }},
		{name: "unreadable left out, the other accepted", reason: "unreadable", line: 0, lines: change(0, `"unreadable":0`, `"unreadable":2`),
			expect: func(x *wrapsfile.Expect) { x.AcceptFirstForm = true }},
		{name: "no count of the first form", reason: "member", line: 1, lines: change(0, `,"first_form":0`, ``)},
		{name: "no count of the unreadable", reason: "member", line: 1, lines: change(0, `,"unreadable":0`, ``)},
		{name: "one count for both, which v1 has not", reason: "member", line: 1, lines: change(0, `"first_form":0,"unreadable":0`, `"omitted":0`)},

		{name: "no wrap for the recovery key", reason: "uncovered", line: 0,
			lines: func(l []string) []string {
				l[0] = strings.Replace(l[0], `"wraps":6`, `"wraps":5`, 1)
				i := 6
				if recipientOf(l[i]) != recovery {
					i = 7
				}
				return slices.Delete(l, i, i+1)
			},
			expect: recoveryOnly},
		{name: "every maker revoked", reason: "uncovered", line: 0, expect: func(x *wrapsfile.Expect) { x.RevokedKeys = []*ecdh.PublicKey{mainKey} }},
		{name: "every recipient removed", reason: "uncovered", line: 0, expect: func(x *wrapsfile.Expect) {
			x.Recipients, x.FormerMakers = []*ecdh.PublicKey{otherKey}, []*ecdh.PublicKey{mainKey}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines := example()
			if c.lines != nil {
				lines = c.lines(lines)
			}
			file := summed(lines)
			if c.raw != nil {
				file = c.raw(file)
			}
			x := expectation()
			if c.expect != nil {
				c.expect(&x)
			}
			f, err := read(file, x)
			r := refused(t, err, c.reason)
			if f != nil {
				t.Fatal("a refused file is answered")
			}
			if c.line >= 0 && r.Line != c.line {
				t.Fatalf("at line %d, want %d", r.Line, c.line)
			}
		})
	}
}

// An expectation that names what no line has is no expectation: it would match nothing, without a word.
func TestExpectationThatNamesNoLine(t *testing.T) {
	for _, change := range []func(*wrapsfile.Expect){
		func(x *wrapsfile.Expect) { x.Erased = []wrapsfile.Line{{Scope: "-", Purpose: "data"}} },
		func(x *wrapsfile.Expect) { x.Erased = []wrapsfile.Line{{Scope: "t/17", Purpose: "data"}} },
		func(x *wrapsfile.Expect) { x.Erased = []wrapsfile.Line{{Scope: "t-17", Purpose: "Data"}} },
		func(x *wrapsfile.Expect) { x.Erased = []wrapsfile.Line{{Scope: "t-17"}} },
		func(x *wrapsfile.Expect) {
			x.Missing = []wrapsfile.DataKey{{Scope: "-", Purpose: "data", Generation: 1}}
		},
		func(x *wrapsfile.Expect) { x.Missing = []wrapsfile.DataKey{{Scope: "t-17", Purpose: "data"}} },
	} {
		x := expectation()
		change(&x)
		f, err := read(summed(example()), x)
		var r *wrapsfile.Refusal
		if err == nil || f != nil || errors.As(err, &r) {
			t.Fatal(err)
		}
	}
}

// A data key that may be missing lets the rest through; one more that is uncovered still refuses.
func TestMissingDataKeys(t *testing.T) {
	x := expectation()
	x.Recipients, x.FormerMakers = []*ecdh.PublicKey{recoveryKey}, []*ecdh.PublicKey{mainKey}
	lines := example()
	lines[0] = strings.Replace(lines[0], `"wraps":6`, `"wraps":4`, 1)
	// The wraps of the recovery key for the first two data keys go.
	recovery := label.Recipient(recoveryKey)
	gone := 0
	lines = slices.DeleteFunc(lines, func(l string) bool {
		if gone < 2 && strings.HasPrefix(l, `{"wrap"`) && recipientOf(l) == recovery {
			gone++
			return true
		}
		return false
	})
	file := summed(lines)
	first := wrapsfile.DataKey{Purpose: "data", Generation: 1}
	second := wrapsfile.DataKey{Scope: "t-17", Purpose: "data", Generation: 1}
	x.Missing = []wrapsfile.DataKey{first}
	_, err := read(file, x)
	if r := refused(t, err, wrapsfile.ReasonUncovered); len(r.Keys) != 1 || r.Keys[0] != second {
		t.Fatalf("keys %v", r.Keys)
	}
	x.Missing = []wrapsfile.DataKey{first, second}
	f, err := read(file, x)
	if err != nil {
		t.Fatal(err)
	}
	if f.Report.Wraps != 1 || f.Report.Skipped.Missing != 2 || f.Report.Skipped.Unlisted != 3 {
		t.Fatalf("report %+v", f.Report)
	}
}

func TestTaken(t *testing.T) {
	whole := summed(example())
	cases := []struct {
		name    string
		expect  func(*wrapsfile.Expect)
		lines   func([]string) []string
		wraps   uint64
		marks   uint64
		skipped wrapsfile.Skipped
	}{
		{name: "at each limit", wraps: 6, marks: 1, expect: func(x *wrapsfile.Expect) {
			x.Limits = wrapsfile.Limits{Wraps: 6, Marks: 1, Bytes: uint64(len(whole))}
		}},
		{name: "the recovery key alone", wraps: 3, marks: 1, skipped: wrapsfile.Skipped{Unlisted: 3}, expect: func(x *wrapsfile.Expect) {
			x.Recipients, x.FormerMakers = []*ecdh.PublicKey{recoveryKey}, []*ecdh.PublicKey{mainKey}
		}},
		{name: "an erased line", wraps: 2, marks: 0, skipped: wrapsfile.Skipped{Erased: 5}, expect: func(x *wrapsfile.Expect) {
			x.Erased = []wrapsfile.Line{{Scope: "t-17", Purpose: "data"}}
		}},
		{name: "the installation's own line erased", wraps: 4, marks: 1, skipped: wrapsfile.Skipped{Erased: 2}, expect: func(x *wrapsfile.Expect) {
			x.Erased = []wrapsfile.Line{{Purpose: "data"}}
		}},
		{name: "a revoked maker of one wrap", wraps: 6, marks: 1, skipped: wrapsfile.Skipped{Revoked: 1},
			lines: func(l []string) []string {
				l[0] = headerLine(7, 1, mainKey, recoveryKey, otherKey)
				last := append(slices.Clone(l[6:]), wrapLine("t-17", "data", 2, otherKey, otherKey))
				slices.SortFunc(last, func(x, y string) int { return strings.Compare(recipientOf(x), recipientOf(y)) })
				return append(l[:6], last...)
			},
			expect: func(x *wrapsfile.Expect) { x.RevokedKeys = []*ecdh.PublicKey{otherKey} }},
		{name: "a recorded sum in upper case", wraps: 6, marks: 1, expect: func(x *wrapsfile.Expect) {
			body := strings.Join(example(), "\n") + "\n"
			sum := sha256.Sum256([]byte(body))
			x.Sum = strings.ToUpper(hex.EncodeToString(sum[:]))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines := example()
			if c.lines != nil {
				lines = c.lines(lines)
			}
			x := expectation()
			if c.expect != nil {
				c.expect(&x)
			}
			f, err := read(summed(lines), x)
			if err != nil {
				t.Fatal(err)
			}
			if r := f.Report; r.Wraps != c.wraps || r.Marks != c.marks || r.Skipped != c.skipped {
				t.Fatalf("report %+v", r)
			}
		})
	}
}

func recipientOf(line string) string {
	_, rest, _ := strings.Cut(line, `"recipient":"`)
	name, _, _ := strings.Cut(rest, `"`)
	return name
}

// TestUncoveredNames says which data keys lack a wrap.
func TestUncoveredNames(t *testing.T) {
	x := expectation()
	x.RevokedKeys = []*ecdh.PublicKey{mainKey}
	_, err := read(summed(example()), x)
	r := refused(t, err, wrapsfile.ReasonUncovered)
	want := []wrapsfile.DataKey{{Purpose: "data", Generation: 1}, {Scope: "t-17", Purpose: "data", Generation: 1}, {Scope: "t-17", Purpose: "data", Generation: 2}}
	if !slices.Equal(r.Keys, want) {
		t.Fatalf("named %v", r.Keys)
	}
	if strings.Contains(r.Error(), "t-17") {
		t.Fatal("the text of a refusal holds a value")
	}
}

// TestCutAtEveryOctet: no prefix of a file is a file.
func TestCutAtEveryOctet(t *testing.T) {
	whole := summed(example())
	for n := range whole {
		_, err := read(whole[:n], expectation())
		wantReason(t, err, wrapsfile.ReasonCut)
	}
}

// TestOneOctetChanged: a changed octet is refused. With the sum made again a rule refuses it, or it is a file that says something else,
// which the block finds when it opens the wrap.
func TestOneOctetChanged(t *testing.T) {
	whole := summed(example())
	end := bytes.LastIndex(whole, []byte(`{"end"`))
	x := expectation()
	sum := sha256.Sum256(whole[:end])
	x.Sum = hex.EncodeToString(sum[:])
	for n := range whole {
		changed := bytes.Clone(whole)
		changed[n] ^= 1
		if n < end {
			var r *wrapsfile.Refusal
			if _, err := read(changed, x); !errors.As(err, &r) {
				t.Fatalf("octet %d: %v", n, err)
			}
			again := sha256.Sum256(changed[:end])
			changed = append(changed[:end:end], fmt.Sprintf("{\"end\":\"%s\"}\n", hex.EncodeToString(again[:]))...)
		}
		_, err := read(changed, x)
		var r *wrapsfile.Refusal
		if !errors.As(err, &r) {
			t.Fatalf("octet %d: with the recorded sum, %v", n, err)
		}
	}
}

func TestOptionsThatAreNone(t *testing.T) {
	for _, x := range []wrapsfile.Expect{{}, {Installation: installation, Recipients: []*ecdh.PublicKey{nil}}} {
		_, err := read(summed(example()), x)
		var r *wrapsfile.Refusal
		if err == nil || errors.As(err, &r) {
			t.Fatalf("got %v", err)
		}
	}
}
