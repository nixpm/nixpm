fn main() {
    let slug = slugify::slug_with_hash("Polyglot Worker");
    let crc = zlib_ffi::crc32_bytes(slug.as_bytes());
    println!(
        "component=worker lang=rust slug={} zlib={} crc=0x{:08x}",
        slug,
        zlib_ffi::version(),
        crc
    );
}
