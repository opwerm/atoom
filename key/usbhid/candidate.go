package usbhid

// The real directories. They are the defaults of DiscoverHost and nothing else: Discover takes its directories as parameters,
// and a test never passes these two (see the package comment).
const (
	// DefaultSysfsDir is the sysfs directory that lists the USB devices and their interfaces.
	DefaultSysfsDir = "/sys/bus/usb/devices"
	// DefaultDevDir is the directory of the hidraw nodes.
	DefaultDevDir = "/dev"
)

// Candidate is one USB device with a FIDO HID interface, as sysfs describes it. Holding a Candidate holds nothing: no node is
// opened. A Candidate that a program built by itself cannot be opened; only Discover makes one that can.
type Candidate struct {
	// VendorID and ProductID are the USB ids of the device.
	VendorID, ProductID uint16
	// Bus and Address are the bus number and the device number on that bus (sysfs busnum and devnum). The device number changes
	// each time the device enumerates.
	Bus, Address int
	// PortPath is the physical port path as sysfs names the device, for example "1-2.4".
	PortPath string
	// Interface is the number of the FIDO interface. If a device has several, the first by number.
	Interface int
	// NodePath is <dev dir>/hidrawN. The name is not trusted: Open compares Major and Minor.
	NodePath string
	// Major and Minor are the numbers of the character device that sysfs gives for the node.
	Major, Minor uint32

	// sysDir and devDir are what Discover read, so that Open can read it again.
	sysDir, devDir string
}

// Filter narrows what Discover returns. The zero Filter lets every candidate through. A field that is zero means any. PortPath,
// Bus and Address together name one USB device: the values of a smart card candidate of the same key.
type Filter struct {
	VendorID     uint16
	PortPath     string
	Bus, Address int
}

// Open opens the hidraw node of the candidate and checks that it is the device that was found. A candidate that changed since
// Discover is ErrWrongDevice.
func (c Candidate) Open() (*Device, error) { return openCandidate(c) }
