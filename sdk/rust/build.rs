//! Turns the contracts of the selected features into code, out of the descriptor set kild.binpb
//! (`just gen` writes it from proto/). It needs no protoc and no buf.

use std::path::Path;
use std::{env, fs};

use buffa_codegen::generated::descriptor::FileDescriptorSet;
use syn::visit_mut::{VisitMut, visit_expr_method_call_mut, visit_type_mut};
use syn::{Expr, ExprMethodCall, GenericArgument, Item, PathArguments, TraitItem, Type, TypeParamBound, parse_quote};

const SET: &str = "kild.binpb";

fn main() {
    if let Err(why) = generate() {
        println!("cargo::error=kild-component could not write the code of its contracts: {}", why.replace('\n', " "));
        std::process::exit(1);
    }
}

fn generate() -> Result<(), String> {
    println!("cargo::rerun-if-changed=build.rs");
    let bytes = fs::read(SET).map_err(|e| format!("cannot read {SET}: {e}. It is part of the crate: in a checkout of Kild, run `just gen`"))?;
    let set: FileDescriptorSet = buffa_codegen::tooling_decode_options()?
        .decode_from_slice(&bytes)
        .map_err(|e| format!("{SET} is not a descriptor set: {e}. In a checkout of Kild, run `just gen`"))?;

    let mut kinds = vec!["component".to_owned()];
    kinds.extend(env::vars().filter_map(|(k, _)| Some(k.strip_prefix("CARGO_FEATURE_")?.to_lowercase())));
    let mut files: Vec<String> = kinds.iter().map(|k| format!("kild/{k}/v1/{k}.proto")).collect();
    let mut i = 0;
    while i < files.len() {
        let name = &files[i];
        let file = set.file.iter().find(|f| f.name.as_deref() == Some(name)).ok_or_else(|| {
            format!("{SET} has no {name}. The features in Cargo.toml and the contracts in proto/kild have to match: run `just gen`, or remove the feature")
        })?;
        let imports: Vec<String> = file.dependency.iter().filter(|d| !files.contains(d)).cloned().collect();
        files.extend(imports);
        i += 1;
    }

    connectrpc_build::Config::new()
        .descriptor_set(SET)
        .files(&files)
        .generate_json(false)
        .gate_client_feature(true) // so that `simplify` can tell the clients apart
        .include_file("kild.rs")
        .compile()
        .map_err(|e| format!("{e:#}. The pinned connectrpc-build does not understand this {SET}"))?;

    let out = env::var("OUT_DIR").map_err(|e| e.to_string())?;
    for entry in fs::read_dir(&out).map_err(|e| format!("{out}: {e}"))? {
        let path = entry.map_err(|e| format!("{out}: {e}"))?.path();
        if path.to_string_lossy().ends_with(".__connect.rs") {
            simplify(&path).map_err(|e| format!("{}: {e}", path.display()))?;
        }
    }
    Ok(())
}

/// Leaves the clients out, lets service methods return plain messages, and gives every method a body
/// that answers `unimplemented`, so a component writes only the methods it has.
fn simplify(path: &Path) -> Result<(), String> {
    let mut file = syn::parse_file(&fs::read_to_string(path).map_err(|e| e.to_string())?).map_err(|e| e.to_string())?;
    file.items.retain(|item| match item {
        Item::Struct(x) => !gated(&x.attrs),
        Item::Impl(x) => !gated(&x.attrs),
        _ => true,
    });
    Fix.visit_file_mut(&mut file);
    for item in &mut file.items {
        let Item::Trait(service) = item else { continue };
        if service.ident.to_string().ends_with("Ext") {
            continue;
        }
        for item in &mut service.items {
            let TraitItem::Fn(method) = item else { continue };
            let why = format!("this component does not implement {}.{}", service.ident, method.sig.ident);
            method.default = Some(parse_quote!({ async { Err(::connectrpc::ConnectError::unimplemented(#why)) } }));
            method.semi_token = None;
        }
    }
    fs::write(path, prettyplease::unparse(&file)).map_err(|e| e.to_string())
}

fn gated(attrs: &[syn::Attribute]) -> bool {
    attrs.iter().any(|a| a.path().is_ident("cfg"))
}

/// Replaces `impl Encodable<M> + ...` by `M`, and `svc.method(..)` by `(*svc).method(..)`: `svc` is an Arc,
/// which has a `clone` and a `drop` of its own, and the volume contract has methods with these names.
struct Fix;

impl VisitMut for Fix {
    fn visit_expr_method_call_mut(&mut self, call: &mut ExprMethodCall) {
        if matches!(&*call.receiver, Expr::Path(p) if p.path.is_ident("svc")) {
            call.receiver = parse_quote!((*svc));
        }
        visit_expr_method_call_mut(self, call);
    }

    fn visit_type_mut(&mut self, t: &mut Type) {
        match message(t) {
            Some(m) => *t = m,
            None => visit_type_mut(self, t),
        }
    }
}

fn message(t: &Type) -> Option<Type> {
    let Type::ImplTrait(t) = t else { return None };
    t.bounds.iter().find_map(|b| {
        let TypeParamBound::Trait(b) = b else { return None };
        let last = b.path.segments.last().filter(|s| s.ident == "Encodable")?;
        let PathArguments::AngleBracketed(args) = &last.arguments else { return None };
        args.args.iter().find_map(|a| if let GenericArgument::Type(m) = a { Some(m.clone()) } else { None })
    })
}
