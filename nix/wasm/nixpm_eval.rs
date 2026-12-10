//! Zero-dependency WebAssembly evaluator accelerator for `nixpm.lib.{go,js,rust}`.
//!
//! Invoked via Determinate Nix's `builtins.wasm` (zero IFD when loading the
//! checked-in `nix/nixpm-eval.wasm`). Provides real comment- and string-aware
//! single-pass lexers for Go (`import` + `//go:embed`), JS/TS (`import`/`export`/`require`),
//! and Rust (`use`/`extern crate`/`::`/`!(`) that stream file bytes directly into
//! Wasm linear memory via `read_file_v2` without allocating intermediate Nix strings
//! or regex-split lists on the evaluator heap.

#![allow(clippy::missing_safety_doc)]

use std::collections::{BTreeSet, HashSet};

// ============================================================================
// Determinate Nix `builtins.wasm` host ABI (wasm32 target only)
// ============================================================================

#[cfg(target_arch = "wasm32")]
mod nix_abi {
    use std::alloc::{alloc, handle_alloc_error, Layout};
    use std::collections::BTreeSet;

    #[no_mangle]
    pub extern "C" fn nix_wasm_alloc(size: usize, align: usize) -> *mut u8 {
        let layout = Layout::from_size_align(size, align).expect("invalid layout");
        if size == 0 {
            return align as *mut u8;
        }
        let ptr = unsafe { alloc(layout) };
        if ptr.is_null() {
            handle_alloc_error(layout);
        }
        ptr
    }

    #[no_mangle]
    pub extern "C" fn nix_wasm_init_v1() {
        std::panic::set_hook(Box::new(|info| {
            nix_panic(&format!("{}", info));
        }));
    }

    #[repr(transparent)]
    #[derive(Clone, Copy, Debug, Eq, PartialEq, Hash)]
    pub struct Value(pub u32);

    #[link(wasm_import_module = "env")]
    extern "C" {
        fn panic(ptr: *const u8, len: usize) -> !;
        fn make_string(ptr: *const u8, len: usize) -> Value;
        fn copy_string(value: u32, ptr: *mut u8, max_len: usize) -> usize;
        fn make_path(base: u32, ptr: *const u8, len: usize) -> Value;
        fn make_list(ptr: *const Value, len: usize) -> Value;
        fn copy_list(value: u32, ptr: *mut Value, max_len: usize) -> usize;
        #[allow(improper_ctypes)]
        fn make_attrset(ptr: *const (&str, Value), len: usize) -> Value;
        fn get_attr(value: u32, ptr: *const u8, len: usize) -> u32;
        fn read_file_v2(value: u32) -> u64;
    }

    pub fn nix_panic(s: &str) -> ! {
        unsafe { panic(s.as_ptr(), s.len()) }
    }

    impl Value {
        pub fn make_string(s: &str) -> Value {
            unsafe { make_string(s.as_ptr(), s.len()) }
        }

        pub fn get_string(self) -> String {
            unsafe {
                let mut buf = [0u8; 256];
                let len = copy_string(self.0, buf.as_mut_ptr(), buf.len());
                if len > buf.len() {
                    let mut v = vec![0u8; len];
                    let len2 = copy_string(self.0, v.as_mut_ptr(), v.len());
                    debug_assert_eq!(len, len2);
                    String::from_utf8_unchecked(v)
                } else {
                    String::from_utf8_unchecked(buf[..len].to_vec())
                }
            }
        }

        pub fn make_path(self, rel: &str) -> Value {
            unsafe { make_path(self.0, rel.as_ptr(), rel.len()) }
        }

        pub fn make_list(items: &[Value]) -> Value {
            unsafe { make_list(items.as_ptr(), items.len()) }
        }

        pub fn get_list(self) -> Vec<Value> {
            unsafe {
                let mut buf = [Value(0); 64];
                let len = copy_list(self.0, buf.as_mut_ptr(), buf.len());
                if len > buf.len() {
                    let mut v = vec![Value(0); len];
                    let len2 = copy_list(self.0, v.as_mut_ptr(), v.len());
                    debug_assert_eq!(len, len2);
                    v
                } else {
                    buf[..len].to_vec()
                }
            }
        }

