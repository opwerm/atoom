//! Seals a small key for a pair of keys and opens it again: ML-KEM-1024, which is meant to hold against a quantum computer, together with
//! ECDH on P-384, which a card can hold. Whoever wants to open must break both (record 0081, section 2).
//!
//! ```
//! # use atoom_key_pair::{Private, Public, Software};
//! # let (seed, scalar) = ([7u8; 64], [9u8; 48]);
//! let half = Software::new(&scalar)?; // or a card: anything that answers one key agreement
//! let own = Private::new(&seed, &half.public_key(), move |peer| half.agree(peer))?;
//!
//! let to = Public::parse(own.public().as_bytes())?; // public keys are enough to seal
//! let sealed = to.seal(b"what the key is for", &[1; 32])?;
//! let key = own.open(b"what the key is for", &sealed.encapsulated, &sealed.sealed)?;
//! assert_eq!(key[..], [1; 32]);
//! # Ok::<(), atoom_key_pair::Error>(())
//! ```
//!
//! The form is on one page in `docs/README.md`, with fixed test vectors in `testdata/` that the Go twin, the module `atoom.id/key/pair`, runs
//! too. [`FORM`] names it, and the name is bound into every sealed key. All cryptography is AWS-LC's.
//!
//! Public keys are enough to seal in that form, so it says nothing about who sealed. Where the recipient must know it and the maker has a pair
//! too, [`Private::seal_to`] and [`Private::open_from`] write and read a second form, [`FORM_PROVEN`], on one page in `docs/proven.md`.
//!
//! What it does not do: it keeps no key, makes none, knows no file and no store, and does not choose whom to trust as a maker.

mod seed;

use std::fmt;

use aws_lc_rs::aead::{AES_256_GCM, Aad, LessSafeKey, Nonce, UnboundKey};
use aws_lc_rs::agreement::{self, ECDH_P384, UnparsedPublicKey};
use aws_lc_rs::kem::{self, ML_KEM_1024};
use aws_lc_rs::{digest, hkdf, hmac};
pub use zeroize::Zeroizing;

/// The name of the form that [`Public::seal`] writes and [`Private::open`] reads, version included. It stands for MLKEM1024-P384 of
/// draft-ietf-hpke-pq-05. When the draft changes, the new form gets a new name, with the same keys, and this one can still be opened. A host
/// stores the name beside the sealed key and refuses one that it does not know.
pub const FORM: &str = "atoom-key-pair-v1";

/// The name of the form that [`Private::seal_to`] writes and [`Private::open_from`] reads, version included: the keys of [`FORM`], and a
/// proof of which pair sealed. The host stores this name too.
pub const FORM_PROVEN: &str = "atoom-key-pair-proven-v1";

/// The private ML-KEM-1024 half: the seed of FIPS 203, `d` and then `z`.
pub const SEED_SIZE: usize = 64;
/// The public ML-KEM-1024 half: the encapsulation key of FIPS 203.
pub const MLKEM1024_SIZE: usize = 1568;
/// The public P-384 half: the uncompressed point.
pub const P384_SIZE: usize = 97;
/// Both public halves, ML-KEM first.
pub const PUBLIC_SIZE: usize = MLKEM1024_SIZE + P384_SIZE;
/// The encapsulated key: the ML-KEM ciphertext, then a fresh P-384 point.
pub const ENCAPSULATED_SIZE: usize = CIPHERTEXT_SIZE + P384_SIZE;
/// What sealing adds to the key: the tag of AES-256-GCM.
pub const OVERHEAD: usize = 16;
/// The longest key that [`Public::seal`] takes.
pub const MAX_KEY_SIZE: usize = 4096;

const CIPHERTEXT_SIZE: usize = 1568;
/// The shared secret of P-384: the X coordinate.
const AGREED_SIZE: usize = 48;
/// HPKE's numbers of the two AEADs: AES-256-GCM for [`FORM`], "export only" for [`FORM_PROVEN`].
const AEAD_AES_256_GCM: u16 = 0x0002;
const AEAD_EXPORT_ONLY: u16 = 0xFFFF;
/// The output of HKDF-SHA384: the length of the exporter secret and of what is exported.
const HASH_SIZE: usize = 48;

/// Why a key agreement failed, in the words of whoever holds the P-384 half.
pub type AgreeError = Box<dyn std::error::Error + Send + Sync>;

