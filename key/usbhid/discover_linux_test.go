//go:build linux && !android && (amd64 || arm64)

package usbhid

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests never read the real sysfs tree and never open a node under /dev: every tree and every node is made under
// t.TempDir().

// fidoDesc is the usual report descriptor of a FIDO device.
var fidoDesc = []byte{
	0x06, 0xD0, 0xF1, 0x09, 0x01, 0xA1, 0x01, 0x09, 0x20, 0x15, 0x00, 0x26, 0xFF, 0x00, 0x75, 0x08, 0x95, 0x40, 0x81, 0x02,
	0x09, 0x21, 0x15, 0x00, 0x26, 0xFF, 0x00, 0x75, 0x08, 0x95, 0x40, 0x91, 0x02, 0xC0,
}

// keyboardDesc is the start of a boot keyboard: usage page 1.
var keyboardDesc = []byte{0x05, 0x01, 0x09, 0x06, 0xA1, 0x01, 0xC0}

func put(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// tree makes a sysfs tree of one device with a keyboard interface (0), a FIDO interface (1) and a smart card interface (2).
func tree(t *testing.T) (sys, dev string) {
	t.Helper()
	sys, dev = t.TempDir(), t.TempDir()
	d := filepath.Join(sys, "1-2.4")
	for name, v := range map[string]string{"idVendor": "1050", "idProduct": "0407", "busnum": "1", "devnum": "7"} {
		put(t, filepath.Join(d, name), []byte(v+"\n"))
	}
	iface := func(n, class, hid, node, devnum string, desc []byte) {
		in := filepath.Join(d, "1-2.4:1."+n)
		put(t, filepath.Join(in, "bInterfaceClass"), []byte(class+"\n"))
		put(t, filepath.Join(in, "bInterfaceNumber"), []byte("0"+n+"\n"))
		if hid == "" {
			return
		}
		put(t, filepath.Join(in, hid, "report_descriptor"), desc)
		put(t, filepath.Join(in, hid, "hidraw", node, "dev"), []byte(devnum+"\n"))
	}
	iface("0", "03", "0003:1050:0407.0001", "hidraw0", "243:0", keyboardDesc)
	iface("1", "03", "0003:1050:0407.0002", "hidraw1", "243:1", fidoDesc)
	iface("2", "0b", "", "", "", nil)
	return sys, dev
}

func found(t *testing.T, sys, dev string, f Filter) []Candidate {
	t.Helper()
	c, err := Discover(sys, dev, f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDiscoverFindsTheFIDOInterface(t *testing.T) {
	sys, dev := tree(t)
	got := found(t, sys, dev, Filter{})
	if len(got) != 1 {
		t.Fatalf("%d candidates", len(got))
	}
	want := Candidate{
		VendorID: 0x1050, ProductID: 0x0407, Bus: 1, Address: 7, PortPath: "1-2.4", Interface: 1,
		NodePath: filepath.Join(dev, "hidraw1"), Major: 243, Minor: 1,
		sysDir: filepath.Join(sys, "1-2.4"), devDir: dev,
	}
	if got[0] != want {
		t.Errorf("got %+v\nwant %+v", got[0], want)
	}
}

func TestDiscoverFilter(t *testing.T) {
	sys, dev := tree(t)
	for _, f := range []Filter{{VendorID: 0x1050}, {PortPath: "1-2.4"}, {PortPath: "1-2.4", Bus: 1, Address: 7}} {
		if got := found(t, sys, dev, f); len(got) != 1 {
			t.Errorf("%+v: %d", f, len(got))
		}
	}
	// The same port with another device number is another plug: not the key of the smart card candidate.
	for _, f := range []Filter{{VendorID: 1}, {PortPath: "1-3"}, {Bus: 2}, {PortPath: "1-2.4", Bus: 1, Address: 8}} {
		if got := found(t, sys, dev, f); len(got) != 0 {
			t.Errorf("%+v: %d", f, len(got))
		}
	}
}

func TestDiscoverSkips(t *testing.T) {
	const hid = "1-2.4:1.1/0003:1050:0407.0002/"
	cases := map[string]func(t *testing.T, d string){
		"no FIDO usage page": func(t *testing.T, d string) { put(t, filepath.Join(d, hid+"report_descriptor"), keyboardDesc) },
		"interface class is not HID": func(t *testing.T, d string) {
			put(t, filepath.Join(d, "1-2.4:1.1/bInterfaceClass"), []byte("ff\n"))
		},
		"no node number": func(t *testing.T, d string) { put(t, filepath.Join(d, hid+"hidraw/hidraw1/dev"), []byte("x\n")) },
		"descriptor too long": func(t *testing.T, d string) {
			put(t, filepath.Join(d, hid+"report_descriptor"), append(append([]byte{}, fidoDesc...), make([]byte, maxDescriptorBytes)...))
		},
		"bus disagrees": func(t *testing.T, d string) { put(t, filepath.Join(d, "busnum"), []byte("2\n")) },
		"no vendor":     func(t *testing.T, d string) { put(t, filepath.Join(d, "idVendor"), []byte("\n")) },
		"attribute is a link": func(t *testing.T, d string) {
			p := filepath.Join(d, "devnum")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(d, "busnum"), p); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			sys, dev := tree(t)
			change(t, filepath.Join(sys, "1-2.4"))
			if got := found(t, sys, dev, Filter{}); len(got) != 0 {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestDiscoverArguments(t *testing.T) {
	if _, err := Discover("", "x", Filter{}); err == nil {
		t.Error("no sysfs directory")
	}
	if _, err := Discover(filepath.Join(t.TempDir(), "none"), "x", Filter{}); err == nil {
		t.Error("unreadable sysfs directory")
	}
}

// aFile lets openChecked run without a character device: the node is a regular file under t.TempDir().
func aFile(st *unix.Stat_t) error {
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ErrNotHIDNode
	}
	return nil
}

func candidate(t *testing.T) (Candidate, string) {
	t.Helper()
	sys, dev := tree(t)
	put(t, filepath.Join(dev, "hidraw1"), nil)
	return found(t, sys, dev, Filter{})[0], sys
}

func TestOpenRefusesWhatIsNotTheNode(t *testing.T) {
	c, _ := candidate(t)
	// The real check: a regular file is no character device, whatever its name says.
	if _, err := c.Open(); !errors.Is(err, ErrNotHIDNode) {
		t.Errorf("a regular file: %v", err)
	}
	// A link is not followed.
	if err := os.Remove(c.NodePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), c.NodePath); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Open(); !errors.Is(err, ErrNotHIDNode) {
		t.Errorf("a link: %v", err)
	}
	if err := os.Remove(c.NodePath); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Open(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no node: %v", err)
	}
}

func TestOpenReadsSysfsAgain(t *testing.T) {
	c, sys := candidate(t)
	d, err := openChecked(c, aFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal("second close:", err)
	}
	put(t, filepath.Join(sys, "1-2.4", "devnum"), []byte("8\n"))
	if _, err := openChecked(c, aFile); !errors.Is(err, ErrWrongDevice) {
		t.Errorf("a new device number: %v", err)
	}
	if _, err := openChecked(Candidate{NodePath: c.NodePath}, aFile); !errors.Is(err, ErrWrongDevice) {
		t.Errorf("a candidate of the program's own: %v", err)
	}
}
