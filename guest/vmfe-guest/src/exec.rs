//! Arbitrary program execution with optional streaming, timeouts, detached exit tracking, and GUI session support.
use crate::json::{self, Json};
use std::collections::HashMap;
use std::io::{Read, Write};
use std::process::{Command, Stdio};
use std::sync::mpsc::{self, RecvTimeoutError};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

const MAX_CAPTURE: usize = 64 * 1024 * 1024;
const MAX_TRACKED_EXITS: usize = 1024;

static DETACHED_EXITS: OnceLock<Mutex<HashMap<u64, i32>>> = OnceLock::new();

fn exit_registry() -> &'static Mutex<HashMap<u64, i32>> {
    DETACHED_EXITS.get_or_init(|| Mutex::new(HashMap::new()))
}

fn record_detached_exit(pid: u64, code: i32) {
    if let Ok(mut map) = exit_registry().lock() {
        if map.len() >= MAX_TRACKED_EXITS {
            map.clear();
        }
        map.insert(pid, code);
    }
}

fn take_detached_exit(pid: u64) -> Option<i32> {
    exit_registry().lock().ok()?.remove(&pid)
}

#[derive(Debug, Default)]
pub struct ExecSpec {
    pub argv: Vec<String>,
    pub command: Option<String>,
    pub cwd: Option<String>,
    pub env: Vec<(String, String)>,
    pub timeout_ms: Option<u64>,
    pub stdin: Option<String>,
    pub gui: bool,
    pub detach: bool,
    pub stream: bool,
}

impl ExecSpec {
    pub fn from_json(req: &Json) -> Self {
        Self {
            argv: req
                .get("argv")
                .and_then(Json::as_arr)
                .map(|a| a.iter().filter_map(|v| v.as_str().map(str::to_string)).collect())
                .unwrap_or_default(),
            command: req.get("command").and_then(Json::as_str).map(str::to_string),
            cwd: req.get("cwd").and_then(Json::as_str).map(str::to_string),
            env: req
                .get("env")
                .and_then(Json::as_obj)
                .map(|m| {
                    m.iter()
                        .filter_map(|(k, v)| v.as_str().map(|s| (k.clone(), s.to_string())))
                        .collect()
                })
                .unwrap_or_default(),
            timeout_ms: req.u64_opt("timeout_ms"),
            stdin: req.get("stdin").and_then(Json::as_str).map(str::to_string),
            gui: req.bool_or("gui", false),
            detach: req.bool_or("detach", false),
            stream: req.bool_or("stream", false),
        }
    }
}

#[cfg(unix)]
fn new_session(cmd: &mut Command) {
    use std::os::unix::process::CommandExt;
    unsafe {
        cmd.pre_exec(|| {
            extern "C" {
                fn setsid() -> i32;
            }
            setsid();
            Ok(())
        });
    }
}

pub fn apply_gui_env(cmd: &mut Command, explicit: &[(String, String)]) {
    let has = |k: &str| explicit.iter().any(|(x, _)| x == k) || std::env::var_os(k).is_some();
    #[cfg(unix)]
    {
        if !has("DISPLAY") && std::path::Path::new("/tmp/.X11-unix/X0").exists() {
            cmd.env("DISPLAY", ":0");
        }
        if !has("XAUTHORITY") {
            let mut cands: Vec<String> = Vec::new();
            if let Ok(es) = std::fs::read_dir("/run/user") {
                for e in es.flatten() {
                    cands.push(e.path().join("gdm/Xauthority").to_string_lossy().into_owned());
                    cands.push(e.path().join("Xauthority").to_string_lossy().into_owned());
                }
            }
            if let Some(h) = std::env::var_os("HOME") {
                cands.push(std::path::Path::new(&h).join(".Xauthority").to_string_lossy().into_owned());
            }
            if let Some(c) = cands.into_iter().find(|c| std::path::Path::new(c).exists()) {
                cmd.env("XAUTHORITY", c);
            }
        }
        if !has("XDG_RUNTIME_DIR") {
            if let Ok(es) = std::fs::read_dir("/run/user") {
                if let Some(uid) = es
                    .flatten()
                    .filter_map(|e| e.file_name().to_string_lossy().parse::<u32>().ok())
                    .max()
                {
                    let d = format!("/run/user/{uid}");
                    cmd.env("XDG_RUNTIME_DIR", &d);
                    if std::path::Path::new(&format!("{d}/wayland-0")).exists() {
                        cmd.env("WAYLAND_DISPLAY", "wayland-0");
                    }
                    if std::path::Path::new(&format!("{d}/bus")).exists() {
                        cmd.env("DBUS_SESSION_BUS_ADDRESS", format!("unix:path={d}/bus"));
                    }
                }
            }
        }
    }
    #[cfg(not(unix))]
    {
        let _ = (cmd, has);
    }
}

