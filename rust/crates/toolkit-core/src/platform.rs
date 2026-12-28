use std::process::Command;

use serde::{Deserialize, Serialize};

/// Host operating system and architecture metadata matching `@actions/core` `platform`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct PlatformDetails {
    pub name: String,
    pub version: String,
    pub platform: String,
    pub arch: String,
    pub is_windows: bool,
    pub is_macos: bool,
    pub is_linux: bool,
}

impl PlatformDetails {
    /// Static compile-time platform flags without spawning subprocesses.
    pub fn current() -> Self {
        Self {
            name: std::env::consts::OS.to_string(),
            version: String::new(),
            platform: node_platform_name().to_string(),
            arch: node_arch_name().to_string(),
            is_windows: cfg!(target_os = "windows"),
            is_macos: cfg!(target_os = "macos"),
            is_linux: cfg!(target_os = "linux"),
        }
    }

    /// Query full OS name and version matching `@actions/core` `platform.getDetails()`.
    pub fn get_details() -> Self {
        let mut details = Self::current();
        let (name, version) = if cfg!(target_os = "macos") {
            get_macos_info()
        } else if cfg!(target_os = "linux") {
            get_linux_info()
        } else if cfg!(target_os = "windows") {
            get_windows_info()
        } else {
            (details.name.clone(), String::new())
        };
        if !name.is_empty() {
            details.name = name;
        }
        details.version = version;
        details
    }
}

fn node_platform_name() -> &'static str {
    match std::env::consts::OS {
        "windows" => "win32",
        other => other,
    }
}

fn node_arch_name() -> &'static str {
    match std::env::consts::ARCH {
        "x86_64" => "x64",
        "aarch64" => "arm64",
        other => other,
    }
}

fn get_macos_info() -> (String, String) {
    let Ok(out) = Command::new("sw_vers").output() else {
        return (String::new(), String::new());
    };
    let stdout = String::from_utf8_lossy(&out.stdout);
    let mut name = String::new();
    let mut version = String::new();
    for line in stdout.lines() {
        if let Some(rest) = line.strip_prefix("ProductName:") {
            name = rest.trim().to_string();
        } else if let Some(rest) = line.strip_prefix("ProductVersion:") {
            version = rest.trim().to_string();
        }
    }
    (name, version)
}

fn get_linux_info() -> (String, String) {
    if let Ok(out) = Command::new("lsb_release").args(["-i", "-r", "-s"]).output() {
        if out.status.success() {
            let stdout = String::from_utf8_lossy(&out.stdout);
            let mut lines = stdout.trim().lines();
            let name = lines.next().unwrap_or("").trim().to_string();
            let version = lines.next().unwrap_or("").trim().to_string();
            if !name.is_empty() || !version.is_empty() {
                return (name, version);
            }
        }
    }
    if let Ok(os_release) = std::fs::read_to_string("/etc/os-release") {
        let mut name = String::new();
        let mut version = String::new();
        for line in os_release.lines() {
            if let Some(rest) = line.strip_prefix("NAME=") {
                name = rest.trim_matches('"').to_string();
            } else if let Some(rest) = line.strip_prefix("VERSION_ID=") {
                version = rest.trim_matches('"').to_string();
            }
        }
        return (name, version);
    }
    (String::new(), String::new())
}

fn get_windows_info() -> (String, String) {
    let run = |expr: &str| {
        Command::new("powershell")
            .args(["-NoProfile", "-Command", expr])
            .output()
            .ok()
            .filter(|o| o.status.success())
            .map(|o| String::from_utf8_lossy(&o.stdout).trim().to_string())
            .unwrap_or_default()
    };
    let name = run("(Get-CimInstance -ClassName Win32_OperatingSystem).Caption");
    let version = run("(Get-CimInstance -ClassName Win32_OperatingSystem).Version");
    (name, version)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn current_platform_has_node_names() {
        let p = PlatformDetails::current();
        assert!(!p.platform.is_empty());
        assert!(!p.arch.is_empty());
    }
}