/// What went wrong. No text holds an octet of a key.
#[derive(Debug)]
#[non_exhaustive]
pub enum Error {
    /// A public half that is not a key of its kind.
    Public,
    /// A private half that is not a key of its kind.
    Private,
    /// A key to seal that is empty or too long, or an empty binding.
    Size,
    /// A sealed key that this pair does not open: another pair, another maker, another binding, another form or a changed octet. Which one it is
    /// cannot be told.
    Open,
    /// The key agreement failed or gave no shared secret of P-384. So a card that nobody touched is not taken for a key that does not open.
    Agree(AgreeError),
    /// AWS-LC refused to work: no memory or no random octets.
    Library,
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Public => f.write_str("pair: not a public key of the pair"),
            Error::Private => f.write_str("pair: not a private key of the pair"),
            Error::Size => f.write_str("pair: nothing to seal, too much, or no binding"),
            Error::Open => f.write_str("pair: the sealed key does not open"),
            Error::Agree(e) => write!(f, "pair: no key agreement: {e}"),
            Error::Library => f.write_str("pair: the cryptographic library failed"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Error::Agree(e) => Some(e.as_ref()),
            _ => None,
        }
    }
}

/// A sealed key. Neither part is secret.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Sealed {
    /// [`ENCAPSULATED_SIZE`] octets.
    pub encapsulated: Vec<u8>,
    /// The key and [`OVERHEAD`] octets.
    pub sealed: Vec<u8>,
}

/// The two public halves.
#[derive(Clone, PartialEq, Eq)]
pub struct Public {
    raw: Box<[u8; PUBLIC_SIZE]>,
}

impl fmt::Debug for Public {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "Public({})", self.label())
    }
}

impl Public {
    /// Joins the two public halves: the ML-KEM-1024 encapsulation key and the uncompressed P-384 point.
    pub fn new(mlkem1024: &[u8], p384: &[u8]) -> Result<Self, Error> {
        if mlkem1024.len() != MLKEM1024_SIZE {
            return Err(Error::Public);
        }
        Self::parse(&[mlkem1024, p384].concat())
    }

    /// Reads both halves in one piece, as [`Public::as_bytes`] gives them.
    pub fn parse(raw: &[u8]) -> Result<Self, Error> {
        let raw: Box<[u8; PUBLIC_SIZE]> = raw
            .to_vec()
            .into_boxed_slice()
            .try_into()
            .map_err(|_| Error::Public)?;
        let public = Public { raw };
        if !reduced(public.mlkem1024()) || !on_the_curve(public.p384()) {
            return Err(Error::Public);
        }
        Ok(public)
    }

    /// Both halves in one piece, ML-KEM first.
    pub fn as_bytes(&self) -> &[u8; PUBLIC_SIZE] {
        &self.raw
    }

    /// The ML-KEM-1024 half.
    pub fn mlkem1024(&self) -> &[u8] {
        &self.raw[..MLKEM1024_SIZE]
    }

    /// The P-384 half, an uncompressed point.
    pub fn p384(&self) -> &[u8] {
        &self.raw[MLKEM1024_SIZE..]
    }

    /// Names the pair in a list of recipients: the lower-case base32, without padding, of the SHA-256 of [`Public::as_bytes`] (52
    /// characters). It is not secret, and it stays the same when the form changes.
    pub fn label(&self) -> String {
        let sum = digest::digest(&digest::SHA256, &self.raw[..]);
        base32(sum.as_ref())
    }

    /// Seals a small key for the pair, bound to some octets of the caller: [`Private::open`] gives it back only with the same ones. The
    /// binding is required, is not secret and is not stored here. It says what the key is for, in a way that two uses can never give the same
    /// octets (fields with their lengths). A sealed key is fresh each time, also for the same input.
    pub fn seal(&self, binding: &[u8], key: &[u8]) -> Result<Sealed, Error> {
        sealable(binding, key)?;
        let (encapsulated, shared) = self.encapsulate()?;
        let sealed = encrypt(message_key(&shared, binding)?, key)?;
        Ok(Sealed {
            encapsulated,
            sealed,
        })
    }

    /// The P-384 half as the function that agrees takes it.
    fn point(&self) -> Result<&[u8; P384_SIZE], Error> {
        self.p384().try_into().map_err(|_| Error::Public)
    }

