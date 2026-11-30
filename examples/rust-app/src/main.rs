use derive_greet::{shout_banner, Greetable};

#[derive(Greetable)]
struct NixpmEngine;

fn main() {
    let engine = NixpmEngine;
    println!("{}", shout_banner!("rust without cargo"));
    println!("{}", engine.greet());

    let slug = slugify::slug_with_hash("Universal Nix Binary Cache!");
    let status = badge::render_badge("cache status", "100 percent hit");
    println!("slug:    {}", slug);
    println!("badge:   {}", status);
    println!(
        "diamond: slugify->strcase@{} | badge->strcase@{}",
        slugify::strcase_version(),
        badge::strcase_version()
    );

    let zver = zlib_ffi::version();
    let checksum = zlib_ffi::crc32_bytes(b"nixpm-universal-cache");
    println!("zlib:    v{} (crc32=0x{:08x})", zver, checksum);

    assert_eq!(slugify::strcase_version(), "1.0.0");
    assert_eq!(badge::strcase_version(), "2.0.0");
    assert!(!zver.is_empty());
}
