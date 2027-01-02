package ctaphid

import (
	"encoding/binary"

	"atoom.id/key/usbhid/internal/wire"
)

// The CTAPHID command bytes this package knows. hidInit, hidCBOR, hidCancel and hidDeviceInfo are all it sends; hidKeepalive
// and hidError it only receives. A test over the source holds this list.
const (
	hidInit       byte = 0x06
	hidCBOR       byte = 0x10
	hidCancel     byte = 0x11
	hidKeepalive  byte = 0x3B
	hidError      byte = 0x3F
	hidDeviceInfo byte = 0x42 // the vendor command that reads the device information, page by page
)

// The error codes of a CTAPHID ERROR that are told apart.
const (
	errInvalidCmd  byte = 0x01
	errChannelBusy byte = 0x06
)

const (
	frameSize = wire.FrameSize
	// initData and contData are the data bytes of the first and of a following frame of a message.
	initData = frameSize - 7
	contData = frameSize - 5
	// maxMessage is the longest message CTAPHID can carry: the first frame and 128 that follow.
	maxMessage = initData + 128*contData
	// initFlag marks the first frame of a message in its command byte.
	initFlag = 0x80
	// broadcast is the channel of a program that has none yet.
	broadcast = 0xFFFFFFFF
)

// newFrame makes the one frame of a message. Every message this package sends fits in one: a longer payload is a fault of the
// package.
func newFrame(channel uint32, cmd byte, payload []byte) *[frameSize]byte {
	if len(payload) > initData {
		panic("ctaphid: a message of more than one frame")
	}
	var f [frameSize]byte
	binary.BigEndian.PutUint32(f[:4], channel)
	f[4] = cmd | initFlag
	binary.BigEndian.PutUint16(f[5:7], uint16(len(payload))) //nolint:gosec // at most initData
	copy(f[7:], payload)
	return &f
}

// message is one answer of the key.
type message struct {
	cmd  byte
	data []byte
}

// assembler puts the frames of one channel together into messages.
type assembler struct {
	open bool
	cmd  byte
	want int
	seq  byte
	buf  []byte
}

// feed takes one frame of the channel (frameSize bytes). done is true when a message is complete. A continuation frame with no
// message open is a rest of an earlier one and is ignored.
func (a *assembler) feed(f []byte) (m message, done bool, err error) {
	if len(f) != frameSize {
		return message{}, false, ErrProtocol
	}
	if f[4]&initFlag == 0 {
		if !a.open {
			return message{}, false, nil
		}
		if f[4] != a.seq {
			a.open = false
			return message{}, false, ErrProtocol
		}
		a.seq++
		a.buf = append(a.buf, f[5:5+min(a.want-len(a.buf), contData)]...)
		return a.check()
	}
	cmd := f[4] &^ initFlag
	// An error ends whatever was open; anything else in the middle of a message is not allowed.
	if a.open && cmd != hidError {
		a.open = false
		return message{}, false, ErrProtocol
	}
	n := int(binary.BigEndian.Uint16(f[5:7]))
	if n > maxMessage {
		return message{}, false, ErrProtocol
	}
	a.open, a.cmd, a.want, a.seq = true, cmd, n, 0
	a.buf = append(make([]byte, 0, n), f[7:7+min(n, initData)]...)
	return a.check()
}

func (a *assembler) check() (message, bool, error) {
	if len(a.buf) < a.want {
		return message{}, false, nil
	}
	a.open = false
	return message{cmd: a.cmd, data: a.buf}, true, nil
}