    /// The KEM of the draft towards this pair: the encapsulated key and the shared secret.
    fn encapsulate(&self) -> Result<(Vec<u8>, Zeroizing<[u8; 32]>), Error> {
        let (ciphertext, first) = kem::EncapsulationKey::new(&ML_KEM_1024, self.mlkem1024())
            .map_err(|_| Error::Public)?
            .encapsulate()
            .map_err(|_| Error::Library)?;
        let fresh = agreement::PrivateKey::generate(&ECDH_P384).map_err(|_| Error::Library)?;
        let point = fresh.compute_public_key().map_err(|_| Error::Library)?;
        let shared = agreement::agree(
            &fresh,
            UnparsedPublicKey::new(&ECDH_P384, self.p384()),
            Error::Library,
            |second| Ok(combine(first.as_ref(), second, point.as_ref(), self.p384())),
        )?;
        Ok(([ciphertext.as_ref(), point.as_ref()].concat(), shared))
    }
}

/// A pair that opens: the ML-KEM half in memory and the P-384 half behind a function, which gets a point and answers with the shared secret,
/// the 48 octets of the X coordinate. A card, another process or a key in memory ([`Software`]) can answer.
pub struct Private<A> {
    kem: kem::DecapsulationKey<kem::AlgorithmId>,
    public: Public,
    agree: A,
}

impl<A> fmt::Debug for Private<A> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "Private({})", self.public.label())
    }
}

impl<A> Private<A>
where
    A: Fn(&[u8; P384_SIZE]) -> Result<Zeroizing<Vec<u8>>, AgreeError>,
{
    /// Joins the seed of the ML-KEM-1024 half with the P-384 half: its public key and the function that agrees with the private one. It does
    /// not call the function. A caller that knows the pair it expects compares [`Private::public`] with it before it opens anything: a wrong
    /// seed or a wrong card shows only there, or as [`Error::Open`].
    pub fn new(seed: &[u8; SEED_SIZE], p384: &[u8], agree: A) -> Result<Self, Error> {
        let expanded = seed::expand(seed).ok_or(Error::Library)?;
        let kem =
            kem::DecapsulationKey::new(&ML_KEM_1024, &expanded).map_err(|_| Error::Library)?;
        // The expanded key holds the public one, after the secret vector.
        let public = Public::new(&expanded[1536..1536 + MLKEM1024_SIZE], p384)?;
        Ok(Private { kem, public, agree })
    }

    /// The two public halves of the pair.
    pub fn public(&self) -> &Public {
        &self.public
    }

    /// Opens a sealed key with the binding it was sealed with. It asks for one key agreement, and only when both parts have a possible length
    /// and the encapsulated key holds a point of P-384. The result is wiped when it is dropped.
    pub fn open(
        &self,
        binding: &[u8],
        encapsulated: &[u8],
        sealed: &[u8],
    ) -> Result<Zeroizing<Vec<u8>>, Error> {
        if binding.is_empty() {
            return Err(Error::Size);
        }
        let (ciphertext, point) = parts(encapsulated, sealed)?;
        let shared = self.decapsulate(ciphertext, point)?;
        decrypt(message_key(&shared, binding)?, sealed)
    }

    /// Seals a small key for the pair `to` as this pair, in the form [`FORM_PROVEN`]: [`Private::open_from`] of `to` gives it back only when it
    /// is told this pair as the maker, with the same binding. `to` may be this pair itself. The binding and the key are those of
    /// [`Public::seal`]. It asks for one key agreement, of the own P-384 half with the one of `to`.
    ///
    /// A pair whose function answers for another key than its public half gets no error here and seals something that never opens. A maker sees
    /// it when it seals a key for itself, once at its start, and opens it. A host that replaces a sealed key keeps the old one until the
    /// recipient has opened the new one.
    ///
    /// Only the maker or the recipient can have made such a key, and the recipient can show that to nobody else. Whoever can use the
    /// recipient's own P-384 half, once is enough, can name a maker to that recipient.
    pub fn seal_to(&self, to: &Public, binding: &[u8], key: &[u8]) -> Result<Sealed, Error> {
        sealable(binding, key)?;
        let length = length_of(binding)?;
        let (encapsulated, shared) = to.encapsulate()?;
        let second = self.agreed(to.point()?)?;
        let message = proven_key(
            &shared,
            &second,
            [&self.public, to],
            (length, binding),
            &encapsulated,
        )?;
        let sealed = encrypt(message, key)?;
        Ok(Sealed {
            encapsulated,
            sealed,
        })
    }

    /// Opens what `maker` sealed for this pair with [`Private::seal_to`]. Take `maker` from what you trust, your own configuration for instance,
    /// and never from where the sealed key lies. Whoever can use the own P-384 half, once is enough, can name a maker to this pair.
    ///
    /// Where the maker must be known, call this alone. Your configuration decides that, never the name of a form that
    /// is stored beside the key. `docs/proven.md` says what else the caller must do.
    ///
    /// It asks for two key agreements, with the encapsulated point and then with the maker's, and for none when a length is impossible or the
    /// point is not on the curve. The result is wiped when it is dropped.
    pub fn open_from(
        &self,
        maker: &Public,
        binding: &[u8],
        encapsulated: &[u8],
        sealed: &[u8],
    ) -> Result<Zeroizing<Vec<u8>>, Error> {
        if binding.is_empty() {
            return Err(Error::Size);
        }
        let length = length_of(binding)?;
        let (ciphertext, point) = parts(encapsulated, sealed)?;
        let shared = self.decapsulate(ciphertext, point)?;
        let second = self.agreed(maker.point()?)?;
        let message = proven_key(
            &shared,
            &second,
            [maker, &self.public],
            (length, binding),
            encapsulated,
        )?;
        decrypt(message, sealed)
    }

    /// One agreement of the own P-384 half.
    fn agreed(&self, peer: &[u8; P384_SIZE]) -> Result<Zeroizing<Vec<u8>>, Error> {
        let shared = (self.agree)(peer).map_err(Error::Agree)?;
        if shared.len() != AGREED_SIZE {
            return Err(Error::Agree(
                format!("{} octets, not {AGREED_SIZE}", shared.len()).into(),
            ));
        }
        Ok(shared)
    }

    /// The KEM of the draft, the other way: one agreement.
    fn decapsulate(
        &self,
        ciphertext: &[u8],
        point: &[u8; P384_SIZE],
    ) -> Result<Zeroizing<[u8; 32]>, Error> {
        let first = self
            .kem
            .decapsulate(ciphertext.into())
            .map_err(|_| Error::Open)?;
        let second = self.agreed(point)?;
        Ok(combine(first.as_ref(), &second, point, self.public.p384()))
    }
}

