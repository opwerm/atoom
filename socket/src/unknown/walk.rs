//! The walk of one request message against its description: the first name it does not know, and where it stands. It reads no value
//! but an enum's, keeps none, and copies nothing of the message while all its names are known.

use std::borrow::Cow;
use std::fmt;

use buffa_descriptor::{DescriptorPool, EnumIndex, FieldKind, MessageIndex, SingularKind};
use serde::Deserialize;
use serde::de::{DeserializeSeed, Deserializer, Error, IgnoredAny, MapAccess, SeqAccess, Visitor};

/// The longest unknown name that an error repeats.
const NAME_MAX: usize = 64;

/// The most messages inside one another in a binary request. The decoder itself stops at 100 (`buffa::RECURSION_LIMIT`).
const DEPTH_MAX: usize = 128;

/// One step of the way to a place.
enum Step<'p> {
    Field(&'p str),
    Index(usize),
    /// A value of a map: its key is data, and is never written.
    Value,
}

/// The longest `field_path` that a refusal says.
const PATH_MAX: usize = 256;

/// The way to a place, written as the `field_path` of a refusal, with `last` after it: the steps from the outside in, joined by
/// dots, as many of them as fit in [`PATH_MAX`].
fn written(place: &[Step<'_>], last: Option<&str>) -> String {
    let mut out = String::new();
    let steps = place.iter().map(|step| match step {
        Step::Field(name) => Cow::Borrowed(*name),
        Step::Index(i) => Cow::Owned(i.to_string()),
        // A key of a map is data, and so it is not said.
        Step::Value => Cow::Borrowed("*"),
    });
    for segment in steps.chain(last.map(Cow::Borrowed)) {
        if out.len() + segment.len() + 1 > PATH_MAX {
            break;
        }
        if !out.is_empty() {
            out.push('.');
        }
        out.push_str(&segment);
    }
    out
}

/// Whether an error may repeat an unknown name: a name that looks like one cannot carry much else. One that begins with a digit is
/// not repeated: it may be a value in the wrong place, and it looks like the number of a field in binary.
fn looks_like_a_name(name: &str) -> bool {
    name.bytes().next().is_some_and(|b| !b.is_ascii_digit())
        && name.len() <= NAME_MAX
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
}

/// What a walk of a message says.
#[derive(Debug, PartialEq, Eq)]
pub(super) enum Verdict {
    /// Every name is known, or the message cannot be read: the decoder says so, in its own words.
    Pass,
    /// An unknown name, at this `field_path`.
    Unknown(String),
    /// More messages inside one another than any contract has.
    Deep,
}

/// What the JSON value at a place has to be, as far as its names go.
#[derive(Clone, Copy)]
enum Shape {
    Message(MessageIndex),
    Enum(EnumIndex),
    List(SingularKind),
    Map(SingularKind),
    /// A scalar, or data of any form: nothing in it is a name of the contract.
    Data,
}

impl Shape {
    fn one(pool: &DescriptorPool, kind: SingularKind) -> Self {
        match kind {
            SingularKind::Message(m) => match pool.message(m).full_name() {
                "google.protobuf.Any"
                | "google.protobuf.Struct"
                | "google.protobuf.Value"
                | "google.protobuf.ListValue" => Self::Data,
                _ => Self::Message(m),
            },
            SingularKind::Enum(e) => Self::Enum(e),
            SingularKind::Scalar(_) => Self::Data,
        }
    }

    fn of(pool: &DescriptorPool, kind: FieldKind) -> Self {
        match kind {
            FieldKind::Singular(k) => Self::one(pool, k),
            FieldKind::List(k) => Self::List(k),
            FieldKind::Map { value, .. } => Self::Map(value),
        }
    }
}

struct Json<'p> {
    pool: &'p DescriptorPool,
    place: Vec<Step<'p>>,
    found: Option<String>,
}

impl<'p> Json<'p> {
    fn unknown<E: Error>(&mut self, last: Option<&str>) -> E {
        self.found = Some(written(&self.place, last));
        E::custom("unknown name")
    }
}

struct Seed<'a, 'p> {
    json: &'a mut Json<'p>,
    shape: Shape,
}

/// A key of an object, borrowed from the message where it has no escape.
#[derive(Deserialize)]
struct Key<'a>(#[serde(borrow)] Cow<'a, str>);

impl<'de> DeserializeSeed<'de> for Seed<'_, '_> {
    type Value = ();

    fn deserialize<D: Deserializer<'de>>(self, d: D) -> Result<(), D::Error> {
        if matches!(self.shape, Shape::Data) {
            d.deserialize_ignored_any(IgnoredAny).map(|_| ())
        } else {
            d.deserialize_any(self)
        }
    }
}

impl Seed<'_, '_> {
    /// A number where an enum may stand.
    fn number<E: Error>(self, n: Option<i32>) -> Result<(), E> {
        let Shape::Enum(e) = self.shape else {
            return Ok(());
        };
        match n {
            Some(n) if self.json.pool.enumeration(e).value(n).is_some() => Ok(()),
            _ => Err(self.json.unknown(None)),
        }
    }
}

