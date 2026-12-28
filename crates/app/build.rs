//! Embeds the Windows icon, version info and manifest into `xehn.exe`.
//!
//! `windres` comes from w64devkit (same toolchain as the C compiler in
//! `.cargo/config.toml`); override with the `WINDRES` environment variable.

use std::path::PathBuf;
use std::process::Command;

fn main() {
    println!("cargo:rerun-if-changed=xehn.rc");
    println!("cargo:rerun-if-changed=xehn.manifest");
    println!("cargo:rerun-if-changed=../../assets/xehn.ico");
    println!("cargo:rerun-if-env-changed=WINDRES");

    let target = std::env::var("TARGET").unwrap_or_default();
    if !target.contains("windows-gnu") {
        return;
    }

    let windres = std::env::var("WINDRES")
        .unwrap_or_else(|_| "D:/soft/w64devkit/bin/windres.exe".to_string());
    let manifest_dir = PathBuf::from(std::env::var("CARGO_MANIFEST_DIR").unwrap());
    let root = manifest_dir
        .parent()
        .and_then(|p| p.parent())
        .expect("crates/app is two levels below the workspace root")
        .to_path_buf();
    let out_dir = PathBuf::from(std::env::var("OUT_DIR").unwrap());
    let obj = out_dir.join("xehn-res.o");

    let status = Command::new(&windres)
        .arg("--target=pe-x86-64")
        .arg("-I")
        .arg(&manifest_dir)
        .arg("-I")
        .arg(&root)
        .arg("-i")
        .arg(manifest_dir.join("xehn.rc"))
        .arg("-o")
        .arg(&obj)
        .arg("-O")
        .arg("coff")
        .status();
    match status {
        Ok(s) if s.success() => {
            println!("cargo:rustc-link-arg={}", obj.display());
        }
        Ok(s) => panic!("windres failed with exit status {s}"),
        Err(err) => panic!("failed to run windres ({windres}): {err}"),
    }
}