/// The P-384 half as a key in memory.
pub struct Software {
    key: agreement::PrivateKey,
    point: [u8; P384_SIZE],
}

impl Software {
    /// Reads the private key: 48 octets, big-endian, with its leading zeros.
    pub fn new(scalar: &[u8; 48]) -> Result<Self, Error> {
        let key = agreement::PrivateKey::from_private_key(&ECDH_P384, scalar)
            .map_err(|_| Error::Private)?;
        let point = key.compute_public_key().map_err(|_| Error::Library)?;
        let point = point.as_ref().try_into().map_err(|_| Error::Library)?;
        Ok(Software { key, point })
    }

    /// The public key, an uncompressed point.
    pub fn public_key(&self) -> [u8; P384_SIZE] {
        self.point
    }

    /// One key agreement, for [`Private::new`].
    pub fn agree(&self, peer: &[u8; P384_SIZE]) -> Result<Zeroizing<Vec<u8>>, AgreeError> {
        agreement::agree(
            &self.key,
            UnparsedPublicKey::new(&ECDH_P384, peer),
            "the point does not agree".into(),
            |x| Ok(Zeroizing::new(x.to_vec())),
        )
    }
}

impl fmt::Debug for Software {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Software(P-384)")
    }
}

/// The check of FIPS 203 (section 7.2) that an encapsulation key holds numbers below 3329 only. AWS-LC makes it too, but first when it seals; so a bad
/// key would be found late. The key is public, so the time may tell.
fn reduced(mlkem1024: &[u8]) -> bool {
    mlkem1024[..1536].as_chunks::<3>().0.iter().all(|b| {
        let (low, high) = (
            u16::from(b[0]) | (u16::from(b[1]) & 0x0f) << 8,
            u16::from(b[1]) >> 4 | u16::from(b[2]) << 4,
        );
        low < 3329 && high < 3329
    })
}

/// Whether the octets are an uncompressed point of P-384. AWS-LC has no such question in its safe interface, so a key that nobody keeps is asked to
/// agree with the point.
fn on_the_curve(point: &[u8]) -> bool {
    point.len() == P384_SIZE
        && point[0] == 0x04
        && agreement::PrivateKey::generate(&ECDH_P384).is_ok_and(|k| {
            agreement::agree(
                &k,
                UnparsedPublicKey::new(&ECDH_P384, point),
                (),
                |_| Ok(()),
            )
            .is_ok()
        })
}

