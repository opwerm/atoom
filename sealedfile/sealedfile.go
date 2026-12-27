// Package sealedfile writes and reads the form atoom-sealed-file-v1 (record 0081; docs/README.md has it on one page): an age file with an id,
// recipients that hold against a quantum computer, a few fields of the host in front of the content and a sum behind it.
//
//	w, err := sealedfile.Create(ctx, dst, sealedfile.Options{ID: id, Recovery: []sealedfile.Recipient{sealedfile.ToAge(recovery)}})
//	io.Copy(w, dump); err = w.Close(); w.Sum()           // the size and the hash of the content and of the sealed file
//
//	f, err := sealedfile.Open(ctx, src, size, id, identities, newer...)     // by offset
//	s, err := sealedfile.OpenStream(ctx, src, id, identities, newer...)     // complete only at io.EOF
//
// Public keys are enough to write. WHO WROTE A FILE IS NOT PROVEN: a host compares with something that it keeps elsewhere. The package keeps no
// catalogue, chooses no name, talks to no store and deletes nothing.
package sealedfile

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	"filippo.io/age"

	"atoom.id/key/pair"
)

// Form is the name of the form, version included.
const Form = "atoom-sealed-file-v1"

// The limits.
const (
	MaxID        = 255    // octets of an id
	MaxFirstLine = 16_384 // octets of the first line, with its fields
)

// The kinds of our stanzas in the header.
const (
	kindFile    = "atoom.id/file-v1"
	kindPair    = "atoom.id/pair-v1"
	kindService = "atoom.id/service-v1"
	kindAge     = "mlkem768x25519" // age's own post-quantum kind
	postquantum = "postquantum"    // age's label of the kinds that may share a file
)

var (
	// ErrOptions is a wrong use of the package: no id, no recovery key, fields that are too long.
	ErrOptions = errors.New("sealedfile: refused before anything was written")
	// ErrForm is a file, a header or a list that is not of this form.
	ErrForm = errors.New("sealedfile: not of this form")
	// ErrID is a whole file under another id than the one that was asked for.
	ErrID = errors.New("sealedfile: the file has another id")
	// ErrKey is a file that none of the identities opens. Service.Open answers it for an envelope that does not open.
	ErrKey = errors.New("sealedfile: no key for this file")
	// ErrDamaged is content that does not match the size or the sum behind it, or a piece that is not the one of its place.
	ErrDamaged = errors.New("sealedfile: the content does not match its last line")
)

var b64 = base64.RawStdEncoding.Strict()

// Recipient is somebody who can open a file.
type Recipient struct {
	pair    *pair.Public
	age     *age.HybridRecipient
	service *Service
}

// ToPair is the holder of a pair of ML-KEM-1024 and P-384 (package pair).
func ToPair(p *pair.Public) Recipient { return Recipient{pair: p} }

// ToAge is the holder of a key of age's own post-quantum kind.
func ToAge(r *age.HybridRecipient) Recipient { return Recipient{age: r} }

// ToService is a running seal block, which seals the key of the file and opens it again.
func ToService(s *Service) Recipient { return Recipient{service: s} }

// Service is a seal block as this package needs it: two calls that the host makes with its own client.
type Service struct {
	Purpose, Scope string // as the seal block names them; an empty scope is the installation's own
	// Seal returns the envelope of the value, bound to the address.
	Seal func(ctx context.Context, address [][]byte, value []byte) ([]byte, error)
	// Open returns the value of an envelope. An envelope that does not open is ErrKey, and the next way is tried; every other error stops the reading,
	// because a service that is away is not a wrong key.
	Open func(ctx context.Context, address [][]byte, envelope []byte) ([]byte, error)
}

// envelopeSize is the envelope of the seal block around the 16 octets of a file key.
const envelopeSize = 34 + 16

func (s *Service) args() []string {
	scope := s.Scope
	if scope == "" {
		scope = "-"
	}
	return []string{s.Purpose, scope}
}

func (r Recipient) check() error {
	switch {
	case r.pair != nil, r.age != nil:
		return nil
	case r.service != nil && r.service.Seal != nil && word(r.service.Purpose) && (r.service.Scope == "" || word(r.service.Scope)) && r.service.Scope != "-":
		return nil
	}
	return fmt.Errorf("%w: a recipient that is empty or not complete", ErrOptions)
}

