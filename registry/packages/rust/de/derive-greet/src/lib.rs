extern crate proc_macro;

use proc_macro::{TokenStream, TokenTree};

/// Function-like proc-macro: `shout_banner!("nixpm")` -> `"<<< NIXPM >>>"`
#[proc_macro]
pub fn shout_banner(input: TokenStream) -> TokenStream {
    let raw = input.to_string();
    let trimmed = raw.trim().trim_matches('"');
    let out = format!("\"<<< {} >>>\"", trimmed.to_uppercase());
    out.parse().expect("valid string literal")
}

/// Derive macro: `#[derive(Greetable)] struct Foo;` -> `impl Foo { pub fn greet(&self) -> &'static str { ... } }`
#[proc_macro_derive(Greetable)]
pub fn derive_greetable(input: TokenStream) -> TokenStream {
    let tokens: Vec<TokenTree> = input.into_iter().collect();
    let mut struct_name = String::new();
    for pair in tokens.windows(2) {
        if let TokenTree::Ident(kw) = &pair[0] {
            if kw.to_string() == "struct" {
                if let TokenTree::Ident(name) = &pair[1] {
                    struct_name = name.to_string();
                    break;
                }
            }
        }
    }
    assert!(!struct_name.is_empty(), "Greetable can only be derived on a struct");
    format!(
        "impl {name} {{ pub fn greet(&self) -> &'static str {{ \"Hello from {name} (via nixpm pre-compiled proc-macro)!\" }} }}",
        name = struct_name
    )
    .parse()
    .expect("valid impl block")
}
