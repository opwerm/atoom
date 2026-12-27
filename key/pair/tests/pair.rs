//! The vectors that the Go twin runs too, and what a caller can do wrong.

use std::cell::Cell;

use atoom_key_pair::{
    AgreeError, ENCAPSULATED_SIZE, Error, FORM, MAX_KEY_SIZE, MLKEM1024_SIZE, OVERHEAD, P384_SIZE,
    PUBLIC_SIZE, Private, Public, Software, Zeroizing,
};
use serde::Deserialize;

#[derive(Deserialize)]
struct Vectors {
    form: String,
    mlkem1024_seed: String,
    p384_private: String,
    mlkem1024: String,
    p384: String,
    label: String,
    opens: Vec<Vector>,
    refused: Vec<Vector>,
}

#[derive(Deserialize)]
struct Vector {
    name: String,
    binding: String,
    #[serde(default)]
    key: String,
    encapsulated: String,
    sealed: String,
}

fn hex(text: &str) -> Vec<u8> {
    hex::decode(text).unwrap()
}

type Own = Private<Box<dyn Fn(&[u8; P384_SIZE]) -> Result<Zeroizing<Vec<u8>>, AgreeError>>>;

fn vectors() -> (Vectors, Own) {
    let v: Vectors = serde_json::from_str(include_str!("../testdata/v1/vectors.json")).unwrap();
    let half = Software::new(&hex(&v.p384_private).try_into().unwrap()).unwrap();
    let point = half.public_key();
    let own = Private::new(
        &hex(&v.mlkem1024_seed).try_into().unwrap(),
        &point,
        Box::new(move |p: &_| half.agree(p)) as Box<_>,
    )
    .unwrap();
    (v, own)
}

/// The vectors are never edited: a change that fails them is a change of the form, which gets a new name and a new directory.
#[test]
fn the_vectors() {
    let (v, own) = vectors();
    assert_eq!(
        (v.form.as_str(), v.opens.len(), v.refused.len()),
        (FORM, 2, 5)
    );
    assert_eq!(
        (own.public().mlkem1024(), own.public().p384()),
        (&hex(&v.mlkem1024)[..], &hex(&v.p384)[..])
    );
    assert_eq!(own.public().label(), v.label);
    for c in &v.opens {
        let key = own.open(&hex(&c.binding), &hex(&c.encapsulated), &hex(&c.sealed));
        assert_eq!(key.unwrap()[..], hex(&c.key), "{}", c.name);
    }
    for c in &v.refused {
        let key = own.open(&hex(&c.binding), &hex(&c.encapsulated), &hex(&c.sealed));
        assert!(matches!(key, Err(Error::Open)), "{}", c.name);
    }
}

#[test]
fn what_is_sealed_opens_and_is_fresh_each_time() {
    let (_, own) = vectors();
    for length in [1, 32, MAX_KEY_SIZE] {
        let key = vec![0x5a; length];
        let (one, two) = (
            own.public().seal(b"b", &key).unwrap(),
            own.public().seal(b"b", &key).unwrap(),
        );
        assert_eq!(
            (one.encapsulated.len(), one.sealed.len()),
            (ENCAPSULATED_SIZE, length + OVERHEAD)
        );
        assert!(one.encapsulated != two.encapsulated && one.sealed != two.sealed);
        assert_eq!(
            own.open(b"b", &one.encapsulated, &one.sealed).unwrap()[..],
            key
        );
        assert!(matches!(
            own.open(b"c", &one.encapsulated, &one.sealed),
            Err(Error::Open)
        ));
    }
}

#[test]
fn nothing_to_seal_too_much_or_no_binding() {
    let (_, own) = vectors();
    for (binding, key) in [
        (&b""[..], &[1u8; 32][..]),
        (b"b", b""),
        (b"b", &[1; MAX_KEY_SIZE + 1]),
    ] {
        assert!(matches!(own.public().seal(binding, key), Err(Error::Size)));
    }
    assert!(matches!(
        own.open(b"", &[0; ENCAPSULATED_SIZE], &[0; 48]),
        Err(Error::Size)
    ));
}

