pub fn strcase_version() -> &'static str {
    strcase::api_version()
}

pub fn render_badge(label: &str, status: &str) -> String {
    format!(
        "[{} :: {}]",
        strcase::to_screaming_snake(label),
        strcase::to_upper_kebab(status)
    )
}