// word is what may stand as one argument in a header.
func word(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsFunc(s, func(c rune) bool { return c <= ' ' || c > '~' })
}

// binding is what the key of a file is bound to in a pair, and address in a service.
func binding(id string) []byte { return slices.Concat([]byte(kindPair), []byte{0}, []byte(id)) }
func address(id string) [][]byte {
	return [][]byte{[]byte(kindFile), []byte(id)}
}

// wrapper is one recipient for one file, as age wants it. With measure it calls no service: only the length of its stanza counts.
type wrapper struct {
	ctx     context.Context
	id      string
	r       Recipient
	measure bool
}

func (w wrapper) Wrap(key []byte) ([]*age.Stanza, error) {
	s, _, err := w.WrapWithLabels(key)
	return s, err
}

func (w wrapper) WrapWithLabels(key []byte) ([]*age.Stanza, []string, error) {
	switch {
	case w.r.age != nil:
		return w.r.age.WrapWithLabels(key)
	case w.r.pair != nil:
		encapsulated, sealed, err := w.r.pair.Seal(binding(w.id), key)
		if err != nil {
			return nil, nil, err
		}
		return []*age.Stanza{{Type: kindPair, Args: []string{w.r.pair.Label()}, Body: slices.Concat(encapsulated, sealed)}}, []string{postquantum}, nil
	default:
		envelope := make([]byte, envelopeSize)
		if !w.measure {
			var err error
			if envelope, err = w.r.service.Seal(w.ctx, address(w.id), key); err != nil {
				return nil, nil, err
			}
			if len(envelope) != envelopeSize {
				return nil, nil, fmt.Errorf("the service gave an envelope of %d octets, not %d", len(envelope), envelopeSize)
			}
		}
		return []*age.Stanza{{Type: kindService, Args: w.r.service.args(), Body: envelope}}, []string{postquantum}, nil
	}
}

// idStanza carries the id for every reader. It holds no key.
type idStanza string

func (i idStanza) Wrap(key []byte) ([]*age.Stanza, error) {
	s, _, err := i.WrapWithLabels(key)
	return s, err
}

func (i idStanza) WrapWithLabels([]byte) ([]*age.Stanza, []string, error) {
	return []*age.Stanza{{Type: kindFile, Args: []string{b64.EncodeToString([]byte(i))}}}, []string{postquantum}, nil
}

// Identity is a key that opens files.
type Identity struct {
	pair    *pair.Private
	age     age.Identity
	service *Service
}

// WithPair opens with a pair whose P-384 half may be on a card. A card that does not answer stops the reading with pair.ErrAgree.
func WithPair(p *pair.Private) Identity { return Identity{pair: p} }

// WithAge opens with an identity of age, for example a key of its own post-quantum kind.
func WithAge(i age.Identity) Identity { return Identity{age: i} }

// WithService opens through a running seal block.
func WithService(s *Service) Identity { return Identity{service: s} }

// stop is an error that is not "a wrong key": nothing else is tried after it.
type stop struct{ error }

func (s stop) Unwrap() error { return s.error }

// opener is one Identity for one file, as age wants it.
type opener struct {
	ctx context.Context
	id  string
	i   Identity
}

func (o opener) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	if o.i.age != nil {
		return o.i.age.Unwrap(stanzas)
	}
	for _, s := range stanzas {
		var key []byte
		var err error
		switch {
		case o.i.pair != nil && s.Type == kindPair && len(s.Args) == 1 && s.Args[0] == o.i.pair.Public().Label() && len(s.Body) > pair.EncapsulatedSize:
			key, err = o.i.pair.Open(o.ctx, binding(o.id), s.Body[:pair.EncapsulatedSize], s.Body[pair.EncapsulatedSize:])
			if errors.Is(err, pair.ErrOpen) {
				continue
			}
		case o.i.service != nil && o.i.service.Open != nil && s.Type == kindService && slices.Equal(s.Args, o.i.service.args()):
			key, err = o.i.service.Open(o.ctx, address(o.id), s.Body)
			if errors.Is(err, ErrKey) {
				continue
			}
		default:
			continue
		}
		if err != nil {
			return nil, stop{err}
		}
		if len(key) != 16 {
			return nil, stop{fmt.Errorf("%w: a key of %d octets", ErrForm, len(key))}
		}
		return key, nil
	}
	return nil, age.ErrIncorrectIdentity
}

