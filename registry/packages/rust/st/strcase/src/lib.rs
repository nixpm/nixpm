pub fn api_version() -> &'static str {
    "1.0.0"
}

pub fn to_kebab(input: &str) -> String {
    let mut out = String::new();
    let mut prev_sep = true;
    for ch in input.chars() {
        if ch.is_ascii_alphanumeric() {
            out.push(ch.to_ascii_lowercase());
            prev_sep = false;
        } else if !prev_sep {
            out.push('-');
            prev_sep = true;
        }
    }
    out.trim_end_matches('-').to_string()
}

pub fn to_snake(input: &str) -> String {
    to_kebab(input).replace('-', "_")
}
