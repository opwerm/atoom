// Package yubikeypivtest is FOR TESTS ONLY. No program may import it outside its tests. The check of this repository that keeps test
// support out of programs covers this repository and no other: a repository that uses the package has to hold the rule itself.
//
// It runs a real yubikeypiv.Service over a simulated card in the place of PC/SC. It cannot reach a real card.
package yubikeypivtest

import (
	"atoom.id/key/yubikeypiv"
	"atoom.id/key/yubikeypiv/internal/card/cardtest"
)

// PIN is the PIN of a Card.
const PIN = "123456"

// Card is one simulated card in factory state.
type Card struct{ card *cardtest.Card }

// New makes a card.
func New() *Card { return &Card{card: cardtest.New()} }

// Options are o for a driver over the card: its serial, its way to the card, and keys made as they are asked for.
func (c *Card) Options(o yubikeypiv.Options) yubikeypiv.Options {
	o.Open, o.Serial, o.AllowFactoryDefaults = c.card.Opener(), c.card.SerialNo, true
	return o
}
