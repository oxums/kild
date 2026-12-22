//! Turns guest.binpb (kild.guest.v1 and what it imports, written by `just gen`) into Rust. No protoc, no buf.

use std::path::Path;
use std::{env, fs};

use buffa_codegen::generated::descriptor::FileDescriptorSet;
use buffa_codegen::{CodeGenConfig, GeneratedFileKind, IncludeMode};

const SET: &str = "guest.binpb";

fn main() {
    if let Err(why) = generate() {
        println!("cargo::error=kild-init could not write the code of kild.guest.v1: {}", why.replace('\n', " "));
        std::process::exit(1);
    }
}

fn generate() -> Result<(), String> {
    println!("cargo::rerun-if-changed=build.rs");
    println!("cargo::rerun-if-changed={SET}");
    let bytes = fs::read(SET).map_err(|e| format!("cannot read {SET}: {e}. Run `just gen` in Kild's root"))?;
    let set: FileDescriptorSet = buffa_codegen::tooling_decode_options()?
        .decode_from_slice(&bytes)
        .map_err(|e| format!("{SET} is not a descriptor set: {e}. Run `just gen` in Kild's root"))?;
    let names: Vec<String> = set.file.iter().filter_map(|f| f.name.clone()).collect();
    let mut config = CodeGenConfig::default();
    config.generate_views = false;
    config.preserve_unknown_fields = false;
    let files = buffa_codegen::generate(&set.file, &names, &config).map_err(|e| e.to_string())?;

    let out = env::var("OUT_DIR").map_err(|e| e.to_string())?;
    let write =
        |name: &str, text: &str| fs::write(Path::new(&out).join(name), text).map_err(|e| format!("{name}: {e}"));
    for f in &files {
        write(&f.name, &f.content)?;
    }
    let packages: Vec<(&str, &str)> = files
        .iter()
        .filter(|f| matches!(f.kind, GeneratedFileKind::PackageMod))
        .map(|f| (f.name.as_str(), f.package.as_str()))
        .collect();
    write("proto.rs", &buffa_codegen::generate_module_tree(&packages, IncludeMode::OutDir, false))
}
