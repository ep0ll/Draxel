use std::path::MAIN_SEPARATOR_STR;

/// Converts the given path to POSIX form by replacing `\` with `/`.
pub fn to_posix_path(path: &str) -> String {
    path.replace('\\', "/")
}

/// Converts the given path to Win32 form by replacing `/` with `\`.
pub fn to_win32_path(path: &str) -> String {
    path.replace('/', "\\")
}

/// Converts the given path to the host platform's path separator form,
/// replacing both `/` and `\` with `std::path::MAIN_SEPARATOR`.
pub fn to_platform_path(path: &str) -> String {
    path.replace(['/', '\\'], MAIN_SEPARATOR_STR)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn converts_path_separators() {
        assert_eq!(to_posix_path(r"a\b\c"), "a/b/c");
        assert_eq!(to_win32_path("a/b/c"), r"a\b\c");
        #[cfg(not(windows))]
        assert_eq!(to_platform_path(r"a\b/c"), "a/b/c");
        #[cfg(windows)]
        assert_eq!(to_platform_path(r"a\b/c"), r"a\b\c");
    }
}
