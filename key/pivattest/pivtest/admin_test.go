package pivtest

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func resetRetryCmd(puk, pin string) []byte {
	return short(0, insResetRetry, 0, refPIN, join(pad(puk), pad(pin)), -1)
}

func putDataCmd(id uint32, object []byte) []byte {
	return extended(0, insPutData, 0x3F, 0xFF, join([]byte{0x5C, 0x03}, binary.BigEndian.AppendUint32(nil, id)[1:], object), -1)
}

func deleteKeyCmd(slot byte) []byte { return []byte{0, insMoveKey, 0xFF, slot} }

func TestResetRetryCounter(t *testing.T) { // assumed: R47
	c := newSelected(t, Options{})
	for range 3 {
		qaSWOf(t, c, verifyCmd("000000"))
	}
	wantSW(t, "a blocked PIN", qaSWOf(t, c, verifyCmd(DefaultPIN)), swBlocked)
	wantSW(t, "P1", qaSWOf(t, c, short(0, insResetRetry, 1, refPIN, join(pad(DefaultPUK), pad("654321")), -1)), swWrongP1P2)
	wantSW(t, "P2", qaSWOf(t, c, short(0, insResetRetry, 0, refPUK, join(pad(DefaultPUK), pad("654321")), -1)), swRefNotFound)
	wantSW(t, "the length", qaSWOf(t, c, short(0, insResetRetry, 0, refPIN, pad(DefaultPUK), -1)), swWrongLength)
	wantSW(t, "a short PIN", qaSWOf(t, c, resetRetryCmd(DefaultPUK, "1234")), swWrongData)
	wantSW(t, "a wrong PUK", qaSWOf(t, c, resetRetryCmd("00000000", "654321")), 0x63C2)
	wantSW(t, "the PUK", qaSWOf(t, c, resetRetryCmd(DefaultPUK, "654321")), swOK)
	if data, _ := send(t, c, metadataCmd(refPIN)); !bytes.Equal(data, []byte{1, 1, 0xFF, 5, 1, 0, 6, 2, 3, 3}) {
		t.Errorf("PIN metadata %x", data)
	}
	if data, _ := send(t, c, metadataCmd(refPUK)); !bytes.Equal(data, []byte{1, 1, 0xFF, 5, 1, 1, 6, 2, 3, 3}) {
		t.Errorf("PUK metadata %x", data)
	}
	wantSW(t, "the new PIN", qaSWOf(t, c, verifyCmd("654321")), swOK)
	for _, want := range []uint16{0x63C2, 0x63C1, 0x63C0, swBlocked} {
		wantSW(t, "a wrong PUK", qaSWOf(t, c, resetRetryCmd("00000000", "111111")), want)
	}
	wantSW(t, "a blocked PUK, the right value", qaSWOf(t, c, resetRetryCmd(DefaultPUK, "111111")), swBlocked)
}

func TestPutDataStoresAndRemovesAnObject(t *testing.T) { // assumed: R48
	c := newSelected(t, Options{})
	object := tlv(tagObject, tlv(0x70, []byte("bytes")))
	wantSW(t, "with no management key", qaSWOf(t, c, putDataCmd(ObjectSlot9A, object)), swSecurity)
	wantSW(t, "P1", qaSWOf(t, c, short(0, insPutData, 0x3E, 0xFF, object, -1)), swWrongP1P2)
	authenticate(t, c, AlgAES192, DefaultManagementKey)
	wantSW(t, "PUT DATA", qaSWOf(t, c, putDataCmd(ObjectSlot9A, object)), swOK)
	if data, sw := send(t, c, getDataCmd(ObjectSlot9A, 0)); sw != swOK || !bytes.Equal(data, object) {
		t.Errorf("GET DATA: %x %04X", data, sw)
	}
	wantSW(t, "no 53", qaSWOf(t, c, putDataCmd(ObjectSlot9A, tlv(0x54, []byte{1}))), swWrongData)
	wantSW(t, "a rest", qaSWOf(t, c, putDataCmd(ObjectSlot9A, append(tlv(tagObject, []byte{1}), 0))), swWrongData)
	wantSW(t, "the largest", qaSWOf(t, c, putDataCmd(ObjectSlot9C, bigObject(maxObject+4))), swOK)
	wantSW(t, "too large", qaSWOf(t, c, putDataCmd(ObjectSlot9C, bigObject(maxObject+5))), swNoSpace)
	wantSW(t, "an empty 53", qaSWOf(t, c, putDataCmd(ObjectSlot9A, []byte{tagObject, 0})), swOK)
	wantSW(t, "GET DATA of a removed object", qaSWOf(t, c, getDataCmd(ObjectSlot9A, 0)), swNotFound)
	RequireNoForbidden(t, c)
}

