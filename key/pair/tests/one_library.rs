//! `aws-lc-sys`, which src/seed.rs calls, is the version that `aws-lc-rs` uses. With two versions the crate still works, because only octets go
//! from one to the other, but a program would hold AWS-LC twice, and a repair of one would not repair the other.

#[test]
fn the_lock_file_has_one_aws_lc() {
    let lock = include_str!("../../../Cargo.lock");
    assert_eq!(lock.matches("name = \"aws-lc-sys\"\n").count(), 1);
}
