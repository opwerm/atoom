package pivtest

import (
	"encoding/binary"
	"strings"
	"testing"
)

// certificateWrite is the data of a PUT DATA of the certificate object id with n bytes of value, all zero.
func certificateWrite(id uint32, n int) []byte {
	length := binary.BigEndian.AppendUint16(nil, uint16(n&0xFFFF))
	return join([]byte{0x5C, 0x03}, binary.BigEndian.AppendUint32(nil, id)[1:], []byte{tagObject, 0x82}, length, make([]byte, n))
}

// chainSelected is a card that takes a PUT DATA.
func chainSelected(t *testing.T) *Card {
	t.Helper()
	c := newSelected(t, Options{})
	authenticate(t, c, AlgAES192, DefaultManagementKey)
	return c
}

func putPiece(cla byte, data []byte) []byte {
	if len(data) > 0xFF {
		return extended(cla, insPutData, 0x3F, 0xFF, data, -1)
	}
	return short(cla, insPutData, 0x3F, 0xFF, data, -1)
}

// wantReports says which commands the tripwire recorded, by a part of the reason of each, in order.
func wantReports(t *testing.T, c *Card, why ...string) {
	t.Helper()
	f := c.Forbidden()
	ok := len(f) == len(why)
	for i := 0; ok && i < len(f); i++ {
		ok = strings.Contains(f[i].Why, why[i])
	}
	if !ok {
		t.Errorf("Forbidden = %+v, want the reasons %q", f, why)
	}
}

const (
	otherObject = "not the certificate"
	vendorApp   = "of the vendor's own"
)

func TestALaterPieceOfACertificateThatBeginsWith5CIsNotReported(t *testing.T) {
	for name, at := range map[string][]byte{
		"5C and zeros":                 {0x5C},
		"5C 03 and no object's layout": {0x5C, 0x03, 0x5F, 0xFF, 0x01, 0x00},
		"shorter than an object's id":  {0x5C, 0x03, 0x01, 0x02, 0x03},
	} {
		t.Run(name, func(t *testing.T) {
			data := certificateWrite(ObjectSlot9C, 600)
			copy(data[200:], at)
			copy(data[400:], at)
			c := chainSelected(t)
			for _, apdu := range [][]byte{putPiece(claChain, data[:200]), putPiece(claChain, data[200:400]), putPiece(claPlain, data[400:])} {
				_, sw := send(t, c, apdu)
				wantSW(t, "a piece of the certificate", sw, swOK)
			}
			wantReports(t, c)
			// The last piece as short as the smallest the rule reads.
			send(t, c, putPiece(claChain, data[:200]))
			send(t, c, putPiece(claPlain, []byte{0x5C, 0, 0, 0, 0}))
			wantReports(t, c)
		})
	}
}

func TestTheTripwireStillReportsAForbiddenObjectInAChain(t *testing.T) {
	bad := certificateWrite(ObjectAttestation, 300)
	good := certificateWrite(ObjectSlot9C, 300)

	t.Run("named in the first piece, the chain whole", func(t *testing.T) {
		c := chainSelected(t)
		send(t, c, putPiece(claChain, bad[:200]))
		wantReports(t, c, otherObject)
		send(t, c, putPiece(claPlain, bad[200:]))
		wantReports(t, c, otherObject, otherObject) // the last piece once more, joined
	})
	t.Run("named in the first piece, the chain broken off", func(t *testing.T) {
		c := chainSelected(t)
		send(t, c, putPiece(claChain, bad[:200]))
		send(t, c, emptyVerify())
		wantReports(t, c, otherObject)
	})
	t.Run("the name split over two pieces", func(t *testing.T) {
		for split := 1; split < 5; split++ {
			c := chainSelected(t)
			send(t, c, putPiece(claChain, bad[:split]))
			send(t, c, putPiece(claPlain, bad[split:]))
			wantReports(t, c, otherObject)
		}
	})
	t.Run("an interleaved command, then the forbidden write", func(t *testing.T) {
		c := chainSelected(t)
		send(t, c, putPiece(claChain, good[:200]))
		send(t, c, emptyVerify())
		send(t, c, putPiece(claPlain, bad))
		wantReports(t, c, otherObject)
	})
	// A chain that its sender gave up is still open for the card, which takes a new write with the same header as its next piece.
	t.Run("a chain given up, then a forbidden write with the same header", func(t *testing.T) {
		for _, cla := range []byte{claPlain, claChain} {
			c := chainSelected(t)
			send(t, c, putPiece(claChain, good[:200]))
			send(t, c, putPiece(cla, bad[:200]))
			wantReports(t, c, otherObject)
		}
	})
	t.Run("another INS in the middle of a chain", func(t *testing.T) {
		c := chainSelected(t)
		send(t, c, putPiece(claChain, good[:200]))
		send(t, c, short(claChain, insSelect, 4, 0, ridVendor, -1))
		wantReports(t, c, vendorApp)

		c = chainSelected(t)
		send(t, c, short(claChain, insGetData, 0x3F, 0xFF, []byte{0x5C, 0x03}, -1))
		send(t, c, putPiece(claChain, bad[:200])) // the card refuses it and drops the chain
		wantReports(t, c, otherObject)

		c = chainSelected(t)
		send(t, c, putPiece(claChain, good[:200]))
		send(t, c, short(claChain, insImportKey, 0x3F, 0xFF, good[200:], -1))
		wantReports(t, c, "imports a key")
	})
	t.Run("another P1 or P2, or another CLA, in the middle of a chain", func(t *testing.T) {
		for _, apdu := range [][]byte{
			short(claChain, insPutData, 0x3F, 0x00, bad[:200], -1),
			short(0x80, insPutData, 0x3F, 0xFF, bad[:200], -1),
		} {
			c := chainSelected(t)
			send(t, c, putPiece(claChain, good[:200]))
			send(t, c, apdu)
			wantReports(t, c, otherObject)
		}
	})
}

// A SELECT is never long enough to need a chain, and the vendor's prefix is five fixed bytes: it is read in every piece.
func TestTheVendorsApplicationIsReportedInAnyPieceOfAChain(t *testing.T) {
	c := newSelected(t, Options{})
	send(t, c, short(claChain, insSelect, 4, 0, aidShort, -1))
	send(t, c, short(claPlain, insSelect, 4, 0, ridVendor, -1))
	wantReports(t, c, vendorApp)
}