fn build_command(s: &ExecSpec) -> Result<Command, String> {
    let mut cmd = if !s.argv.is_empty() {
        let mut c = Command::new(&s.argv[0]);
        c.args(&s.argv[1..]);
        c
    } else if let Some(line) = &s.command {
        #[cfg(windows)]
        {
            let mut c = Command::new("cmd.exe");
            c.args(["/C", line]);
            c
        }
        #[cfg(not(windows))]
        {
            let mut c = Command::new("/bin/sh");
            c.args(["-c", line]);
            c
        }
    } else {
        return Err("exec requires 'argv' or 'command'".into());
    };
    if let Some(cwd) = &s.cwd {
        cmd.current_dir(cwd);
    }
    for (k, v) in &s.env {
        cmd.env(k, v);
    }
    if s.gui {
        apply_gui_env(&mut cmd, &s.env);
    }
    #[cfg(unix)]
    if s.gui || s.detach {
        new_session(&mut cmd);
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x0800_0000;
        const DETACHED_PROCESS: u32 = 0x0000_0008;
        const CREATE_NEW_PROCESS_GROUP: u32 = 0x0000_0200;
        let mut flags = 0u32;
        if !s.gui {
            flags |= CREATE_NO_WINDOW;
        }
        if s.detach {
            flags |= DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP;
        }
        if flags != 0 {
            cmd.creation_flags(flags);
        }
    }
    Ok(cmd)
}

fn capped(buf: &mut Vec<u8>, data: &[u8]) {
    if buf.len() < MAX_CAPTURE {
        let n = data.len().min(MAX_CAPTURE - buf.len());
        buf.extend_from_slice(&data[..n]);
    }
}

