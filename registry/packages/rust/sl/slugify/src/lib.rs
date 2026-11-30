pub fn strcase_version() -> &'static str {
    strcase::api_version()
}

pub fn slug_with_hash(title: &str) -> String {
    let slug = strcase::to_kebab(title);
    let digest = hexutil::fnv1a_hex(title);
    format!("{}-{}", slug, &digest[..8])
}
