package unseal

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/mlkem"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"filippo.io/age"
	"filippo.io/age/plugin"

	"atoom.id/key/pair"
)

// The pair file, version 1 (README.md, "The pair file"): both private halves in one JSON object, closed by age with one passphrase.
const (
	maxPairFile    = 8 << 10
	maxPairContent = 4 << 10
	maxWorkFactor  = 22
	seedSize       = 64
	p384Size       = 48
)

// ErrKeys is a key source that is not what it should be.
var ErrKeys = errors.New("unseal: the recovery key")

type pairFile struct {
	Version   int    `json:"version"`
	Seed      []byte `json:"mlkem1024_seed"`
	Private   []byte `json:"p384_private"`
	MLKEM1024 []byte `json:"mlkem1024"`
	P384      []byte `json:"p384"`
}

// canonical is the one way to write the object (RFC 8785): so a member that is unknown, missing or there twice shows as another text.
func (f pairFile) canonical() []byte {
	t := base64.StdEncoding.EncodeToString
	return fmt.Appendf(nil, `{"mlkem1024":"%s","mlkem1024_seed":"%s","p384":"%s","p384_private":"%s","version":%d}`, t(f.MLKEM1024), t(f.Seed), t(f.P384), t(f.Private), f.Version)
}

// readPairFile opens a pair file. The passphrase is asked for only when the file has the right shape.
func readPairFile(raw []byte, passphrase func() (string, error)) (*halves, error) {
	if len(raw) > maxPairFile {
		return nil, fmt.Errorf("%w: a pair file has at most %d octets", ErrKeys, maxPairFile)
	}
	content, err := openWithPassphrase(raw, passphrase)
	if err != nil {
		return nil, err
	}
	defer clear(content)
	var f pairFile
	if err := json.Unmarshal(content, &f); err != nil || f.Version != 1 {
		return nil, fmt.Errorf("%w: what the passphrase opened is no pair file of version 1", ErrKeys)
	}
	defer clear(f.Seed)
	defer clear(f.Private)
	again := f.canonical()
	defer clear(again)
	if !bytes.Equal(again, content) {
		return nil, fmt.Errorf("%w: the pair file is not written in its one form", ErrKeys)
	}
	h, err := software(f.Seed, f.Private)
	if err != nil {
		return nil, err
	}
	if p := h.private.Public(); !bytes.Equal(p.MLKEM1024(), f.MLKEM1024) || !bytes.Equal(p.P384(), f.P384) {
		return nil, fmt.Errorf("%w: the public halves in the pair file are not those of its private ones", ErrKeys)
	}
	return h, nil
}

// openWithPassphrase opens a small binary age file that has one passphrase and nothing else.
func openWithPassphrase(raw []byte, passphrase func() (string, error)) ([]byte, error) {
	var only onlyPassphrase
	if _, err := age.Decrypt(bytes.NewReader(raw), &only); !only.ok {
		if err == nil || only.asked {
			err = errors.New("it is not closed with a passphrase alone")
		}
		return nil, fmt.Errorf("%w: %w", ErrKeys, err)
	}
	p, err := passphrase()
	if err != nil {
		return nil, err
	}
	id, err := age.NewScryptIdentity(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeys, err)
	}
	id.SetMaxWorkFactor(maxWorkFactor)
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		return nil, fmt.Errorf("%w: the passphrase does not open it: %w", ErrKeys, err)
	}
	content, err := io.ReadAll(io.LimitReader(r, maxPairContent+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeys, err)
	}
	if len(content) > maxPairContent {
		return nil, fmt.Errorf("%w: more than %d octets", ErrKeys, maxPairContent)
	}
	return content, nil
}

// onlyPassphrase looks at a header and opens nothing.
type onlyPassphrase struct{ asked, ok bool }

func (o *onlyPassphrase) Unwrap(s []*age.Stanza) ([]byte, error) {
	o.asked, o.ok = true, len(s) == 1 && s[0].Type == "scrypt"
	return nil, age.ErrIncorrectIdentity
}

