package yubikey

import (
	"bytes"
	"testing"

	cardv1alpha1 "atoom.id/key/gen/atoom/key/card/v1alpha1"
	"atoom.id/key/pivattest/pivtest"
)

// A certificate object may be written into a slot that holds no key, as a placeholder: the slot stays empty for the driver, a session
// starts, MakeKey and Ensure make the key there, and the object stays as it was.
func TestAPlaceholderCertificateBeforeTheKey(t *testing.T) {
	for name, makeIt := range map[string]func(t *testing.T, r running){
		"MakeKey": func(t *testing.T, r running) {
			if _, err := r.makeKey("root", factoryManagementKey); err != nil {
				t.Fatal(err)
			}
		},
		"Ensure": func(t *testing.T, r running) {
			if !r.ensure(t, "root", ES384).GetCreated() {
				t.Fatal("no key was made")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			c := w.addCard(pivtest.Options{}, attestAs{})
			o := cardOptions()
			o.AllowFactoryDefaults = true
			first := w.run(o)
			placeholder := []byte("taken: the root key comes here")
			if err := first.writeCertificate(&cardv1alpha1.WriteCertificateRequest{Slot: "9c", Certificate: placeholder, ManagementKey: bytes.Clone(factoryManagementKey)}); err != nil {
				t.Fatal(err)
			}
			if err := first.s.Close(); err != nil {
				t.Fatal(err)
			}
			r := w.run(o)
			if s := slotState(t, r.describe(t), "9c"); s.GetKey() != no || s.GetServed() {
				t.Fatalf("slot 9c with a placeholder: %v", s)
			}
			puts := countINS(c.card, 0xDB)
			makeIt(t, r)
			if s := slotState(t, r.describe(t), "9c"); s.GetKey() != yes || !s.GetServed() {
				t.Errorf("slot 9c: %v", s)
			}
			got, err := r.readCertificate("9c")
			if err != nil || !bytes.Equal(got, placeholder) || countINS(c.card, 0xDB) != puts {
				t.Errorf("the object after the key was made: %q, %v", got, err)
			}
		})
	}
}