/// Hostile input of every length, and one changed bit in every octet: always "does not open", never a panic, and no card is asked for an answer
/// before the lengths and the point are right.
#[test]
fn every_length_and_every_octet() {
    let (v, own) = vectors();
    let good = &v.opens[0];
    let (binding, encapsulated, sealed) = (
        hex(&good.binding),
        hex(&good.encapsulated),
        hex(&good.sealed),
    );

    let asked = Cell::new(0);
    let never = Private::new(
        &hex(&v.mlkem1024_seed).try_into().unwrap(),
        &hex(&v.p384),
        |_: &_| {
            asked.set(asked.get() + 1);
            Err("asked".into())
        },
    )
    .unwrap();
    let mut long = encapsulated.clone();
    long.extend([0; 64]);
    for length in (0..long.len()).filter(|n| *n != ENCAPSULATED_SIZE) {
        assert!(
            matches!(
                never.open(&binding, &long[..length], &sealed),
                Err(Error::Open)
            ),
            "encapsulated, {length} octets"
        );
        assert!(length == PUBLIC_SIZE || Public::parse(&long[..length]).is_err());
    }
    let long = [0u8; MAX_KEY_SIZE + OVERHEAD + 64];
    for length in (0..=OVERHEAD).chain(MAX_KEY_SIZE + OVERHEAD + 1..long.len()) {
        assert!(
            matches!(
                never.open(&binding, &encapsulated, &long[..length]),
                Err(Error::Open)
            ),
            "sealed, {length} octets"
        );
    }
    // A changed point is not on the curve, so nobody is asked.
    for at in MLKEM1024_SIZE..ENCAPSULATED_SIZE {
        let mut changed = encapsulated.clone();
        changed[at] ^= 1;
        assert!(
            matches!(never.open(&binding, &changed, &sealed), Err(Error::Open)),
            "point, octet {at}"
        );
    }
    assert_eq!(asked.get(), 0);

    for at in 0..MLKEM1024_SIZE {
        let mut changed = encapsulated.clone();
        changed[at] ^= 1 << (at % 8);
        assert!(
            matches!(own.open(&binding, &changed, &sealed), Err(Error::Open)),
            "ciphertext, octet {at}"
        );
    }
    for at in 0..sealed.len() {
        let mut changed = sealed.clone();
        changed[at] ^= 1 << (at % 8);
        assert!(
            matches!(
                own.open(&binding, &encapsulated, &changed),
                Err(Error::Open)
            ),
            "sealed, octet {at}"
        );
        assert!(
            matches!(
                own.open(&binding, &encapsulated, &sealed[..at]),
                Err(Error::Open)
            ),
            "sealed, {at} octets"
        );
    }
}

/// A card that nobody touched is not a key that does not open.
#[test]
fn a_failed_agreement_is_told_apart() {
    let (v, own) = vectors();
    let sealed = own.public().seal(b"b", &[1; 32]).unwrap();
    let open = |answer: fn() -> Result<Zeroizing<Vec<u8>>, AgreeError>| {
        let own = Private::new(
            &hex(&v.mlkem1024_seed).try_into().unwrap(),
            &hex(&v.p384),
            move |_: &_| answer(),
        )
        .unwrap();
        own.open(b"b", &sealed.encapsulated, &sealed.sealed)
            .unwrap_err()
    };
    let e = open(|| Err("nobody touched the card".into()));
    assert_eq!(
        e.to_string(),
        "pair: no key agreement: nobody touched the card"
    );
    assert!(std::error::Error::source(&e).is_some());
    assert!(matches!(open(|| Ok(vec![1; 47].into())), Error::Agree(_)));
    assert!(matches!(open(|| Ok(vec![1; 48].into())), Error::Open)); // another card
}

#[test]
fn halves_that_are_no_keys() {
    let (_, own) = vectors();
    let good = own.public().as_bytes();
    let with = |change: fn(&mut [u8; PUBLIC_SIZE])| {
        let mut raw = *good;
        change(&mut raw);
        Public::parse(&raw)
    };
    assert_eq!(&with(|_| ()).unwrap(), own.public());
    assert!(
        matches!(with(|r| r[..2].fill(0xff)), Err(Error::Public)),
        "a first number that is too large"
    );
    assert!(
        matches!(with(|r| r[1534..1536].fill(0xff)), Err(Error::Public)),
        "a last number that is too large"
    );
    assert!(
        matches!(with(|r| r[PUBLIC_SIZE - 1] ^= 1), Err(Error::Public)),
        "a point beside the curve"
    );
    assert!(
        matches!(with(|r| r[MLKEM1024_SIZE] = 0x06), Err(Error::Public)),
        "a point in another form"
    );
    assert!(
        matches!(with(|r| r[MLKEM1024_SIZE..].fill(0)), Err(Error::Public)),
        "no point"
    );
    assert!(Public::new(&good[..MLKEM1024_SIZE - 1], &good[MLKEM1024_SIZE..]).is_err());
    assert!(Public::new(&good[..MLKEM1024_SIZE], &good[MLKEM1024_SIZE + 1..]).is_err());

    assert!(matches!(Software::new(&[0; 48]), Err(Error::Private)));
    assert!(matches!(Software::new(&[0xff; 48]), Err(Error::Private)));
}

/// What is printed shows no key.
#[test]
fn what_is_printed_shows_no_key() {
    let (v, own) = vectors();
    assert_eq!(
        format!("{own:?} {:?}", own.public()),
        format!("Private({0}) Public({0})", v.label)
    );
    assert_eq!(
        format!("{:?}", Software::new(&[1; 48]).unwrap()),
        "Software(P-384)"
    );
}
