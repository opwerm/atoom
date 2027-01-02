//go:build linux && !android && (amd64 || arm64)

package usbhid

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// maxAttrBytes is the most that is read of an attribute file; the values of sysfs that are read here are a few bytes.
	maxAttrBytes = 64
	// maxDescriptorBytes is the most that is read of a report descriptor: the kernel takes none longer than 4 KiB.
	maxDescriptorBytes = 4096
	classHID           = 0x03
)

// devicePath is the name sysfs gives a USB device in a port: the bus, a dash and the port numbers from the root hub down.
var devicePath = regexp.MustCompile(`^[0-9]+-[0-9]+(\.[0-9]+)*$`)

// hidName is the name of a HID device in sysfs: bus, vendor, product and a count, in hex.
var hidName = regexp.MustCompile(`^[0-9A-Fa-f]{4}:[0-9A-Fa-f]{4}:[0-9A-Fa-f]{4}\.[0-9A-Fa-f]{4}$`)

var hidrawName = regexp.MustCompile(`^hidraw[0-9]+$`)

// Discover reads a sysfs USB tree and returns the devices that have a FIDO HID interface with a hidraw node, in the order of
// bus, then device number. It opens no device node and sends nothing. devDir is the directory the NodePath of each candidate is
// derived from.
//
// The entries of sysfsDir may be symbolic links, and it follows them. Inside a device it accepts only real directories. Each
// attribute file is opened without following a link, with O_NONBLOCK, must be a regular file and is read to a bound. An entry
// whose files are missing or malformed is skipped and is not an error; only an unreadable sysfsDir is.
func Discover(sysfsDir, devDir string, f Filter) ([]Candidate, error) {
	if sysfsDir == "" || devDir == "" {
		return nil, errors.New("usbhid: Discover needs the sysfs directory and the device directory (DiscoverHost takes the real ones)")
	}
	entries, err := os.ReadDir(sysfsDir)
	if err != nil {
		return nil, fmt.Errorf("usbhid: read the sysfs USB tree: %w", err)
	}
	var out []Candidate
	for _, e := range entries {
		name := e.Name()
		if !devicePath.MatchString(name) || e.Type()&(fs.ModeDir|fs.ModeSymlink) == 0 {
			continue
		}
		if f.PortPath != "" && f.PortPath != name {
			continue
		}
		c, ok := describe(filepath.Join(sysfsDir, name), name, devDir)
		if !ok || (f.VendorID != 0 && f.VendorID != c.VendorID) || (f.Bus != 0 && f.Bus != c.Bus) ||
			(f.Address != 0 && f.Address != c.Address) {
			continue
		}
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b Candidate) int {
		if a.Bus != b.Bus {
			return a.Bus - b.Bus
		}
		if a.Address != b.Address {
			return a.Address - b.Address
		}
		return strings.Compare(a.PortPath, b.PortPath)
	})
	return out, nil
}

// DiscoverHost is Discover over the real directories of this machine. It reads sysfs and opens nothing. A test must never call
// it (see the package comment).
func DiscoverHost(f Filter) ([]Candidate, error) { return Discover(DefaultSysfsDir, DefaultDevDir, f) }

// describe reads one device directory. It returns false for a device that has no usable FIDO interface.
func describe(dir, name, devDir string) (Candidate, bool) {
	var c Candidate
	vid, ok1 := attrNumber(dir, "idVendor", 16)
	pid, ok2 := attrNumber(dir, "idProduct", 16)
	bus, ok3 := attrNumber(dir, "busnum", 10)
	dev, ok4 := attrNumber(dir, "devnum", 10)
	if !ok1 || !ok2 || !ok3 || !ok4 || bus == 0 || dev == 0 {
		return c, false
	}
	if portBus, _, _ := strings.Cut(name, "-"); portBus != strconv.FormatUint(uint64(bus), 10) {
		return c, false
	}
	c = Candidate{
		VendorID: uint16(vid), ProductID: uint16(pid), //nolint:gosec // attrNumber bounds them to 16 bits
		Bus: int(bus), Address: int(dev), PortPath: name,
		sysDir: dir, devDir: devDir,
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return c, false
	}
	re := regexp.MustCompile("^" + regexp.QuoteMeta(name) + `:[0-9]+\.[0-9]+$`)
	found := false
	for _, e := range entries {
		if !e.IsDir() || !re.MatchString(e.Name()) {
			continue
		}
		in := filepath.Join(dir, e.Name())
		class, ok := attrNumber(in, "bInterfaceClass", 16)
		if !ok || class != classHID {
			continue
		}
		num, ok := attrNumber(in, "bInterfaceNumber", 16)
		if !ok || (found && int(num) >= c.Interface) {
			continue
		}
		node, major, minor, ok := fidoNode(in)
		if !ok {
			continue
		}
		found = true
		c.Interface, c.NodePath, c.Major, c.Minor = int(num), filepath.Join(devDir, node), major, minor
	}
	return c, found
}

// fidoNode looks in an interface directory for a HID device with a FIDO report descriptor and one hidraw node.
func fidoNode(in string) (node string, major, minor uint32, ok bool) {
	for _, h := range subdirs(in, hidName) {
		hid := filepath.Join(in, h)
		desc, ok := readBounded(filepath.Join(hid, "report_descriptor"), maxDescriptorBytes)
		if !ok || !fidoDescriptor(desc) {
			continue
		}
		raw := filepath.Join(hid, "hidraw")
		nodes := subdirs(raw, hidrawName)
		if len(nodes) != 1 {
			continue
		}
		b, ok := readBounded(filepath.Join(raw, nodes[0], "dev"), maxAttrBytes)
		if !ok {
			continue
		}
		ma, mi, cut := strings.Cut(strings.TrimSpace(string(b)), ":")
		x, err1 := strconv.ParseUint(ma, 10, 32)
		y, err2 := strconv.ParseUint(mi, 10, 32)
		if !cut || err1 != nil || err2 != nil {
			continue
		}
		return nodes[0], uint32(x), uint32(y), true
	}
	return "", 0, 0, false
}

// subdirs lists the real directories of dir whose names match re, in the order of the names.
func subdirs(dir string, re *regexp.Regexp) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && re.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// attrNumber reads the number in file name of dir, in the given base, that fits in 16 bits.
func attrNumber(dir, name string, base int) (uint, bool) {
	b, ok := readBounded(filepath.Join(dir, name), maxAttrBytes)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(b)), base, 16)
	return uint(v), err == nil
}

// readBounded reads a regular file of at most limit bytes, without following a link and without blocking.
func readBounded(path string, limit int) ([]byte, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false
	}
	buf := make([]byte, limit+1)
	n := 0
	for n < len(buf) {
		m, err := unix.Read(fd, buf[n:])
		if err != nil {
			return nil, false
		}
		if m == 0 {
			break
		}
		n += m
	}
	if n > limit {
		return nil, false
	}
	return buf[:n], true
}
