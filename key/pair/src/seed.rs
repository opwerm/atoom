//! The one piece that `aws-lc-rs` does not offer: from the seed of an ML-KEM-1024 key (FIPS 203, `d` and then `z`) to the expanded key that
//! `aws_lc_rs::kem` takes. AWS-LC does it itself when it reads the seed form of PKCS#8 (RFC 9935), over its ordinary interface. Only octets
//! cross the border, no pointer leaves this file, and all `unsafe` code of the crate is here.
#![allow(unsafe_code)]

use std::mem::MaybeUninit;
use std::ptr::NonNull;

use aws_lc_sys::{
    CBS, CBS_init, EVP_PKEY, EVP_PKEY_free, EVP_PKEY_get_raw_private_key, EVP_parse_private_key,
};
use zeroize::Zeroizing;

use crate::SEED_SIZE;

/// The expanded key of FIPS 203: the secret vector (1,536 octets), the encapsulation key (1,568), its hash (32) and `z` (32).
pub(crate) const EXPANDED_SIZE: usize = 3168;

/// `SEQUENCE { 0, SEQUENCE { id-alg-ml-kem-1024 }, OCTET STRING { [0] seed } }`, up to the seed.
const HEAD: [u8; 22] = [
    0x30, 0x54, 0x02, 0x01, 0x00, 0x30, 0x0b, 0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04,
    0x04, 0x03, 0x04, 0x42, 0x80, 0x40,
];

/// A key of AWS-LC that is freed on every path. AWS-LC wipes what it frees.
struct Key(NonNull<EVP_PKEY>);

impl Drop for Key {
    fn drop(&mut self) {
        // SAFETY: the pointer came from EVP_parse_private_key, belongs to this value alone, and is freed once.
        unsafe { EVP_PKEY_free(self.0.as_ptr()) }
    }
}

/// Expands the seed. `None` only when AWS-LC has no memory or does not know the form.
pub(crate) fn expand(seed: &[u8; SEED_SIZE]) -> Option<Zeroizing<Vec<u8>>> {
    let mut der = Zeroizing::new([0u8; HEAD.len() + SEED_SIZE]);
    der[..HEAD.len()].copy_from_slice(&HEAD);
    der[HEAD.len()..].copy_from_slice(seed);

    let mut input = MaybeUninit::<CBS>::uninit();
    // SAFETY: CBS_init writes all of `input`, and `der` lives longer than every use of it. EVP_parse_private_key reads inside the length that
    // it was given and keeps no pointer into it.
    let key = unsafe {
        CBS_init(input.as_mut_ptr(), der.as_ptr(), der.len());
        EVP_parse_private_key(input.as_mut_ptr())
    };
    let key = Key(NonNull::new(key)?);

    let mut expanded = Zeroizing::new(vec![0u8; EXPANDED_SIZE]);
    let mut length = expanded.len();
    // SAFETY: the key is valid, and AWS-LC writes at most `length` octets, which is the size of the buffer.
    let ok =
        unsafe { EVP_PKEY_get_raw_private_key(key.0.as_ptr(), expanded.as_mut_ptr(), &mut length) };
    (ok == 1 && length == EXPANDED_SIZE).then_some(expanded)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// AWS-LC and the crate `ml-kem`, two programs that share no code, expand the same seeds to the same key.
    #[test]
    #[allow(deprecated)] // the expanded form is what is compared
    fn another_library_expands_the_seed_to_the_same_key() {
        use ml_kem::ExpandedKeyEncoding;
        for i in 0..64u8 {
            let seed: [u8; SEED_SIZE] =
                std::array::from_fn(|n| (n as u8).wrapping_mul(7).wrapping_add(i.wrapping_mul(31)));
            let other = ml_kem::DecapsulationKey1024::from_seed(seed.into());
            let other = other.to_expanded_bytes();
            assert_eq!(
                expand(&seed).expect("AWS-LC takes the seed")[..],
                other[..],
                "seed {i}"
            );
        }
    }
}