// ForAge is an identity for a plain age program, or for a plugin of it: it takes the id from the header that it is asked about. NOTHING COMPARES THAT ID with the
// file that was meant, and the plain bytes have the first and the last line around the content; Open and OpenStream do both.
func ForAge(ctx context.Context, i Identity) age.Identity { return forAge{ctx, i} }

type forAge struct {
	ctx context.Context
	i   Identity
}

func (f forAge) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	h, err := readStanzas(stanzas)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", age.ErrIncorrectIdentity, err)
	}
	return opener{f.ctx, h.ID, f.i}.Unwrap(stanzas)
}

// Header is what everybody can read in a header without a key.
type Header struct {
	ID string
	// Recipients are the stanzas of the recipients in their order.
	Recipients []Held
}

// Held names one recipient in a header.
type Held struct {
	Kind string   // the type of the stanza
	Args []string // the label of a pair; the purpose and the scope of a service
}

// ReadHeader reads the header of a file, or a newer one, without a key. Nothing in it is proven before a key has opened it.
func ReadHeader(header []byte) (Header, error) {
	var seen look
	if _, err := age.DecryptHeader(header, &seen); !seen.asked {
		return Header{}, fmt.Errorf("%w: %w", ErrForm, err)
	}
	return readStanzas(seen.stanzas)
}

func readStanzas(stanzas []*age.Stanza) (Header, error) {
	var h Header
	ids := 0
	for _, s := range stanzas {
		if s.Type != kindFile {
			h.Recipients = append(h.Recipients, Held{Kind: s.Type, Args: s.Args})
			continue
		}
		ids++
		if len(s.Args) != 1 || len(s.Body) != 0 {
			return Header{}, fmt.Errorf("%w: the stanza of the id", ErrForm)
		}
		id, err := b64.DecodeString(s.Args[0])
		if err != nil || len(id) == 0 || len(id) > MaxID {
			return Header{}, fmt.Errorf("%w: the id", ErrForm)
		}
		h.ID = string(id)
	}
	if ids != 1 {
		return Header{}, fmt.Errorf("%w: %d stanzas of an id", ErrForm, ids)
	}
	return h, nil
}

// look is an identity that opens nothing and remembers what it saw.
type look struct {
	asked   bool
	stanzas []*age.Stanza
}

func (l *look) Unwrap(s []*age.Stanza) ([]byte, error) {
	l.asked, l.stanzas = true, s
	return nil, age.ErrIncorrectIdentity
}

// fileKey finds the key of the file whose own header is given: with the newer headers in their order (the host gives the newest first), and then
// with the header of the file. A newer header that is not of this form, does not open, or whose key does not fit this file is passed over: it is of an older
// sealing under the same id. A key fits when the header of the file is authentic under it.
func fileKey(ctx context.Context, header []byte, id string, identities []Identity, newer [][]byte) ([]byte, error) {
	h, err := ReadHeader(header)
	if err != nil {
		return nil, err
	}
	if h.ID != id {
		return nil, ErrID
	}
	var why error
	for _, candidate := range append(slices.Clone(newer), header) {
		if h, err := ReadHeader(candidate); err != nil || h.ID != id {
			continue
		}
		for _, i := range identities {
			key, err := age.DecryptHeader(candidate, opener{ctx, id, i})
			var s stop
			if errors.As(err, &s) {
				return nil, s.error
			}
			if err != nil {
				if !errors.Is(err, age.ErrIncorrectIdentity) {
					why = err // for example a plugin that is missing: the host shall see it when nothing opens
				}
				continue
			}
			if _, err := age.DecryptHeader(header, age.NewInjectedFileKeyIdentity(bytes.Clone(key))); err == nil {
				return key, nil
			}
			clear(key)
		}
	}
	if why != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, why)
	}
	return nil, ErrKey
}