        pub fn make_attrset(attrs: &[(&str, Value)]) -> Value {
            unsafe { make_attrset(attrs.as_ptr(), attrs.len()) }
        }

        pub fn get_attr(self, name: &str) -> Option<Value> {
            let id = unsafe { get_attr(self.0, name.as_ptr(), name.len()) };
            if id == 0 {
                None
            } else {
                Some(Value(id))
            }
        }

        pub fn read_file(self) -> Vec<u8> {
            unsafe {
                let packed = read_file_v2(self.0);
                let ptr = packed as u32 as *mut u8;
                let len = (packed >> 32) as usize;
                Vec::from_raw_parts(ptr, len, len)
            }
        }
    }

    pub fn make_string_list(xs: &BTreeSet<String>) -> Value {
        let vals: Vec<Value> = xs.iter().map(|s| Value::make_string(s)).collect();
        Value::make_list(&vals)
    }
}

// ============================================================================
// 1. Go single-pass lexer: `import` + `//go:embed` (comment & string aware)
// ============================================================================

#[derive(Debug, Default, PartialEq, Eq)]
pub struct GoFileScan {
    pub local_deps: Vec<String>,
    pub embed_patterns: Vec<String>,
}

pub fn parse_go_bytes(bytes: &[u8], mod_path: &str) -> GoFileScan {
    let mut local_deps = Vec::new();
    let mut embed_patterns = Vec::new();
    let n = bytes.len();
    let mut i = 0;

    let mut in_header = true;
    let mut seen_package = false;
    let mut in_import_block = false;
    let mut expect_import_spec = false;
    let mut at_line_start = true;

    let mod_prefix_len = mod_path.len();
    let mut check_import = |raw: &str| {
        if raw == mod_path {
            local_deps.push(".".to_string());
        } else if raw.len() > mod_prefix_len
            && raw.starts_with(mod_path)
            && raw.as_bytes()[mod_prefix_len] == b'/'
        {
            local_deps.push(raw[mod_prefix_len + 1..].to_string());
        }
    };

    while i < n {
        let b = bytes[i];

        // Line comment `// ...` (also captures top-level `//go:embed ...`)
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'/' {
            let line_start = i;
            i += 2;
            while i < n && bytes[i] != b'\n' {
                i += 1;
            }
            if at_line_start {
                let comment = &bytes[line_start..i];
                if let Some(rest) = comment.strip_prefix(b"//go:embed") {
                    if rest.first().map_or(false, |&c| c == b' ' || c == b'\t') {
                        if let Ok(s) = std::str::from_utf8(rest) {
                            parse_go_embed_line(s, &mut embed_patterns);
                        }
                    }
                }
            }
            continue;
        }

        // Block comment `/* ... */`
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'*' {
            i += 2;
            while i + 1 < n && !(bytes[i] == b'*' && bytes[i + 1] == b'/') {
                i += 1;
            }
            if i + 1 < n {
                i += 2;
            }
            at_line_start = false;
            continue;
        }

        // Raw string literal `` `...` ``
        if b == b'`' {
            let start = i + 1;
            i += 1;
            while i < n && bytes[i] != b'`' {
                i += 1;
            }
            if in_header && (in_import_block || expect_import_spec) {
                if let Ok(s) = std::str::from_utf8(&bytes[start..i]) {
                    check_import(s);
                }
                expect_import_spec = false;
            }
            if i < n {
                i += 1;
            }
            at_line_start = false;
            continue;
        }

        // Interpreted string literal `"..."`
        if b == b'"' {
            let start = i + 1;
            i += 1;
            while i < n && bytes[i] != b'"' {
                if bytes[i] == b'\\' && i + 1 < n {
                    i += 2;
                } else {
                    i += 1;
                }
            }
            if in_header && (in_import_block || expect_import_spec) {
                if let Ok(s) = std::str::from_utf8(&bytes[start..i]) {
                    check_import(s);
                }
                expect_import_spec = false;
            }
            if i < n {
                i += 1;
            }
            at_line_start = false;
            continue;
        }

        // Rune literal `'...'`
        if b == b'\'' {
            i += 1;
            while i < n && bytes[i] != b'\'' {
                if bytes[i] == b'\\' && i + 1 < n {
                    i += 2;
                } else {
                    i += 1;
                }
            }
            if i < n {
                i += 1;
            }
            at_line_start = false;
            continue;
        }

        if b == b'\n' {
            at_line_start = true;
            if !in_import_block {
                expect_import_spec = false;
            }
            i += 1;
            continue;
        }

        if b == b' ' || b == b'\t' || b == b'\r' {
            i += 1;
            continue;
        }

        if in_header {
            if b == b'(' && expect_import_spec {
                in_import_block = true;
                expect_import_spec = false;
                at_line_start = false;
                i += 1;
                continue;
            }
            if b == b')' && in_import_block {
                in_import_block = false;
                at_line_start = false;
                i += 1;
                continue;
            }
            if b.is_ascii_alphabetic() || b == b'_' {
                let start = i;
                while i < n && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_') {
                    i += 1;
                }
                let word = &bytes[start..i];
                if !in_import_block && !expect_import_spec {
                    if !seen_package && word == b"package" {
                        seen_package = true;
                    } else if seen_package && word == b"import" {
                        expect_import_spec = true;
                    } else if seen_package
                        && (word == b"func"
                            || word == b"type"
                            || word == b"var"
                            || word == b"const")
                    {
                        in_header = false;
                    }
                }
                at_line_start = false;
                continue;
            }
        }

        at_line_start = false;
        i += 1;
    }

    GoFileScan {
        local_deps,
        embed_patterns,
    }
}

