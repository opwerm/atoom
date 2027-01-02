package ctaphid_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"atoom.id/key/usbhid/ctaphid"
	"atoom.id/key/usbhid/usbhidtest"
)

func TestSerial(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{Serial: 31415926})
	n, err := k.Serial(newCtx(t))
	if err != nil || n != 31415926 {
		t.Fatal(n, err)
	}
	wantSent(t, sim, sentInit, sentInfo)
	if m := sim.Sent()[1]; !bytes.Equal(m.Data, []byte{0}) {
		t.Errorf("the page asked for is %#x", m.Data)
	}
}

// Serial needs no entry in Allow.
func TestSerialWithNothingAllowed(t *testing.T) {
	clock := usbhidtest.NewClock()
	sim := usbhidtest.NewKey(clock, usbhidtest.Spec{})
	k, err := ctaphid.Open(newCtx(t), sim.Device(), ctaphid.Options{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.Close() }()
	if _, err := k.Serial(newCtx(t)); err != nil {
		t.Error(err)
	}
}

func TestNoSerial(t *testing.T) {
	specs := map[string]usbhidtest.Spec{
		"no such command":   {NoSerial: true},
		"empty":             {DeviceInfo: []byte{}},
		"no serial field":   {DeviceInfo: []byte{3, 1, 1, 2}},
		"wrong total":       {DeviceInfo: []byte{9, 2, 4, 1, 2, 3, 4}},
		"serial too short":  {DeviceInfo: []byte{5, 2, 3, 1, 2, 3}},
		"serial zero":       {DeviceInfo: []byte{6, 2, 4, 0, 0, 0, 0}},
		"serial twice":      {DeviceInfo: []byte{12, 2, 4, 1, 2, 3, 4, 2, 4, 1, 2, 3, 4}},
		"field past end":    {DeviceInfo: []byte{9, 2, 4, 1, 2, 3, 4, 5, 9, 1}},
		"tag with no size":  {DeviceInfo: []byte{7, 2, 4, 1, 2, 3, 4, 5}},
		"long form unused":  {DeviceInfo: []byte{7, 2, 0x81, 4, 1, 2, 3, 4}},
		"two length bytes":  {DeviceInfo: []byte{8, 2, 0x82, 0, 4, 1, 2, 3, 4}},
		"cut long form":     {DeviceInfo: []byte{2, 2, 0x81}},
		"indefinite length": {DeviceInfo: []byte{2, 2, 0x80}},
		"wrong order":       {WrongOrder: false, DeviceInfo: []byte{1}},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			k, _ := open(t, spec)
			if n, err := k.Serial(newCtx(t)); !errors.Is(err, ctaphid.ErrNoSerial) || n != 0 {
				t.Error(n, err)
			}
		})
	}
}

func TestSerialOfAnotherVendorIsNotAsked(t *testing.T) {
	k, sim := open(t, usbhidtest.Spec{VendorID: 0x1209})
	if _, err := k.Serial(newCtx(t)); !errors.Is(err, ctaphid.ErrNoSerial) {
		t.Fatal(err)
	}
	wantSent(t, sim, sentInit)
}

func TestSerialCancelled(t *testing.T) {
	for _, c := range []struct {
		delay time.Duration
		want  error
	}{{ctaphid.CancelWait / 2, nil}, {2 * ctaphid.CancelWait, ctaphid.ErrStillWaiting}} {
		t.Run(c.delay.String(), func(t *testing.T) {
			k, sim := open(t, usbhidtest.Spec{Delay: c.delay})
			ctx := newCtx(t)
			sim.OnFrame(func(int) { ctx.end(context.Canceled) })
			n, err := k.Serial(ctx)
			if !errors.Is(err, c.want) || (c.want == nil && n == 0) {
				t.Error(n, err)
			}
			wantSent(t, sim, sentInit, sentInfo, sentCancel)
		})
	}
}
