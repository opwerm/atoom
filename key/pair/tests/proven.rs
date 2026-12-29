//! The proven form: the vectors that the Go twin runs too, and what a caller or a host can do wrong.

use std::cell::{Cell, RefCell};
use std::rc::Rc;

use atoom_key_pair::{
    AgreeError, ENCAPSULATED_SIZE, Error, FORM_PROVEN, MAX_KEY_SIZE, MLKEM1024_SIZE, OVERHEAD,
    P384_SIZE, Private, Public, Sealed, Software, Zeroizing,
};
use serde::Deserialize;

#[derive(Deserialize)]
struct Vectors {
    form: String,
    pairs: Pairs,
    opens: Vec<Vector>,
    refused: Vec<Vector>,
}

#[derive(Deserialize)]
struct Pairs {
    a: Keys,
    b: Keys,
    /// The agreement of `a` and `c` begins with a zero octet.
    c: Keys,
}

#[derive(Deserialize)]
struct Keys {
    mlkem1024_seed: String,
    p384_private: String,
    public: String,
    label: String,
}

#[derive(Deserialize)]
struct Vector {
    name: String,
    maker: String,
    recipient: String,
    binding: String,
    #[serde(default)]
    key: String,
    encapsulated: String,
    sealed: String,
}

fn hex(text: &str) -> Vec<u8> {
    hex::decode(text).unwrap()
}

fn vectors() -> Vectors {
    serde_json::from_str(include_str!("../testdata/proven-v1/vectors.json")).unwrap()
}

type Answer = Result<Zeroizing<Vec<u8>>, AgreeError>;
type Own = Private<Box<dyn Fn(&[u8; P384_SIZE]) -> Answer>>;
/// The points that a pair was asked to agree with, in order.
type Asked = Rc<RefCell<Vec<Vec<u8>>>>;

impl Keys {
    fn seed(&self) -> [u8; 64] {
        hex(&self.mlkem1024_seed).try_into().unwrap()
    }

    fn half(&self) -> Software {
        Software::new(&hex(&self.p384_private).try_into().unwrap()).unwrap()
    }

    fn public(&self) -> Public {
        Public::parse(&hex(&self.public)).unwrap()
    }

    fn own(&self) -> Own {
        self.counted().0
    }

    fn counted(&self) -> (Own, Asked) {
        let half = self.half();
        self.with(move |_, peer| half.agree(peer))
    }

    /// The pair with a function of the test in place of its card. It gets the number of the call, from 1.
    fn with(&self, answer: impl Fn(usize, &[u8; P384_SIZE]) -> Answer + 'static) -> (Own, Asked) {
        let asked = Asked::default();
        let log = asked.clone();
        let agree = move |peer: &[u8; P384_SIZE]| {
            log.borrow_mut().push(peer.to_vec());
            let call = log.borrow().len();
            answer(call, peer)
        };
        let p384 = self.half().public_key();
        let own = Private::new(&self.seed(), &p384, Box::new(agree) as Box<_>).unwrap();
        assert_eq!(own.public(), &self.public());
        (own, asked)
    }
}

fn refused(result: Result<Zeroizing<Vec<u8>>, Error>) -> bool {
    matches!(result, Err(Error::Open))
}

/// The vectors are never edited: a change that fails them is a change of the form, which gets a new name and a new directory.
#[test]
fn the_vectors() {
    let v = vectors();
    assert_eq!(
        (v.form.as_str(), v.opens.len(), v.refused.len()),
        (FORM_PROVEN, 4, 9)
    );
    let pair = |name: &str| match name {
        "a" => &v.pairs.a,
        "b" => &v.pairs.b,
        "c" => &v.pairs.c,
        _ => panic!("no pair {name}"),
    };
    for keys in [&v.pairs.a, &v.pairs.b, &v.pairs.c] {
        assert_eq!(keys.own().public().label(), keys.label);
    }
    let open = |c: &Vector| {
        pair(&c.recipient).own().open_from(
            &pair(&c.maker).public(),
            &hex(&c.binding),
            &hex(&c.encapsulated),
            &hex(&c.sealed),
        )
    };
    for c in &v.opens {
        assert_eq!(open(c).unwrap()[..], hex(&c.key), "{}", c.name);
    }
    for c in &v.refused {
        assert!(refused(open(c)), "{}", c.name);
    }
}