impl<'de> Visitor<'de> for Seed<'_, '_> {
    type Value = ();

    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a value")
    }

    fn visit_bool<E: Error>(self, _: bool) -> Result<(), E> {
        Ok(())
    }

    fn visit_i64<E: Error>(self, n: i64) -> Result<(), E> {
        self.number(i32::try_from(n).ok())
    }

    fn visit_u64<E: Error>(self, n: u64) -> Result<(), E> {
        self.number(i32::try_from(n).ok())
    }

    fn visit_f64<E: Error>(self, n: f64) -> Result<(), E> {
        // A number with a fraction is no enum value at all: the decoder refuses it.
        if n.fract() != 0.0 {
            return Ok(());
        }
        #[allow(clippy::cast_possible_truncation)]
        let whole = (n >= f64::from(i32::MIN) && n <= f64::from(i32::MAX)).then_some(n as i32);
        self.number(whole)
    }

    fn visit_str<E: Error>(self, s: &str) -> Result<(), E> {
        match self.shape {
            Shape::Enum(e) if self.json.pool.enumeration(e).value_by_name(s).is_none() => {
                Err(self.json.unknown(None))
            }
            _ => Ok(()),
        }
    }

    fn visit_unit<E: Error>(self) -> Result<(), E> {
        Ok(())
    }

    fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<(), A::Error> {
        let json = self.json;
        let shape = match self.shape {
            Shape::List(k) => Shape::one(json.pool, k),
            _ => Shape::Data,
        };
        let mut i = 0;
        loop {
            json.place.push(Step::Index(i));
            let more = seq.next_element_seed(Seed { json, shape })?;
            json.place.pop();
            if more.is_none() {
                return Ok(());
            }
            i += 1;
        }
    }

    fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<(), A::Error> {
        let json = self.json;
        match self.shape {
            Shape::Message(m) => {
                let pool = json.pool;
                let message = pool.message(m);
                while let Some(Key(name)) = map.next_key()? {
                    let Some(field) = message.field_by_name(&name) else {
                        let name = looks_like_a_name(&name).then_some(&*name);
                        return Err(json.unknown(name));
                    };
                    let shape = Shape::of(pool, field.kind());
                    json.place.push(Step::Field(field.name()));
                    map.next_value_seed(Seed { json, shape })?;
                    json.place.pop();
                }
            }
            Shape::Map(value) => {
                let shape = Shape::one(json.pool, value);
                while map.next_key::<IgnoredAny>()?.is_some() {
                    json.place.push(Step::Value);
                    map.next_value_seed(Seed { json, shape })?;
                    json.place.pop();
                }
            }
            _ => while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {},
        }
        Ok(())
    }
}

/// The verdict of a JSON message of the type `input`.
pub(super) fn json(pool: &DescriptorPool, input: MessageIndex, bytes: &[u8]) -> Verdict {
    let mut json = Json {
        pool,
        place: Vec::new(),
        found: None,
    };
    let mut d = serde_json::Deserializer::from_slice(bytes);
    // An error that is not ours is of a message the decoder cannot read either.
    let _ = Seed {
        json: &mut json,
        shape: Shape::Message(input),
    }
    .deserialize(&mut d);
    json.found.map_or(Verdict::Pass, Verdict::Unknown)
}

/// Why a walk of a binary message stopped.
enum Stop {
    /// An unknown name: a field number, or `None` for an enum value. The way to it is left as it stood.
    Unknown(Option<u32>),
    Deep,
    /// The bytes are no message: the decoder says so.
    Unreadable,
}

fn varint(buf: &mut &[u8]) -> Result<u64, Stop> {
    let mut v = 0u64;
    for shift in (0..64).step_by(7) {
        let (&b, rest) = buf.split_first().ok_or(Stop::Unreadable)?;
        *buf = rest;
        v |= u64::from(b & 0x7f) << shift;
        if b < 0x80 {
            return Ok(v);
        }
    }
    Err(Stop::Unreadable)
}

fn take<'a>(buf: &mut &'a [u8], n: u64) -> Result<&'a [u8], Stop> {
    let n = usize::try_from(n).map_err(|_| Stop::Unreadable)?;
    let (head, rest) = buf.split_at_checked(n).ok_or(Stop::Unreadable)?;
    *buf = rest;
    Ok(head)
}

/// The value of one field on the wire.
enum Wire<'a> {
    Varint(u64),
    Bytes(&'a [u8]),
    Fixed,
    /// The start of a group: no contract has one, so only its number is read.
    Group,
}

fn field<'a>(buf: &mut &'a [u8]) -> Result<(u32, Wire<'a>), Stop> {
    let tag = varint(buf)?;
    let number = u32::try_from(tag >> 3).map_err(|_| Stop::Unreadable)?;
    if number == 0 || number > 0x1fff_ffff {
        return Err(Stop::Unreadable);
    }
    let value = match tag & 7 {
        0 => Wire::Varint(varint(buf)?),
        1 => take(buf, 8).map(|_| Wire::Fixed)?,
        2 => {
            let n = varint(buf)?;
            Wire::Bytes(take(buf, n)?)
        }
        3 => Wire::Group,
        5 => take(buf, 4).map(|_| Wire::Fixed)?,
        _ => return Err(Stop::Unreadable),
    };
    Ok((number, value))
}