/// Parse space-separated or quoted patterns from the remainder of a `//go:embed` line.
fn parse_go_embed_line(rest: &str, out: &mut Vec<String>) {
    let bytes = rest.as_bytes();
    let n = bytes.len();
    let mut i = 0;
    while i < n {
        while i < n && (bytes[i] == b' ' || bytes[i] == b'\t' || bytes[i] == b'\r') {
            i += 1;
        }
        if i >= n {
            break;
        }
        if bytes[i] == b'"' || bytes[i] == b'`' {
            let q = bytes[i];
            i += 1;
            let start = i;
            while i < n && bytes[i] != q {
                if q == b'"' && bytes[i] == b'\\' && i + 1 < n {
                    i += 2;
                } else {
                    i += 1;
                }
            }
            if start < i {
                out.push(rest[start..i].to_string());
            }
            if i < n {
                i += 1;
            }
        } else {
            let start = i;
            while i < n && bytes[i] != b' ' && bytes[i] != b'\t' && bytes[i] != b'\r' {
                i += 1;
            }
            if start < i {
                out.push(rest[start..i].to_string());
            }
        }
    }
}

// ============================================================================
// 2. JS/TS single-pass lexer: static `import`/`export ... from`/`require()`
// ============================================================================

pub fn extract_js_specifiers(bytes: &[u8]) -> Vec<String> {
    let mut specs = Vec::new();
    let n = bytes.len();
    let mut i = 0;

    let read_quoted = |bytes: &[u8], mut j: usize| -> Option<(String, usize)> {
        while j < bytes.len()
            && (bytes[j] == b' ' || bytes[j] == b'\t' || bytes[j] == b'\r' || bytes[j] == b'\n')
        {
            j += 1;
        }
        if j >= bytes.len() {
            return None;
        }
        let q = bytes[j];
        if q != b'"' && q != b'\'' {
            return None;
        }
        j += 1;
        let start = j;
        while j < bytes.len() && bytes[j] != q {
            if bytes[j] == b'\\' && j + 1 < bytes.len() {
                j += 2;
            } else {
                j += 1;
            }
        }
        let s = std::str::from_utf8(&bytes[start..j]).ok()?.to_string();
        if j < bytes.len() {
            j += 1;
        }
        Some((s, j))
    };

    while i < n {
        let b = bytes[i];
        // Line comment
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'/' {
            i += 2;
            while i < n && bytes[i] != b'\n' {
                i += 1;
            }
            continue;
        }
        // Block comment
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'*' {
            i += 2;
            while i + 1 < n && !(bytes[i] == b'*' && bytes[i + 1] == b'/') {
                i += 1;
            }
            if i + 1 < n {
                i += 2;
            }
            continue;
        }
        // Skip string / template literals so fake imports inside strings never match
        if b == b'"' || b == b'\'' || b == b'`' {
            let q = b;
            i += 1;
            while i < n && bytes[i] != q {
                if bytes[i] == b'\\' && i + 1 < n {
                    i += 2;
                } else {
                    i += 1;
                }
            }
            if i < n {
                i += 1;
            }
            continue;
        }
        // Keywords: `from`, `import`, `require`
        if b.is_ascii_alphabetic() || b == b'_' || b == b'$' {
            let start = i;
            while i < n && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_' || bytes[i] == b'$')
            {
                i += 1;
            }
            let word = &bytes[start..i];
            if word == b"from" {
                if let Some((spec, next)) = read_quoted(bytes, i) {
                    specs.push(spec);
                    i = next;
                }
            } else if word == b"import" {
                let mut j = i;
                while j < n && (bytes[j] == b' ' || bytes[j] == b'\t') {
                    j += 1;
                }
                if j < n && bytes[j] == b'(' {
                    if let Some((spec, next)) = read_quoted(bytes, j + 1) {
                        specs.push(spec);
                        i = next;
                    }
                } else if let Some((spec, next)) = read_quoted(bytes, j) {
                    specs.push(spec);
                    i = next;
                }
            } else if word == b"require" {
                let mut j = i;
                while j < n && (bytes[j] == b' ' || bytes[j] == b'\t') {
                    j += 1;
                }
                if j < n && bytes[j] == b'(' {
                    if let Some((spec, next)) = read_quoted(bytes, j + 1) {
                        specs.push(spec);
                        i = next;
                    }
                }
            }
            continue;
        }
        i += 1;
    }
    specs
}