// halves is a pair and what an identity line of the plugin needs to say about it.
type halves struct {
	private *pair.Private
	line    func() string // the identity line; it is as secret as the pair
}

func software(seed, private []byte) (*halves, error) {
	if len(seed) != seedSize || len(private) != p384Size {
		return nil, fmt.Errorf("%w: a half of another length", ErrKeys)
	}
	key, err := ecdh.P384().NewPrivateKey(private)
	if err != nil {
		return nil, fmt.Errorf("%w: the P-384 half", ErrKeys)
	}
	p, err := pair.NewPrivate(seed, key.PublicKey(), pair.Software(key))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeys, err)
	}
	seed = bytes.Clone(seed)
	return &halves{private: p, line: func() string {
		return plugin.EncodeIdentity(PluginName, append(append([]byte{lineSoftware}, seed...), key.Bytes()...))
	}}, nil
}

// PluginName is the name under which age finds this program: age-plugin-atoom.
const PluginName = "atoom"

// The first octet of an identity line's data says what follows.
const (
	lineSoftware = 1 // the seed (64), the P-384 private key (48)
	lineCard     = 2 // the seed (64), the P-384 point (97), the serial of the card (4, big-endian), its slot (1)
)

// parseLine reads the data of an identity line. card opens the card that it names.
func parseLine(ctx context.Context, data []byte, card func(context.Context, cardPlace) (*cardHalf, error)) (*halves, error) {
	switch {
	case len(data) == 1+seedSize+p384Size && data[0] == lineSoftware:
		return software(data[1:1+seedSize], data[1+seedSize:])
	case len(data) == 1+seedSize+pair.P384Size+5 && data[0] == lineCard:
		rest := data[1+seedSize:]
		half, err := card(ctx, cardPlace{serial: binary.BigEndian.Uint32(rest[pair.P384Size:]), slot: rest[pair.P384Size+4]})
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(half.public.Bytes(), rest[:pair.P384Size]) {
			return nil, fmt.Errorf("%w: the card holds another key than the one of this identity", ErrKeys)
		}
		return withCard(data[1:1+seedSize], half)
	}
	return nil, fmt.Errorf("%w: an identity line of another version", ErrKeys)
}

// withCard joins the seed with a half that stays on its card.
func withCard(seed []byte, half *cardHalf) (*halves, error) {
	p, err := pair.NewPrivate(seed, half.public, half.agree)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeys, err)
	}
	seed = bytes.Clone(seed)
	return &halves{private: p, line: func() string {
		data := append([]byte{lineCard}, seed...)
		data = append(data, half.public.Bytes()...)
		data = binary.BigEndian.AppendUint32(data, half.place.serial)
		return plugin.EncodeIdentity(PluginName, append(data, half.place.slot))
	}}, nil
}

// readRecord reads the public halves that somebody kept apart: {"version":1,"mlkem1024":"...","p384":"..."}.
func readRecord(raw []byte) (*pair.Public, error) {
	var r struct {
		Version   int    `json:"version"`
		MLKEM1024 []byte `json:"mlkem1024"`
		P384      []byte `json:"p384"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil || r.Version != 1 {
		return nil, fmt.Errorf("%w: no record of a pair, version 1", ErrKeys)
	}
	p, err := pair.NewPublic(r.MLKEM1024, r.P384)
	if err != nil {
		return nil, fmt.Errorf("%w: the record: %w", ErrKeys, err)
	}
	return p, nil
}

// seedPublic is the public ML-KEM key of a seed.
func seedPublic(seed []byte) ([]byte, error) {
	k, err := mlkem.NewDecapsulationKey1024(seed)
	if err != nil {
		return nil, fmt.Errorf("%w: the seed", ErrKeys)
	}
	return k.EncapsulationKey().Bytes(), nil
}
