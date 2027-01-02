# 0107. A look at one card is a handle in Go

Status: accepted, 2027-01-02 (the owner's decision). Makes exceptions to [0009](0009-connectrpc-in-process.md), [0026](0026-one-yubikey-driver-over-direct-usb.md) and [0033](0033-the-card-driver-lives-in-atoom.md), for the handle below and for nothing else.

## Context

A person looks at a card before anything is set up: which card it is, which slots hold keys, how many tries are left, whether it carries an attestation certificate. The driver does not serve such a card as it is found: it wants the card's serial and declared purposes, and it refuses old firmware and a missing certificate.

## Decision

1. **`yubikey.OpenCard` gives a `CardHandle` on one card.** It is a Go call with no proto and no service. It reads only: no method of it changes the card or spends a try. It takes no PIN.
2. **The USB port alone may name the card.** The handle then keeps to the serial that it read, and refuses a card that gives none.
3. **No firmware floor for looking.** The card must know GET SERIAL, which is firmware 5.0.3. The firmware is reported. What an old card cannot say is "unclear", never "empty".

## What it excepts

- 0009: "A consumer calls a port or a block **through its generated client, always**, also when the driver runs in the same process and is written in the same language." The handle is called directly. It is no port.
- 0033, rule 5 makes the operations on the card beyond the key port "a contract of their own: the proto package `atoom.key.card.v1alpha1`, service `CardService`", and does not take "a Go API of the driver with no proto, contrary to 0009". The handle is such an API.
- 0026: "This driver always requires the serial". The handle may take the port.
- 0033, rule 7: "One card for each driver instance, chosen by the card's serial". The handle may be chosen by the port alone.
- 0026: "This driver refuses a card below it" (the firmware floor of 5.7). The handle looks at such a card.

The driver and `CardService` keep all five as they are.

## Why

The caller runs in the same process, on the same machine as the card, before a host has settings for it. A socket or a service for this would be a new door to the card, with its own rule of who may pass. A direct call opens none.

## Consequences

- A second way to reach a card lives in the module. A test holds the list of commands that it sends.
- The handle and a driver cannot hold the same card at one time.
- What the handle returns is what the card says. Nothing of it is verified.

## What would change it

A caller in another language, or in another process. Then the look becomes calls of a contract in proto, served under a host's rule.

## Options not taken

- **Calls in `CardService`.** The service belongs to a driver that has its card, its serial and its floor. Looking comes before that.
- **A proto of its own with the in-memory transport of 0009.** It adds a contract and stubs that only one Go caller would use.
