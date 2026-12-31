//! Request dispatcher and connection loop for the vmfe guest agent.
use crate::docker;
use crate::exec::{self, ExecSpec};
use crate::json::{self, Json};
use crate::mount;
use crate::net::{self, NetConfig};
use crate::transport::Connection;
use std::io;

pub const AGENT_VERSION: &str = "0.1.0";

#[derive(Default)]
pub struct Server {
    pub shutdown: bool,
}

pub fn platform_info() -> Json {
    let mut info = Json::obj();
    info.insert("agent", Json::Str(format!("vmfe-guest/{AGENT_VERSION}")));
    info.insert("os", Json::Str(std::env::consts::OS.into()));
    info.insert("arch", Json::Str(std::env::consts::ARCH.into()));
    let host = std::fs::read_to_string("/etc/hostname")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .or_else(|| std::env::var("COMPUTERNAME").ok())
        .or_else(|| std::env::var("HOSTNAME").ok())
        .unwrap_or_else(|| "unknown".into());
    info.insert("hostname", Json::Str(host));
    let kernel = std::fs::read_to_string("/proc/sys/kernel/osrelease")
        .ok()
        .map(|s| s.trim().to_string())
        .or_else(|| std::env::var("OS").ok())
        .unwrap_or_else(|| "unknown".into());
    info.insert("kernel", Json::Str(kernel));
    #[cfg(unix)]
    {
        let mut ifaces = Vec::new();
        if let Ok(es) = std::fs::read_dir("/sys/class/net") {
            for e in es.flatten() {
                let mut it = Json::obj();
                it.insert("name", Json::Str(e.file_name().to_string_lossy().into_owned()));
                it.insert(
                    "mac",
                    Json::Str(
                        std::fs::read_to_string(e.path().join("address"))
                            .map(|s| s.trim().to_string())
                            .unwrap_or_default(),
                    ),
                );
                it.insert(
                    "state",
                    Json::Str(
                        std::fs::read_to_string(e.path().join("operstate"))
                            .map(|s| s.trim().to_string())
                            .unwrap_or_default(),
                    ),
                );
                ifaces.push(it);
            }
        }
        info.insert("interfaces", Json::Arr(ifaces));
        let mut shares = Vec::new();
        if let Ok(m) = std::fs::read_to_string("/proc/mounts") {
            for l in m.lines() {
                let p: Vec<&str> = l.split_whitespace().collect();
                if p.len() >= 3 && p[2] == "virtiofs" {
                    let mut it = Json::obj();
                    it.insert("tag", Json::Str(p[0].into()));
                    it.insert("target", Json::Str(p[1].into()));
                    shares.push(it);
                }
            }
        }
        info.insert("virtiofs", Json::Arr(shares));
    }
    info
}

fn read_file(req: &Json) -> Result<Json, String> {
    let path = req.str_or("path", "");
    if path.is_empty() {
        return Err("read_file requires 'path'".into());
    }
    let data = std::fs::read(&path).map_err(|e| format!("read {path}: {e}"))?;
    let (val, b64) = json::text_or_b64(&data);
    let mut r = Json::obj();
    r.insert("path", Json::Str(path));
    r.insert("data", val);
    if b64 {
        r.insert("b64", Json::Bool(true));
    }
    r.insert("bytes", Json::Num(data.len() as f64));
    Ok(r)
}

fn write_file(req: &Json) -> Result<Json, String> {
    let path = req.str_or("path", "");
    if path.is_empty() {
        return Err("write_file requires 'path'".into());
    }
    let raw = req.get("data").and_then(Json::as_str).unwrap_or("");
    let bytes = if req.bool_or("b64", false) {
        json::b64_decode(raw)?
    } else {
        raw.as_bytes().to_vec()
    };
    if let Some(p) = std::path::Path::new(&path).parent() {
        let _ = std::fs::create_dir_all(p);
    }
    std::fs::write(&path, &bytes).map_err(|e| format!("write {path}: {e}"))?;
    #[cfg(unix)]
    if let Some(mode) = req.u64_opt("mode") {
        use std::os::unix::fs::PermissionsExt;
        let _ = std::fs::set_permissions(&path, std::fs::Permissions::from_mode(mode as u32));
    }
    let mut r = Json::obj();
    r.insert("path", Json::Str(path));
    r.insert("bytes", Json::Num(bytes.len() as f64));
    Ok(r)
}

fn schedule_shutdown(reboot: bool) {
    std::thread::spawn(move || {
        std::thread::sleep(std::time::Duration::from_millis(300));
        #[cfg(unix)]
        {
            let flag = if reboot { "-r" } else { "-h" };
            let spec = ExecSpec {
                argv: vec!["shutdown".into(), flag.into(), "now".into()],
                ..Default::default()
            };
            if exec::run_exec(&spec, &mut |_| Ok(())).is_err() {
                let fallback = if reboot { "reboot" } else { "poweroff" };
                let s2 = ExecSpec {
                    command: Some(fallback.into()),
                    ..Default::default()
                };
                let _ = exec::run_exec(&s2, &mut |_| Ok(()));
            }
        }
        #[cfg(windows)]
        {
            let flag = if reboot { "/r" } else { "/s" };
            let spec = ExecSpec {
                argv: vec!["shutdown".into(), flag.into(), "/t".into(), "0".into()],
                ..Default::default()
            };
            let _ = exec::run_exec(&spec, &mut |_| Ok(()));
        }
    });
}

