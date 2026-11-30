pub fn api_version() -> &'static str {
    "2.0.0"
}

pub fn to_screaming_snake(input: &str) -> String {
    let mut out = String::new();
    let mut prev_sep = true;
    for ch in input.chars() {
        if ch.is_ascii_alphanumeric() {
            out.push(ch.to_ascii_uppercase());
            prev_sep = false;
        } else if !prev_sep {
            out.push('_');
            prev_sep = true;
        }
    }
    out.trim_end_matches('_').to_string()
}

pub fn to_upper_kebab(input: &str) -> String {
    to_screaming_snake(input).replace('_', "-")
}
