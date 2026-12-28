/// Converts the given path to POSIX form by replacing `\` with `/`.
pub fn to_posix_path(path: &str) -> String {
    path.replace('\\', "/")
}

/// Converts the given path to Win32 form by replacing `/` with `\`.
pub fn to_win32_path(path: &str) -> String {
    path.replace('/', "\\")
}

/// Converts the given path to the host platform's path separator form.
pub fn to_platform_path(path: &str) -> String {
    if cfg!(windows) {
        to_win32_path(path)
    } else {
        to_posix_path(path)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn converts_path_separators() {
        assert_eq!(to_posix_path(r"a\b\c"), "a/b/c");
        assert_eq!(to_win32_path("a/b/c"), r"a\b\c");
    }
}
