# YubiKey 5A over direct USB: speed, and the PIN release on a real card

How long one operation of `key/yubikey` takes on a real YubiKey, and whether the PIN release works with one. Measured on 2026-12-27 with a test program that is in this repository, so it can be repeated.

## Result

- **The PIN release passed on a real card, in both directions.** A board with a simulated card opened the real one, and the real one opened another simulated board. The card ended locked and no PIN try was used.
- **The conformance kit of the key port passed on it:** 13 cases passed, none failed, 9 were skipped because the driver serves no RSA key and no root key.
- **A P-384 signature takes about 151 ms, a P-256 signature about 78 ms, a P-384 key agreement about 139 ms.**
- **Four callers get no more out of the card than one.** Together they got 6.9 P-384 signatures a second, and each call took about 0.57 s.

## Numbers

Milliseconds for one operation. p50 is the median; 95 and 99 of 100 operations took at most p95 and p99.

| Operation | Operations | p50 | p95 | p99 | Slowest |
| --- | --- | --- | --- | --- | --- |
| Sign, ES256 (P-256) | 200 | 77.5 | 79.7 | 80.5 | 80.7 |
| Sign, ES384 (P-384) | 200 | 151.4 | 155.1 | 157.2 | 157.6 |
| Agree, ECDH P-384 | 200 | 139.2 | 139.8 | 140.1 | 140.2 |
| Sign, ES384, four callers at once, each call | 40 | 568.9 | 575.4 | 582.5 | 582.5 |

The 40 signatures of the four callers took 5.757 s together.

## Method

| Item | Value |
| --- | --- |
| Card | YubiKey 5A, firmware 5.8.0, a test card with the factory PIN, PUK and management key |
| Keys | made on the card by the run, PIN once, touch never |
| Host | an arm64 board with four processors, Linux |
| Program | `key/yubikey` at commit [1e803a37](https://github.com/opwerm/atoom/tree/1e803a37e183eb53dd58cae02b823331922ea0ee), Go 1.27.5, over direct USB: no smart-card service and no library of the vendor |
| Run | [the workflow run](https://github.com/opwerm/atoom/actions/runs/52098441624), started by hand |

The time is the time of the call in the driver, in the same process, with no socket in between. It includes the work of the driver. The test checks every signature and every shared secret in software, outside the measured time, and fails when one is wrong. None was.

## Compared with the measurement of 2026-10-30

[That page](../../../yubikeypiv/docs/research/yubikey-piv-speed-and-sharing-2026-11-13.md) measured a YubiKey 5 Nano with the same firmware through two libraries, without a driver of atoom.

| Operation, p50 in ms | 2026-10-30, two libraries, 5 Nano | 2026-12-27, `key/yubikey`, 5A |
| --- | --- | --- |
| Sign, P-256 | 78.9 and 80.9 | 77.5 |
| Sign, P-384 | 146.0 and 147.9 | 151.4 |
| Agree, P-384 | 143.0 and 144.5 | 139.2 |
| Four callers, P-384, a second | 6.85 and 6.68 (2026-11-02) | 6.9 |

The medians of one operation are within 6 ms of each other. The card, the way to it and the program all differ, so the small differences say nothing about any one of them.

## What it does not show

- **One run, one card, one firmware, one board.**
- **The other side of the release was simulated.** Two real cards, and two machines with a network between them, were not tried.
- **Only `key/yubikey`.** The PIN release of `key/yubikeypiv` under the same contract has not run on a real card.
- **No touch, and no PIN for every signature.** With those the person, or the check of the PIN, adds its time.
- **No Ed25519 and no RSA:** the driver does not serve them. The older page has them.
- **No second program on the card.** Nothing else used it during the run.
- **The first operation after a start** was not measured apart.

## Repeat it

You need a YubiKey with firmware 5.7 or later that holds nothing of value, in factory state. The test writes keys to the slots 87, 90, 91, 93 and 94 and leaves them there. It changes no PIN and resets nothing. No smart-card service (pcscd, scdaemon) may hold the card.

```sh
cd key/yubikey
ATOOM_YUBIKEY_SERIAL=<serial> go test -tags atoom_card -count=1 -v -run '^TestRealCard(Release|Speed)?$' .
```

The run took about a minute and a half. [The README of the driver](../../README.md#tests) says what each test does.
