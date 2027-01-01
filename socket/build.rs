//! Makes the descriptor set of the contracts of this repository, which the rule on unknown names reads (`src/unknown.rs`). The
//! contracts are the modules of `buf.yaml`, so a new port is in the set with the line that lints it. `protoc` is the one the crates
//! of the contracts use already.

use std::path::{Path, PathBuf};
use std::process::Command;

fn collect(dir: &Path, out: &mut Vec<PathBuf>) -> std::io::Result<()> {
    let mut entries: Vec<_> = std::fs::read_dir(dir)?.collect::<Result<_, _>>()?;
    entries.sort_by_key(std::fs::DirEntry::path);
    for e in entries {
        let p = e.path();
        if p.is_dir() {
            collect(&p, out)?;
        } else if p.extension().is_some_and(|x| x == "proto") {
            out.push(p);
        }
    }
    Ok(())
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let repository = PathBuf::from(std::env::var("CARGO_MANIFEST_DIR")?).join("..");
    let list = repository.join("buf.yaml");
    println!("cargo:rerun-if-changed={}", list.display());
    println!("cargo:rerun-if-env-changed=PROTOC");
    let modules: Vec<PathBuf> = std::fs::read_to_string(&list)?
        .lines()
        .filter_map(|l| l.trim().strip_prefix("- path: "))
        .map(|m| repository.join(m.trim()))
        .collect();
    let mut files = Vec::new();
    for m in &modules {
        println!("cargo:rerun-if-changed={}", m.display());
        collect(m, &mut files)?;
    }
    if files.is_empty() {
        return Err(format!("no .proto file in the modules of {}", list.display()).into());
    }
    let out = PathBuf::from(std::env::var("OUT_DIR")?).join("contracts.bin");
    let mut protoc = Command::new(std::env::var_os("PROTOC").unwrap_or_else(|| "protoc".into()));
    protoc.arg("--include_imports");
    protoc.arg(format!("--descriptor_set_out={}", out.display()));
    for m in &modules {
        protoc.arg("-I").arg(m);
    }
    let status = protoc.args(&files).status()?;
    if !status.success() {
        return Err(format!("protoc failed: {status}").into());
    }
    Ok(())
}