/// The KEM of the draft makes one secret from the two. `aws-lc-rs` gives a hash by value and wipes no copy of it, so one stays on the stack until
/// something writes over it.
fn combine(first: &[u8], second: &[u8], fresh: &[u8], recipient: &[u8]) -> Zeroizing<[u8; 32]> {
    let mut hash = digest::Context::new(&digest::SHA3_256);
    for part in [first, second, fresh, recipient, b"MLKEM1024-P384"] {
        hash.update(part);
    }
    let mut out = Zeroizing::new([0u8; 32]);
    out.copy_from_slice(hash.finish().as_ref());
    out
}

/// What both ways of sealing ask of their input.
fn sealable(binding: &[u8], key: &[u8]) -> Result<(), Error> {
    if binding.is_empty() || key.is_empty() || key.len() > MAX_KEY_SIZE {
        return Err(Error::Size);
    }
    Ok(())
}

/// The length of the binding as [`FORM_PROVEN`] writes it. It is asked for before any card is.
fn length_of(binding: &[u8]) -> Result<[u8; 4], Error> {
    let length = u32::try_from(binding.len()).map_err(|_| Error::Size)?;
    Ok(length.to_be_bytes())
}

/// The ciphertext and the point of an encapsulated key, when both parts have a possible length and the point is on the curve. No card is asked
/// before this.
fn parts<'a>(
    encapsulated: &'a [u8],
    sealed: &[u8],
) -> Result<(&'a [u8], &'a [u8; P384_SIZE]), Error> {
    if encapsulated.len() != ENCAPSULATED_SIZE
        || sealed.len() <= OVERHEAD
        || sealed.len() > MAX_KEY_SIZE + OVERHEAD
    {
        return Err(Error::Open);
    }
    let (ciphertext, point) = encapsulated.split_at(CIPHERTEXT_SIZE);
    let point: &[u8; P384_SIZE] = point.try_into().map_err(|_| Error::Open)?;
    if !on_the_curve(point) {
        return Err(Error::Open);
    }
    Ok((ciphertext, point))
}

/// The key schedule of HPKE (RFC 9180, section 5.1), base mode.
struct Schedule {
    /// "HPKE" and the numbers of the KEM, the KDF and the AEAD.
    suite: [u8; 10],
    secret: hkdf::Prk,
    context: Vec<u8>,
}

impl Schedule {
    /// `info` is given in parts, which are joined as they are.
    fn new(aead: u16, shared: &[u8; 32], info: &[&[u8]]) -> Self {
        let [high, low] = aead.to_be_bytes();
        let suite = [b'H', b'P', b'K', b'E', 0x00, 0x51, 0x00, 0x02, high, low];
        // Hashes of public octets.
        let public = |label: &[u8], parts: &[&[u8]]| {
            let mut mac = hmac::Context::with_key(&hmac::Key::new(hmac::HMAC_SHA384, &[]));
            for part in [b"HPKE-v1", &suite[..], label].iter().chain(parts) {
                mac.update(part);
            }
            mac.sign()
        };
        let (psk_id, info) = (public(b"psk_id_hash", &[]), public(b"info_hash", info));
        let context = [&[0u8], psk_id.as_ref(), info.as_ref()].concat();
        let secret = hkdf::Salt::new(hkdf::HKDF_SHA384, shared)
            .extract(&[b"HPKE-v1", &suite[..], b"secret"].concat());
        Schedule {
            suite,
            secret,
            context,
        }
    }

    /// One of the values that the schedule derives from its secret.
    fn expand(&self, label: &[u8], out: &mut [u8]) -> Result<(), Error> {
        labeled_expand(&self.secret, &self.suite, label, &self.context, out)
    }
}

/// LabeledExpand of RFC 9180, section 4.
fn labeled_expand(
    secret: &hkdf::Prk,
    suite: &[u8; 10],
    label: &[u8],
    context: &[u8],
    out: &mut [u8],
) -> Result<(), Error> {
    let length = [0, out.len() as u8]; // 48 at most
    let info = [&length, &b"HPKE-v1"[..], suite, label, context];
    secret
        .expand(&info, Length(out.len()))
        .and_then(|okm| okm.fill(out))
        .map_err(|_| Error::Library)
}