func TestDeleteKey(t *testing.T) { // assumed: R49
	c := newSelected(t, Options{})
	wantSW(t, "with no management key", qaSWOf(t, c, deleteKeyCmd(0x9A)), swSecurity)
	authenticate(t, c, AlgAES192, DefaultManagementKey)
	wantSW(t, "an empty slot", qaSWOf(t, c, deleteKeyCmd(0x9A)), swRefNotFound)
	wantSW(t, "GENERATE", qaSWOf(t, c, generateCmd(0x9A, AlgECCP384)), swOK)
	wantSW(t, "a move", qaSWOf(t, c, []byte{0, insMoveKey, 0x82, 0x9A}), swWrongP1P2)
	wantSW(t, "data", qaSWOf(t, c, short(0, insMoveKey, 0xFF, 0x9A, []byte{1}, -1)), swWrongLength)
	wantSW(t, "DELETE KEY", qaSWOf(t, c, deleteKeyCmd(0x9A)), swOK)
	wantSW(t, "GET METADATA of the slot", qaSWOf(t, c, metadataCmd(0x9A)), swRefNotFound)
	RequireNoForbidden(t, c)
	old := newSelected(t, Options{Firmware: [3]byte{5, 4, 3}})
	wantSW(t, "firmware 5.4.3", qaSWOf(t, old, deleteKeyCmd(0x9A)), swInsNotAllowed)
}

// The tripwire records what would touch the attestation slot, an object that is not the certificate of a key slot, and the application of
// the card's configuration, whatever the card answers.
func TestTheTripwireRecordsTheAttestationSlotOtherObjectsAndTheConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		apdu []byte
		why  string
	}{
		{"GENERATE in f9", generateCmd(0xF9, AlgECCP384), "attestation key"},
		{"DELETE KEY of f9", deleteKeyCmd(0xF9), "attestation key"},
		{"MOVE KEY to f9", []byte{0, insMoveKey, 0xF9, 0x9A}, "attestation key"},
		{"PUT DATA of the attestation certificate", putDataCmd(ObjectAttestation, []byte{tagObject, 0}), "not the certificate"},
		{"PUT DATA of the flags of a stored management key", putDataCmd(0x5FFF00, []byte{tagObject, 0}), "not the certificate"},
		{"PUT DATA of a stored management key", putDataCmd(0x5FC109, []byte{tagObject, 0}), "not the certificate"},
		{"PUT DATA after the last retired slot", putDataCmd(ObjectRetired1+20, []byte{tagObject, 0}), "not the certificate"},
		{"SELECT of the management application", short(0, insSelect, 4, 0, []byte{0xA0, 0, 0, 5, 0x27, 0x47, 0x11, 0x17}, 0), "of the vendor's own"},
	} {
		c := newSelected(t, Options{})
		authenticate(t, c, AlgAES192, DefaultManagementKey)
		qaSWOf(t, c, tc.apdu)
		if f := c.Forbidden(); len(f) != 1 || !strings.Contains(f[0].Why, tc.why) {
			t.Errorf("%s: %+v", tc.name, f)
		}
	}
}