#[test]
fn what_one_pair_seals_the_other_opens() {
    let v = vectors();
    let (a, b) = (&v.pairs.a, &v.pairs.b);
    for (maker, recipient) in [(a, b), (b, a), (a, a)] {
        let (from, to) = (maker.own(), recipient.own());
        for length in [1, 32, MAX_KEY_SIZE] {
            let key = vec![0x5a; length];
            let one = from.seal_to(to.public(), b"b", &key).unwrap();
            let two = from.seal_to(to.public(), b"b", &key).unwrap();
            assert_eq!(
                (one.encapsulated.len(), one.sealed.len()),
                (ENCAPSULATED_SIZE, length + OVERHEAD)
            );
            assert!(one.encapsulated != two.encapsulated && one.sealed != two.sealed);
            let open = |binding: &[u8]| {
                to.open_from(from.public(), binding, &one.encapsulated, &one.sealed)
            };
            assert_eq!(open(b"b").unwrap()[..], key);
            assert!(refused(open(b"c")));
        }
    }
}

/// One agreement to seal and two to open, each with the point that the page says.
#[test]
fn the_agreements() {
    let v = vectors();
    let (maker, made) = v.pairs.a.counted();
    let (recipient, opened) = v.pairs.b.counted();

    let sealed = maker.seal_to(recipient.public(), b"b", &[1; 32]).unwrap();
    assert_eq!(*made.borrow(), [recipient.public().p384().to_vec()]);
    assert!(opened.borrow().is_empty());

    recipient
        .open_from(maker.public(), b"b", &sealed.encapsulated, &sealed.sealed)
        .unwrap();
    let fresh = sealed.encapsulated[MLKEM1024_SIZE..].to_vec();
    assert_eq!(*opened.borrow(), [fresh, maker.public().p384().to_vec()]);
    assert_eq!(made.borrow().len(), 1);
}

#[test]
fn another_maker_and_a_maker_that_is_half_right() {
    let v = vectors();
    let (a, b) = (v.pairs.a.public(), v.pairs.b.public());
    let (maker, recipient) = (v.pairs.a.own(), v.pairs.b.own());
    let sealed = maker.seal_to(&b, b"b", &[1; 32]).unwrap();
    let open =
        |from: &Public| recipient.open_from(from, b"b", &sealed.encapsulated, &sealed.sealed);
    assert!(open(&a).is_ok());
    assert!(refused(open(&b)));
    let other_card = Public::new(a.mlkem1024(), b.p384()).unwrap();
    assert!(refused(open(&other_card)));
    // The agreement is right here; `info` holds the whole public pair.
    let other_seed = Public::new(b.mlkem1024(), a.p384()).unwrap();
    assert!(refused(open(&other_seed)));
}

/// A card that agrees with the wrong key makes nothing that opens and opens nothing, whichever side and whichever of the two it is.
#[test]
fn a_wrong_agreement() {
    let v = vectors();
    let (maker, recipient) = (v.pairs.a.own(), v.pairs.b.own());
    let good = maker.seal_to(recipient.public(), b"b", &[1; 32]).unwrap();
    let open = |own: &Own, sealed: &Sealed| {
        own.open_from(maker.public(), b"b", &sealed.encapsulated, &sealed.sealed)
    };

    let other = v.pairs.b.half();
    let (liar, _) = v.pairs.a.with(move |_, peer| other.agree(peer));
    let bad = liar.seal_to(recipient.public(), b"b", &[1; 32]).unwrap();
    assert!(refused(open(&recipient, &bad)));

    for wrong in [1, 2] {
        let (right, other) = (v.pairs.b.half(), v.pairs.a.half());
        let (liar, _) = v.pairs.b.with(move |call, peer| {
            if call == wrong {
                other.agree(peer)
            } else {
                right.agree(peer)
            }
        });
        assert!(refused(open(&liar, &good)), "agreement {wrong}");
    }
}

/// An agreement that fails or is short is told apart from a key that does not open, and nothing more is asked after it.
#[test]
fn an_agreement_that_fails_at_each_place() {
    let v = vectors();
    let (maker, recipient) = (v.pairs.a.own(), v.pairs.b.own());
    let good = maker.seal_to(recipient.public(), b"b", &[1; 32]).unwrap();
    type Failure = fn() -> Answer;
    let failures: [(Failure, &str); 3] = [
        (
            || Err("nobody touched the card".into()),
            "nobody touched the card",
        ),
        (|| Ok(vec![1; 47].into()), "47 octets, not 48"),
        (|| Ok(vec![1; 49].into()), "49 octets, not 48"),
    ];
    for (failure, text) in failures {
        let text = format!("pair: no key agreement: {text}");

        let (own, asked) = v.pairs.a.with(move |_, _| failure());
        let e = own.seal_to(recipient.public(), b"b", &[1; 32]).unwrap_err();
        assert!(matches!(e, Error::Agree(_)));
        assert_eq!((e.to_string(), asked.borrow().len()), (text.clone(), 1));

        for place in [1, 2] {
            let half = v.pairs.b.half();
            let (own, asked) = v.pairs.b.with(move |call, peer| {
                if call == place {
                    failure()
                } else {
                    half.agree(peer)
                }
            });
            let e = own
                .open_from(maker.public(), b"b", &good.encapsulated, &good.sealed)
                .unwrap_err();
            assert!(matches!(e, Error::Agree(_)), "agreement {place}");
            assert_eq!((e.to_string(), asked.borrow().len()), (text.clone(), place));
        }
    }
}