/// The cipher and the nonce of the one message of [`FORM`].
fn message_key(shared: &[u8; 32], binding: &[u8]) -> Result<(LessSafeKey, Nonce), Error> {
    let schedule = Schedule::new(AEAD_AES_256_GCM, shared, &[FORM.as_bytes(), &[0], binding]);
    let (mut key, mut nonce) = (Zeroizing::new([0u8; 32]), [0u8; 12]);
    schedule.expand(b"key", &mut key[..])?;
    schedule.expand(b"base_nonce", &mut nonce)?;
    Ok((aes(&key)?, Nonce::assume_unique_for_key(nonce)))
}

/// The cipher and the nonce of the one message of [`FORM_PROVEN`]. HPKE only exports a secret here (RFC 9180, section 5.3); the agreement of
/// the maker's and the recipient's P-384 keys joins it.
fn proven_key(
    shared: &[u8; 32],
    agreed: &[u8],
    [maker, recipient]: [&Public; 2],
    (length, binding): ([u8; 4], &[u8]),
    encapsulated: &[u8],
) -> Result<(LessSafeKey, Nonce), Error> {
    // The three fields of `info`, each after its length.
    let pair = (PUBLIC_SIZE as u32).to_be_bytes();
    let schedule = Schedule::new(
        AEAD_EXPORT_ONLY,
        shared,
        &[
            FORM_PROVEN.as_bytes(),
            &[0],
            &pair,
            &maker.raw[..],
            &pair,
            &recipient.raw[..],
            &length,
            binding,
        ],
    );
    let mut exporter = Zeroizing::new([0u8; HASH_SIZE]);
    schedule.expand(b"exp", &mut exporter[..])?;
    let exporter = hkdf::Prk::new_less_safe(hkdf::HKDF_SHA384, &exporter[..]);
    let mut first = Zeroizing::new([0u8; HASH_SIZE]);
    labeled_expand(&exporter, &schedule.suite, b"sec", b"maker", &mut first[..])?;

    // Joined in a buffer of the exact length, so no copy stays behind.
    let both = Zeroizing::new([&first[..], agreed].concat());
    let mut key = Zeroizing::new([0u8; 32]);
    hkdf::Salt::new(hkdf::HKDF_SHA384, &[0; HASH_SIZE])
        .extract(&both)
        .expand(
            &[FORM_PROVEN.as_bytes(), &[0], encapsulated],
            Length(key.len()),
        )
        .and_then(|okm| okm.fill(&mut key[..]))
        .map_err(|_| Error::Library)?;
    // The encapsulated key is fresh each time, so each key seals one message.
    Ok((aes(&key)?, Nonce::assume_unique_for_key([0; 12])))
}

fn aes(key: &[u8; 32]) -> Result<LessSafeKey, Error> {
    let key = UnboundKey::new(&AES_256_GCM, key).map_err(|_| Error::Library)?;
    Ok(LessSafeKey::new(key))
}

/// The key and its tag.
fn encrypt((cipher, nonce): (LessSafeKey, Nonce), key: &[u8]) -> Result<Vec<u8>, Error> {
    // The key is encrypted where it lies, in a buffer that is long enough from the start: no copy of the open key stays behind.
    let mut sealed = Zeroizing::new(Vec::with_capacity(key.len() + OVERHEAD));
    sealed.extend_from_slice(key);
    cipher
        .seal_in_place_append_tag(nonce, Aad::empty(), &mut *sealed)
        .map_err(|_| Error::Library)?;
    Ok(std::mem::take(&mut *sealed))
}

fn decrypt(
    (cipher, nonce): (LessSafeKey, Nonce),
    sealed: &[u8],
) -> Result<Zeroizing<Vec<u8>>, Error> {
    let mut key = Zeroizing::new(sealed.to_vec());
    let length = cipher
        .open_in_place(nonce, Aad::empty(), &mut key)
        .map_err(|_| Error::Open)?
        .len();
    key.truncate(length);
    Ok(key)
}

struct Length(usize);

impl hkdf::KeyType for Length {
    fn len(&self) -> usize {
        self.0
    }
}

/// Lower-case base32 of RFC 4648, without padding.
fn base32(octets: &[u8]) -> String {
    let (mut out, mut held, mut bits) = (String::new(), 0u32, 0);
    for &octet in octets {
        held = held << 8 | u32::from(octet);
        bits += 8;
        while bits >= 5 {
            bits -= 5;
            out.push(char::from(
                b"abcdefghijklmnopqrstuvwxyz234567"[(held >> bits & 31) as usize],
            ));
        }
    }
    if bits > 0 {
        out.push(char::from(
            b"abcdefghijklmnopqrstuvwxyz234567"[(held << (5 - bits) & 31) as usize],
        ));
    }
    out
}