// ============================================================================
// 3. Rust single-pass lexer: `use`/`extern crate`/`::`/`!(` (nested comments + raw strings)
// ============================================================================

pub fn extract_rust_refs(bytes: &[u8], ws_set: &HashSet<String>) -> Vec<String> {
    let mut found = BTreeSet::new();
    let n = bytes.len();
    let mut i = 0;
    let mut prev_was_use = false;
    let mut prev_was_extern = false;

    while i < n {
        let b = bytes[i];
        // Line comment
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'/' {
            i += 2;
            while i < n && bytes[i] != b'\n' {
                i += 1;
            }
            continue;
        }
        // Nested block comment `/* ... /* ... */ ... */`
        if b == b'/' && i + 1 < n && bytes[i + 1] == b'*' {
            let mut depth = 1usize;
            i += 2;
            while i + 1 < n && depth > 0 {
                if bytes[i] == b'/' && bytes[i + 1] == b'*' {
                    depth += 1;
                    i += 2;
                } else if bytes[i] == b'*' && bytes[i + 1] == b'/' {
                    depth -= 1;
                    i += 2;
                } else {
                    i += 1;
                }
            }
            continue;
        }
        // Raw string literal `r"..."`, `r#"..."#`, `br#"..."#`
        if (b == b'r' || (b == b'b' && i + 1 < n && bytes[i + 1] == b'r'))
            && i + 1 < n
        {
            let r_pos = if b == b'r' { i } else { i + 1 };
            let mut j = r_pos + 1;
            let mut hashes = 0usize;
            while j < n && bytes[j] == b'#' {
                hashes += 1;
                j += 1;
            }
            if j < n && bytes[j] == b'"' {
                j += 1;
                while j < n {
                    if bytes[j] == b'"' {
                        let mut h = 0;
                        while j + 1 + h < n && h < hashes && bytes[j + 1 + h] == b'#' {
                            h += 1;
                        }
                        if h == hashes {
                            j += 1 + hashes;
                            break;
                        }
                    }
                    j += 1;
                }
                i = j;
                prev_was_use = false;
                prev_was_extern = false;
                continue;
            }
        }
        // Regular string literal `"..."`
        if b == b'"' {
            i += 1;
            while i < n && bytes[i] != b'"' {
                if bytes[i] == b'\\' && i + 1 < n {
                    i += 2;
                } else {
                    i += 1;
                }
            }
            if i < n {
                i += 1;
            }
            prev_was_use = false;
            prev_was_extern = false;
            continue;
        }
        // Identifier
        if b.is_ascii_alphabetic() || b == b'_' {
            let start = i;
            while i < n && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_') {
                i += 1;
            }
            let word = unsafe { std::str::from_utf8_unchecked(&bytes[start..i]) };
            if word == "use" {
                prev_was_use = true;
                prev_was_extern = false;
                continue;
            }
            if word == "extern" {
                prev_was_extern = true;
                prev_was_use = false;
                continue;
            }
            if word == "crate" && prev_was_extern {
                prev_was_use = true;
                prev_was_extern = false;
                continue;
            }
            if ws_set.contains(word) {
                if prev_was_use {
                    found.insert(word.to_string());
                } else {
                    let mut j = i;
                    while j < n && (bytes[j] == b' ' || bytes[j] == b'\t') {
                        j += 1;
                    }
                    if (j + 1 < n && bytes[j] == b':' && bytes[j + 1] == b':')
                        || (j + 1 < n && bytes[j] == b'!' && bytes[j + 1] == b'(')
                    {
                        found.insert(word.to_string());
                    }
                }
            }
            prev_was_use = false;
            prev_was_extern = false;
            continue;
        }
        if b != b' ' && b != b'\t' && b != b'\n' && b != b'\r' {
            prev_was_use = false;
            prev_was_extern = false;
        }
        i += 1;
    }
    found.into_iter().collect()
}