impl Server {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn dispatch(&mut self, req: &Json, emit: &mut dyn FnMut(Json) -> io::Result<()>) -> Result<Json, String> {
        let cmd = req.str_or("cmd", "");
        let mut r = Json::obj();
        match cmd.as_str() {
            "ping" => {
                r.insert("pong", Json::Bool(true));
                r.insert("agent", Json::Str(format!("vmfe-guest/{AGENT_VERSION}")));
                r.insert("os", Json::Str(std::env::consts::OS.into()));
            }
            "info" => return Ok(platform_info()),
            "exec" => {
                let spec = ExecSpec::from_json(req);
                if spec.argv.is_empty() && spec.command.is_none() {
                    return Err("exec requires 'argv' or 'command'".into());
                }
                return exec::run_exec(&spec, emit);
            }
            "wait_pid" => {
                let pid = req.u64_opt("pid").ok_or("wait_pid requires 'pid'")?;
                return Ok(exec::wait_pid(pid, req.u64_opt("timeout_ms")));
            }
            "kill_pid" => {
                let pid = req.u64_opt("pid").ok_or("kill_pid requires 'pid'")?;
                r.insert("pid", Json::Num(pid as f64));
                r.insert("killed", Json::Bool(exec::kill_pid(pid)));
            }
            "mount_share" => {
                return mount::mount_share(
                    &req.str_or("tag", "vmfe"),
                    &req.str_or("target", mount::default_target()),
                    req.bool_or("unmount", false),
                );
            }
            "set_network" => {
                let arr = req
                    .get("nets")
                    .and_then(Json::as_arr)
                    .or_else(|| req.as_arr())
                    .ok_or("set_network requires 'nets' array")?;
                return net::set_network(&arr.iter().map(NetConfig::from_json).collect::<Vec<_>>());
            }
            "docker" => return docker::call(req),
            "read_file" => return read_file(req),
            "write_file" => return write_file(req),
            "shutdown" | "reboot" => {
                let rb = cmd == "reboot" || req.bool_or("reboot", false);
                schedule_shutdown(rb);
                self.shutdown = true;
                r.insert("shutting_down", Json::Bool(true));
                r.insert("reboot", Json::Bool(rb));
            }
            other => return Err(format!("unknown command: {other}")),
        }
        Ok(r)
    }
}

pub fn serve_loop(server: &mut Server, conn: &mut Connection) -> io::Result<()> {
    while let Some(line) = conn.read_line()? {
        if line.trim().is_empty() {
            continue;
        }
        let req = match json::parse(&line) {
            Ok(v) => v,
            Err(e) => {
                let mut resp = Json::obj();
                resp.insert("ok", Json::Bool(false));
                resp.insert("error", Json::Str(format!("invalid json: {e}")));
                conn.write_line(&resp.to_string())?;
                continue;
            }
        };
        let id = req.get("id").cloned().unwrap_or(Json::Null);
        let result = {
            let mut emit = |mut ev: Json| -> io::Result<()> {
                ev.insert("id", id.clone());
                ev.insert("event", Json::Bool(true));
                conn.write_line(&ev.to_string())
            };
            server.dispatch(&req, &mut emit)
        };
        let mut resp = Json::obj();
        resp.insert("id", id);
        match result {
            Ok(v) => {
                resp.insert("ok", Json::Bool(true));
                resp.insert("result", v);
            }
            Err(e) => {
                resp.insert("ok", Json::Bool(false));
                resp.insert("error", Json::Str(e));
            }
        }
        conn.write_line(&resp.to_string())?;
        if server.shutdown {
            break;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn dispatch_and_files() {
        let mut s = Server::new();
        let mut noop = |_: Json| Ok(());
        let pong = s.dispatch(&json::parse(r#"{"cmd":"ping"}"#).unwrap(), &mut noop).unwrap();
        assert_eq!(pong.get("pong").unwrap().as_bool(), Some(true));
        assert_eq!(pong.get("agent").unwrap().as_str(), Some("vmfe-guest/0.1.0"));
        assert!(s.dispatch(&json::parse(r#"{"cmd":"nope"}"#).unwrap(), &mut noop).is_err());
        assert!(s.dispatch(&json::parse(r#"{"cmd":"plugin_load","path":"/x.so"}"#).unwrap(), &mut noop).is_err());

        let p = std::env::temp_dir().join(format!("vmfe-test-{}.txt", std::process::id()));
        let ps = p.to_string_lossy().replace('\\', "\\\\");
        s.dispatch(
            &json::parse(&format!(r#"{{"cmd":"write_file","path":"{ps}","data":"hello"}}"#)).unwrap(),
            &mut noop,
        )
        .unwrap();
        let got = s
            .dispatch(&json::parse(&format!(r#"{{"cmd":"read_file","path":"{ps}"}}"#)).unwrap(), &mut noop)
            .unwrap();
        assert_eq!(got.get("data").unwrap().as_str(), Some("hello"));
        let _ = std::fs::remove_file(p);
    }
}