/// How many elements of the list of field `number` stand in `buf`: the index of the next one, counted only for a refusal. Where
/// `packed`, one field with a length holds several numbers.
fn count(mut buf: &[u8], number: u32, packed: bool) -> usize {
    let mut n = 0;
    while let Ok((found, value)) = field(&mut buf) {
        if found == number {
            n += match value {
                Wire::Bytes(b) if packed => varints(b),
                _ => 1,
            };
        }
    }
    n
}

/// How many varints end in `buf`.
fn varints(buf: &[u8]) -> usize {
    buf.iter().filter(|b| **b < 0x80).count()
}

struct Binary<'p> {
    pool: &'p DescriptorPool,
    place: Vec<Step<'p>>,
    depth: usize,
}

impl<'p> Binary<'p> {
    #[allow(clippy::cast_possible_truncation, clippy::cast_possible_wrap)]
    fn enumeration(&self, e: EnumIndex, v: u64) -> Result<(), Stop> {
        // As the decoder reads an int32: the low 32 bits.
        if self.pool.enumeration(e).value(v as i32).is_some() {
            Ok(())
        } else {
            Err(Stop::Unknown(None))
        }
    }

    /// One value of a kind: a message is walked, an enum is looked up, everything else is data. A value of another wire type than
    /// its kind is the decoder's to refuse.
    fn one(&mut self, kind: SingularKind, value: &Wire<'_>) -> Result<(), Stop> {
        match (kind, value) {
            (SingularKind::Message(m), Wire::Bytes(b)) => self.message(m, b),
            (SingularKind::Enum(e), Wire::Varint(v)) => self.enumeration(e, *v),
            _ => Ok(()),
        }
    }

    /// An entry of a map: the key is field 1, the value field 2.
    fn entry(&mut self, value: SingularKind, mut buf: &[u8]) -> Result<(), Stop> {
        self.place.push(Step::Value);
        while !buf.is_empty() {
            match field(&mut buf)? {
                (1, _) => {}
                (2, v) => self.one(value, &v)?,
                (n, _) => return Err(Stop::Unknown(Some(n))),
            }
        }
        self.place.pop();
        Ok(())
    }

    fn message(&mut self, m: MessageIndex, whole: &[u8]) -> Result<(), Stop> {
        self.depth += 1;
        if self.depth > DEPTH_MAX {
            return Err(Stop::Deep);
        }
        let pool = self.pool;
        let message = pool.message(m);
        let mut buf = whole;
        while !buf.is_empty() {
            let before = whole.len() - buf.len();
            let (number, value) = field(&mut buf)?;
            let Some(f) = message.field(number) else {
                return Err(Stop::Unknown(Some(number)));
            };
            if matches!(value, Wire::Group) {
                return Err(Stop::Unreadable);
            }
            self.place.push(Step::Field(f.name()));
            match f.kind() {
                FieldKind::Singular(k) => self.one(k, &value)?,
                FieldKind::List(k @ SingularKind::Message(_)) => {
                    let at = self.place.len();
                    self.place.push(Step::Index(0));
                    if let Err(stop) = self.one(k, &value) {
                        // The index is counted only now.
                        self.place[at] = Step::Index(count(&whole[..before], number, false));
                        return Err(stop);
                    }
                    self.place.pop();
                }
                FieldKind::List(k @ SingularKind::Enum(e)) => {
                    let (found, within) = match value {
                        Wire::Bytes(mut packed) => {
                            let mut within = 0;
                            loop {
                                if packed.is_empty() {
                                    break (Ok(()), within);
                                }
                                let found = self.enumeration(e, varint(&mut packed)?);
                                if found.is_err() {
                                    break (found, within);
                                }
                                within += 1;
                            }
                        }
                        _ => (self.one(k, &value), 0),
                    };
                    if let Err(stop) = found {
                        let index = count(&whole[..before], number, true) + within;
                        self.place.push(Step::Index(index));
                        return Err(stop);
                    }
                }
                FieldKind::List(SingularKind::Scalar(_)) => {}
                FieldKind::Map { value: v, .. } => {
                    if let Wire::Bytes(b) = value {
                        self.entry(v, b)?;
                    }
                }
            }
            self.place.pop();
        }
        self.depth -= 1;
        Ok(())
    }
}

/// The verdict of a binary message of the type `input`.
pub(super) fn binary(pool: &DescriptorPool, input: MessageIndex, bytes: &[u8]) -> Verdict {
    let mut walk = Binary {
        pool,
        place: Vec::new(),
        depth: 0,
    };
    match walk.message(input, bytes) {
        Ok(()) | Err(Stop::Unreadable) => Verdict::Pass,
        Err(Stop::Unknown(number)) => {
            let number = number.map(|n| n.to_string());
            Verdict::Unknown(written(&walk.place, number.as_deref()))
        }
        Err(Stop::Deep) => Verdict::Deep,
    }
}
