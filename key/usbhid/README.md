# key/usbhid

The passkey (FIDO) side of a security key: it finds the devices that have a FIDO HID interface, asks which key a person touches (each one blinks) and reads the serial, so that a program can tell which smart card is the same key. It changes nothing on a key. Pure Go, cgo off.

| | |
| --- | --- |
| Go module | `atoom.id/key/usbhid` (requires `golang.org/x/sys` and no atoom module) |
| Packages | `usbhid` (discovery from sysfs and the hidraw node), `usbhid/ctaphid` (the channel and the requests) and `usbhid/usbhidtest` (TEST-ONLY support: a simulated key on a virtual clock; no program imports it) |
| Platforms | Linux (amd64 and arm64). On any other system the module builds and `Discover` and `Candidate.Open` return `ErrNotSupported` |
| Documentation | the package comments (`go doc`), the doc comment of each name |
| Where it came from | [provenance](../../docs/provenance.md#key-usbhid) |

## Which key is touched

```go
found, err := usbhid.DiscoverHost(usbhid.Filter{})
// ...
ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // a deadline is required
defer cancel()

var keys []*ctaphid.Key
for _, c := range found {
	d, err := c.Open()
	if err != nil {
		return err
	}
	k, err := ctaphid.Open(ctx, d, ctaphid.Options{Allow: []ctaphid.Command{ctaphid.CommandSelection}})
	if err != nil {
		_ = d.Close()
		return err
	}
	defer k.Close()
	keys = append(keys, k)
}

s, err := ctaphid.SelectOne(ctx, keys...) // the keys blink
if err != nil {
	return err
}
for i, e := range s.Errs {
	if errors.Is(e, ctaphid.ErrStillWaiting) {
		fmt.Println("unplug the key at", found[i].PortPath, "and do not touch it")
	}
}
if len(s.Touched) != 1 {
	return errors.New("no choice")
}
serial, err := keys[s.Touched[0]].Serial(ctx)
```

For the passkey interface of a smart card candidate (`usbccid.Candidate`), give its `PortPath`, `Bus` and `Address` to the `usbhid.Filter`.

## What can be sent

- `CommandInfo` (authenticatorGetInfo) and `CommandSelection` (authenticatorSelection), each only when `Options.Allow` names it. Empty allows nothing. Neither takes a body.
- `Key.Serial` sends the vendor command 0x42, page 0, of the vendor whose command it is (USB vendor id 0x1050), and gives out only the number.
- CANCEL, by the library itself.

There is no way to send anything else: no raw frame, no WINK, no LOCK, no U2F message and no reset.

## A request is never left open

Whenever a call gives up while its request is open (the context ends, an error, `Close` from another goroutine, a panic of `onWait`), it sends CANCEL and reads the final answer for at most a second. A success stays a success. With no final answer the error is `ErrStillWaiting`: ask the person to unplug the key, and not to touch it. A program that is killed cannot cancel; the next one gets `ErrBusyElsewhere`, which unplugging the key ends.

## Rights

The program needs read and write on the `/dev/hidraw*` node of the key. On a system with systemd the person at the machine usually has them for a FIDO device; another user needs a udev rule.

## Tests

A test never opens a node under `/dev` and never reads the real `/sys/bus/usb`: `Discover` takes a made-up tree under `t.TempDir()`, the frame code runs over a socket pair, and the requests run against the simulated key of `usbhidtest`. The fuzz targets (the frames, the device information, the report descriptor) run on their seeds.

Not tried on a real key: that is a step of its own.
