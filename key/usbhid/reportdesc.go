package usbhid

// usagePageFIDO is the HID usage page of the FIDO Alliance.
const usagePageFIDO = 0xF1D0

// fidoDescriptor reports whether the HID report descriptor b has a top-level collection of the FIDO usage page and uses no
// report ids. An item that runs past the end makes the whole descriptor not one: nothing is guessed. A device with numbered
// reports is refused, because the frames of this module have no report number.
func fidoDescriptor(b []byte) bool {
	const (
		longItem      = 0xFE
		tagUsagePage  = 0x04 // the prefix with the size bits cleared
		tagReportID   = 0x84
		tagCollection = 0xA0
		tagEnd        = 0xC0
	)
	var page uint32
	depth, found := 0, false
	for i := 0; i < len(b); {
		prefix := b[i]
		if prefix == longItem {
			if i+2 >= len(b) {
				return false
			}
			i += 3 + int(b[i+1])
			if i > len(b) {
				return false
			}
			continue
		}
		size := int(prefix & 3)
		if size == 3 {
			size = 4
		}
		if i+1+size > len(b) {
			return false
		}
		var v uint32
		for j := size - 1; j >= 0; j-- {
			v = v<<8 | uint32(b[i+1+j])
		}
		switch prefix & 0xFC {
		case tagUsagePage:
			page = v
		case tagReportID:
			return false
		case tagCollection:
			if depth == 0 && page == usagePageFIDO {
				found = true
			}
			depth++
		case tagEnd:
			if depth == 0 {
				return false
			}
			depth--
		}
		i += 1 + size
	}
	return found && depth == 0
}