#[test]
fn the_two_forms_never_open_as_each_other() {
    let v = vectors();
    let (maker, recipient) = (v.pairs.a.own(), v.pairs.b.own());
    let plain = recipient.public().seal(b"b", &[1; 32]).unwrap();
    assert!(refused(recipient.open_from(
        maker.public(),
        b"b",
        &plain.encapsulated,
        &plain.sealed
    )));
    let proven = maker.seal_to(recipient.public(), b"b", &[1; 32]).unwrap();
    assert!(refused(recipient.open(
        b"b",
        &proven.encapsulated,
        &proven.sealed
    )));
}

#[test]
fn nothing_to_seal_too_much_or_no_binding() {
    let v = vectors();
    let (own, asked) = v.pairs.a.counted();
    for (binding, key) in [
        (&b""[..], &[1u8; 32][..]),
        (b"b", b""),
        (b"b", &[1; MAX_KEY_SIZE + 1]),
    ] {
        assert!(matches!(
            own.seal_to(own.public(), binding, key),
            Err(Error::Size)
        ));
    }
    assert!(matches!(
        own.open_from(own.public(), b"", &[0; ENCAPSULATED_SIZE], &[0; 48]),
        Err(Error::Size)
    ));
    assert!(asked.borrow().is_empty());
}

/// Every impossible length and every changed bit of the point ask nobody. Every other changed octet gives "does not open".
#[test]
fn every_length_and_every_octet() {
    let v = vectors();
    let good = &v.opens[0];
    let (binding, encapsulated, sealed) = (
        hex(&good.binding),
        hex(&good.encapsulated),
        hex(&good.sealed),
    );
    let maker = v.pairs.a.public();

    let asked = Cell::new(0);
    let never = Private::new(
        &v.pairs.b.seed(),
        &v.pairs.b.half().public_key(),
        |_: &_| {
            asked.set(asked.get() + 1);
            Err("asked".into())
        },
    )
    .unwrap();
    let ask = |encapsulated: &[u8], sealed: &[u8]| {
        never.open_from(&maker, &binding, encapsulated, sealed)
    };
    let mut long = encapsulated.clone();
    long.extend([0; 64]);
    for length in (0..long.len()).filter(|n| *n != ENCAPSULATED_SIZE) {
        assert!(
            refused(ask(&long[..length], &sealed)),
            "encapsulated, {length} octets"
        );
    }
    let long = [0u8; MAX_KEY_SIZE + OVERHEAD + 64];
    for length in (0..=OVERHEAD).chain(MAX_KEY_SIZE + OVERHEAD + 1..long.len()) {
        assert!(
            refused(ask(&encapsulated, &long[..length])),
            "sealed, {length} octets"
        );
    }
    for at in MLKEM1024_SIZE..ENCAPSULATED_SIZE {
        let mut changed = encapsulated.clone();
        changed[at] ^= 1 << (at % 8);
        assert!(refused(ask(&changed, &sealed)), "point, octet {at}");
    }
    assert_eq!(asked.get(), 0);

    let own = v.pairs.b.own();
    let open =
        |encapsulated: &[u8], sealed: &[u8]| own.open_from(&maker, &binding, encapsulated, sealed);
    for at in 0..MLKEM1024_SIZE {
        let mut changed = encapsulated.clone();
        changed[at] ^= 1 << (at % 8);
        assert!(refused(open(&changed, &sealed)), "ciphertext, octet {at}");
    }
    for at in 0..sealed.len() {
        let mut changed = sealed.clone();
        changed[at] ^= 1 << (at % 8);
        assert!(refused(open(&encapsulated, &changed)), "sealed, octet {at}");
        assert!(
            refused(open(&encapsulated, &sealed[..at])),
            "sealed, {at} octets"
        );
    }
}