pub fn run_exec(spec: &ExecSpec, emit: &mut dyn FnMut(Json) -> std::io::Result<()>) -> Result<Json, String> {
    let mut cmd = build_command(spec)?;
    if spec.detach {
        cmd.stdout(Stdio::null()).stderr(Stdio::null()).stdin(Stdio::null());
    } else {
        cmd.stdout(Stdio::piped()).stderr(Stdio::piped()).stdin(
            if spec.stdin.is_some() { Stdio::piped() } else { Stdio::null() },
        );
    }
    let mut child = cmd.spawn().map_err(|e| format!("spawn failed: {e}"))?;
    let pid = u64::from(child.id());
    if spec.detach {
        let mut r = Json::obj();
        r.insert("pid", Json::Num(pid as f64));
        r.insert("detached", Json::Bool(true));
        std::thread::spawn(move || {
            let code = child.wait().ok().and_then(|s| s.code()).unwrap_or(-1);
            record_detached_exit(pid, code);
        });
        return Ok(r);
    }
    if let Some(input) = &spec.stdin {
        if let Some(mut stdin) = child.stdin.take() {
            let data = input.as_bytes().to_vec();
            std::thread::spawn(move || {
                let _ = stdin.write_all(&data);
            });
        }
    }
    let (tx, rx) = mpsc::channel::<(u8, Vec<u8>)>();
    for (tag, pipe) in [
        (1u8, child.stdout.take().map(|p| Box::new(p) as Box<dyn Read + Send>)),
        (2u8, child.stderr.take().map(|p| Box::new(p) as Box<dyn Read + Send>)),
    ] {
        if let Some(mut r) = pipe {
            let tx = tx.clone();
            std::thread::spawn(move || {
                let mut buf = [0u8; 8192];
                loop {
                    match r.read(&mut buf) {
                        Ok(0) | Err(_) => break,
                        Ok(n) => {
                            if tx.send((tag, buf[..n].to_vec())).is_err() {
                                break;
                            }
                        }
                    }
                }
                let _ = tx.send((tag, Vec::new()));
            });
        }
    }
    drop(tx);
    let (mut ob, mut eb, mut open, mut timed_out, mut killed, mut status, mut exit_at) =
        (Vec::new(), Vec::new(), 2usize, false, false, None, None);
    let start = Instant::now();
    loop {
        match rx.recv_timeout(Duration::from_millis(20)) {
            Ok((tag, data)) => {
                if data.is_empty() {
                    open = open.saturating_sub(1);
                } else if spec.stream {
                    let (val, b64) = json::text_or_b64(&data);
                    let mut ev = Json::obj();
                    ev.insert("stream", Json::Str(if tag == 1 { "stdout" } else { "stderr" }.into()));
                    ev.insert("data", val);
                    if b64 {
                        ev.insert("b64", Json::Bool(true));
                    }
                    emit(ev).map_err(|e| format!("emit failed: {e}"))?;
                } else if tag == 1 {
                    capped(&mut ob, &data);
                } else {
                    capped(&mut eb, &data);
                }
            }
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => open = 0,
        }
        if status.is_none() {
            match child.try_wait() {
                Ok(Some(st)) => {
                    status = Some(st);
                    exit_at = Some(Instant::now());
                }
                Ok(None) => {}
                Err(e) => return Err(format!("wait failed: {e}")),
            }
        }
        if status.is_none() && spec.timeout_ms.is_some_and(|t| start.elapsed().as_millis() as u64 >= t) {
            timed_out = true;
            killed = true;
            let _ = child.kill();
        }
        if (status.is_some() && open == 0) || exit_at.is_some_and(|s| s.elapsed() > Duration::from_secs(3)) {
            break;
        }
        if killed && status.is_some() && start.elapsed().as_millis() as u64 > spec.timeout_ms.unwrap_or(0) + 5000 {
            break;
        }
    }
    let st = match status {
        Some(s) => s,
        None => child.wait().map_err(|e| format!("wait failed: {e}"))?,
    };
    let (oval, ob64) = json::text_or_b64(&ob);
    let (eval, eb64) = json::text_or_b64(&eb);
    let mut r = Json::obj();
    r.insert("exit_code", Json::Num(st.code().unwrap_or(-1) as f64));
    r.insert("stdout", oval);
    r.insert("stderr", eval);
    if ob64 {
        r.insert("stdout_b64", Json::Bool(true));
    }
    if eb64 {
        r.insert("stderr_b64", Json::Bool(true));
    }
    r.insert("pid", Json::Num(pid as f64));
    if timed_out {
        r.insert("timed_out", Json::Bool(true));
    }
    Ok(r)
}

