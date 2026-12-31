//! virtio-fs share mount helpers for Linux and Windows.
use crate::exec::{self, ExecSpec};
use crate::json::Json;

pub fn default_target() -> &'static str {
    #[cfg(windows)]
    {
        r"C:\vmfe"
    }
    #[cfg(not(windows))]
    {
        "/mnt/vmfe"
    }
}

fn run_argv(argv: &[&str]) -> Result<(i64, String), String> {
    let spec = ExecSpec {
        argv: argv.iter().map(|s| (*s).to_string()).collect(),
        ..Default::default()
    };
    let r = exec::run_exec(&spec, &mut |_| Ok(()))?;
    Ok((
        r.get("exit_code").and_then(Json::as_i64).unwrap_or(-1),
        r.str_or("stderr", ""),
    ))
}

pub fn mount_share(tag: &str, target: &str, unmount: bool) -> Result<Json, String> {
    let mut out = Json::obj();
    #[cfg(unix)]
    {
        if unmount {
            let _ = run_argv(&["umount", "-l", target]);
            out.insert("unmounted", Json::Str(target.into()));
            return Ok(out);
        }
        std::fs::create_dir_all(target).map_err(|e| format!("mkdir {target}: {e}"))?;
        let mounted = std::fs::read_to_string("/proc/mounts")
            .is_ok_and(|s| s.lines().any(|l| l.split_whitespace().nth(1) == Some(target)));
        if !mounted {
            let (code, err) = run_argv(&["mount", "-t", "virtiofs", tag, target])?;
            if code != 0 {
                return Err(format!("mount virtiofs {tag} on {target}: {}", err.trim()));
            }
        }
    }
    #[cfg(windows)]
    {
        if unmount {
            let _ = run_argv(&["sc.exe", "stop", "VirtioFsSvc"]);
            out.insert("unmounted", Json::Str(target.into()));
            return Ok(out);
        }
        // VirtioFsSvc (virtio-win) reads HKLM\SOFTWARE\VirtIO-FS\MountPoint and
        // requires directory mount targets not to pre-exist (WinFsp rule).
        let _ = std::fs::remove_dir(target);
        for key in [r"HKLM\SOFTWARE\VirtIO-FS", r"HKLM\SOFTWARE\Virtio-Win\VIOFS"] {
            let _ = run_argv(&["reg", "add", key, "/v", "MountPoint", "/t", "REG_SZ", "/d", target, "/f"]);
            let _ = run_argv(&["reg", "add", key, "/v", "Tag", "/t", "REG_SZ", "/d", tag, "/f"]);
        }
        let _ = run_argv(&["sc.exe", "stop", "VirtioFsSvc"]);
        let _ = run_argv(&["sc.exe", "start", "VirtioFsSvc"]);
    }
    out.insert("mounted", Json::Str(target.into()));
    out.insert("tag", Json::Str(tag.into()));
    Ok(out)
}