// ============================================================================
// Exported `builtins.wasm` entry points (zero host readDir/pathExists callbacks!)
// ============================================================================

/// Scan a Go package directory's `.go` files (already enumerated by Nix's lazy trie).
/// Input:  `{ dir = <path>; files = [ "a.go" "b.go" ]; module = "example.com/mod"; }`
/// Output: `{ localDeps = [ ... ]; embedPatterns = [ ... ]; }`
#[cfg(target_arch = "wasm32")]
#[no_mangle]
pub extern "C" fn go_scan_files(arg: nix_abi::Value) -> nix_abi::Value {
    let dir = arg.get_attr("dir").expect("missing dir");
    let files = arg.get_attr("files").expect("missing files").get_list();
    let mod_path = arg.get_attr("module").expect("missing module").get_string();

    let mut deps = BTreeSet::new();
    let mut embeds = BTreeSet::new();

    for f in files {
        let rel = f.get_string();
        let bytes = dir.make_path(&rel).read_file();
        let scan = parse_go_bytes(&bytes, &mod_path);
        for d in scan.local_deps {
            deps.insert(d);
        }
        for p in scan.embed_patterns {
            embeds.insert(p);
        }
    }

    nix_abi::Value::make_attrset(&[
        ("localDeps", nix_abi::make_string_list(&deps)),
        ("embedPatterns", nix_abi::make_string_list(&embeds)),
    ])
}

/// Scan a list of JS/TS files relative to `src` and return unique matched workspace package names.
/// Input:  `{ src = <path>; files = [ "apps/web/src/index.ts" ... ]; wsNames = [ "@mono/core" ... ]; }`
/// Output: `[ "@mono/core" ... ]`
#[cfg(target_arch = "wasm32")]
#[no_mangle]
pub extern "C" fn js_scan_files(arg: nix_abi::Value) -> nix_abi::Value {
    let src = arg.get_attr("src").expect("missing src");
    let files = arg.get_attr("files").expect("missing files").get_list();
    let ws_vals = arg.get_attr("wsNames").expect("missing wsNames").get_list();

    let mut ws_exact: HashSet<String> = HashSet::with_capacity(ws_vals.len());
    let mut ws_list: Vec<String> = Vec::with_capacity(ws_vals.len());
    for v in ws_vals {
        let s = v.get_string();
        ws_exact.insert(s.clone());
        ws_list.push(s);
    }

    let mut matched = BTreeSet::new();
    for f in files {
        let rel = f.get_string();
        let bytes = src.make_path(&rel).read_file();
        for spec in extract_js_specifiers(&bytes) {
            if ws_exact.contains(&spec) {
                matched.insert(spec);
            } else {
                for name in &ws_list {
                    if spec.len() > name.len()
                        && spec.starts_with(name.as_str())
                        && spec.as_bytes()[name.len()] == b'/'
                    {
                        matched.insert(name.clone());
                        break;
                    }
                }
            }
        }
    }

    nix_abi::make_string_list(&matched)
}