pub fn wait_pid(pid: u64, timeout_ms: Option<u64>) -> Json {
    let start = Instant::now();
    loop {
        if let Some(code) = take_detached_exit(pid) {
            let mut r = Json::obj();
            r.insert("pid", Json::Num(pid as f64));
            r.insert("exited", Json::Bool(true));
            r.insert("exit_code", Json::Num(f64::from(code)));
            return r;
        }
        let alive = pid_alive(pid);
        if !alive || timeout_ms.is_some_and(|t| start.elapsed().as_millis() as u64 >= t) {
            let mut r = Json::obj();
            r.insert("pid", Json::Num(pid as f64));
            r.insert("exited", Json::Bool(!alive));
            if !alive {
                let code = take_detached_exit(pid).unwrap_or(0);
                r.insert("exit_code", Json::Num(f64::from(code)));
            }
            return r;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

pub fn kill_pid(pid: u64) -> bool {
    #[cfg(unix)]
    {
        extern "C" {
            fn kill(pid: i32, sig: i32) -> i32;
        }
        let p = pid as i32;
        if p <= 0 {
            return false;
        }
        // Signal the entire process group created by setsid() first, falling back to single PID.
        unsafe { kill(-p, 15) == 0 || kill(p, 15) == 0 }
    }
    #[cfg(windows)]
    {
        win::terminate(pid)
    }
    #[cfg(not(any(unix, windows)))]
    {
        let _ = pid;
        false
    }
}

pub fn pid_alive(pid: u64) -> bool {
    #[cfg(unix)]
    {
        let stat_path = format!("/proc/{pid}/stat");
        match std::fs::read_to_string(stat_path) {
            Ok(s) => {
                // Fields after last ')' start with process state letter; 'Z' is zombie.
                !s.rsplit_once(')')
                    .and_then(|(_, rest)| rest.split_whitespace().next())
                    .is_some_and(|st| st == "Z" || st == "X")
            }
            Err(_) => false,
        }
    }
    #[cfg(windows)]
    {
        win::alive(pid)
    }
    #[cfg(not(any(unix, windows)))]
    {
        let _ = pid;
        false
    }
}

#[cfg(windows)]
mod win {
    type Handle = *mut core::ffi::c_void;
    const SYNCHRONIZE: u32 = 0x0010_0000;
    const PROCESS_TERMINATE: u32 = 0x0000_0001;
    const WAIT_TIMEOUT: u32 = 0x0000_0102;

    #[link(name = "kernel32")]
    extern "system" {
        fn OpenProcess(access: u32, inherit: i32, pid: u32) -> Handle;
        fn WaitForSingleObject(handle: Handle, ms: u32) -> u32;
        fn TerminateProcess(handle: Handle, code: u32) -> i32;
        fn CloseHandle(handle: Handle) -> i32;
    }

    pub fn alive(pid: u64) -> bool {
        unsafe {
            let h = OpenProcess(SYNCHRONIZE, 0, pid as u32);
            if h.is_null() {
                return false;
            }
            let r = WaitForSingleObject(h, 0);
            CloseHandle(h);
            r == WAIT_TIMEOUT
        }
    }

    pub fn terminate(pid: u64) -> bool {
        unsafe {
            let h = OpenProcess(PROCESS_TERMINATE, 0, pid as u32);
            if h.is_null() {
                return false;
            }
            let ok = TerminateProcess(h, 1) != 0;
            CloseHandle(h);
            ok
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn noop(_: Json) -> std::io::Result<()> {
        Ok(())
    }

    #[test]
    fn captures_streams_timeout_and_detached_exit_code() {
        let r = run_exec(
            &ExecSpec {
                command: Some("printf out; printf err >&2; exit 3".into()),
                ..Default::default()
            },
            &mut noop,
        )
        .unwrap();
        assert_eq!(r.get("exit_code").unwrap().as_i64(), Some(3));
        assert_eq!(r.get("stdout").unwrap().as_str(), Some("out"));
        assert_eq!(r.get("stderr").unwrap().as_str(), Some("err"));

        let mut chunks = Vec::new();
        let s = ExecSpec {
            command: Some("echo one; echo two >&2".into()),
            stream: true,
            ..Default::default()
        };
        let r = run_exec(&s, &mut |ev| {
            chunks.push(ev.str_or("data", ""));
            Ok(())
        })
        .unwrap();
        assert_eq!(r.get("exit_code").unwrap().as_i64(), Some(0));
        assert!(chunks.join("").contains("one"));

        let t = ExecSpec {
            command: Some("sleep 5".into()),
            timeout_ms: Some(100),
            ..Default::default()
        };
        assert_eq!(run_exec(&t, &mut noop).unwrap().get("timed_out").unwrap().as_bool(), Some(true));

        let d = ExecSpec {
            command: Some("sleep 0.1; exit 7".into()),
            detach: true,
            ..Default::default()
        };
        let pid = run_exec(&d, &mut noop).unwrap().get("pid").unwrap().as_u64().unwrap();
        let waited = wait_pid(pid, Some(2000));
        assert_eq!(waited.get("exited").unwrap().as_bool(), Some(true));
        assert_eq!(waited.get("exit_code").unwrap().as_i64(), Some(7));
    }
}