/// Scan a list of `.rs` files relative to `src` and return unique referenced workspace crate idents.
/// Input:  `{ src = <path>; files = [ "apps/svc/src/main.rs" ... ]; wsIdents = [ "core" ... ]; }`
/// Output: `[ "core" ... ]`
#[cfg(target_arch = "wasm32")]
#[no_mangle]
pub extern "C" fn rust_scan_files(arg: nix_abi::Value) -> nix_abi::Value {
    let src = arg.get_attr("src").expect("missing src");
    let files = arg.get_attr("files").expect("missing files").get_list();
    let ws_vals = arg.get_attr("wsIdents").expect("missing wsIdents").get_list();

    let mut ws_set: HashSet<String> = HashSet::with_capacity(ws_vals.len());
    for v in ws_vals {
        ws_set.insert(v.get_string());
    }

    let mut matched = BTreeSet::new();
    for f in files {
        let rel = f.get_string();
        let bytes = src.make_path(&rel).read_file();
        for ident in extract_rust_refs(&bytes, &ws_set) {
            matched.insert(ident);
        }
    }

    nix_abi::make_string_list(&matched)
}

// ============================================================================
// Native unit tests (`rustc --test nix/wasm/nixpm_eval.rs`)
// ============================================================================

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn go_lexer_ignores_block_comments_and_raw_strings() {
        let src = br#"
package main

/*
import "example.com/mod/pkg/ghost"
*/
import (
    "fmt"
    alias "example.com/mod/pkg/real"
    _ "example.com/mod"
    // "example.com/mod/pkg/linecomment"
)

//go:embed assets/*.txt "quoted dir/file.sql"
var embedded string

func main() {
    _ = `
//go:embed fake/embed
import "example.com/mod/pkg/inraw"
`
    fmt.Println(alias.X, embedded)
}
"#;
        let scan = parse_go_bytes(src, "example.com/mod");
        assert_eq!(scan.local_deps, vec!["pkg/real", "."]);
        assert_eq!(
            scan.embed_patterns,
            vec!["assets/*.txt", "quoted dir/file.sql"]
        );
    }

    #[test]
    fn js_lexer_ignores_comments_and_template_literals() {
        let src = br#"
// import { a } from "@mono/commented";
/* export * from "@mono/block"; */
import { x } from "@mono/real-a";
export { y } from '@mono/real-b/sub';
const z = require("@mono/real-c");
const dyn = import('@mono/real-d');
const tpl = `import { fake } from "@mono/template";`;
const str = "require('@mono/string')";
"#;
        let specs = extract_js_specifiers(src);
        assert_eq!(
            specs,
            vec![
                "@mono/real-a",
                "@mono/real-b/sub",
                "@mono/real-c",
                "@mono/real-d",
            ]
        );
    }

    #[test]
    fn rust_lexer_ignores_nested_comments_and_raw_strings() {
        let src = br##"
/* outer /* use ghost_a::foo; */ ghost_b::bar(); */
// use ghost_c::baz;
use real_a::Thing;
extern crate real_b;

fn main() {
    let _ = r#"real_ghost::nope() use ghost_d::nope;"#;
    let _ = "ghost_e::nope()";
    let _ = real_c::compute();
    let _ = real_macro!(1, 2);
}
"##;
        let ws: HashSet<String> = [
            "ghost_a",
            "ghost_b",
            "ghost_c",
            "ghost_d",
            "ghost_e",
            "real_ghost",
            "real_a",
            "real_b",
            "real_c",
            "real_macro",
        ]
        .iter()
        .map(|s| s.to_string())
        .collect();
        let refs = extract_rust_refs(src, &ws);
        assert_eq!(refs, vec!["real_a", "real_b", "real_c", "real_macro"]);
    }
}
