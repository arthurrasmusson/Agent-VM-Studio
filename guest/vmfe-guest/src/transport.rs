//! Host <-> guest transport: virtio-serial chardev, stdio, Unix socket, TCP.
use std::io::{self, BufRead, BufReader, Read, Write};
#[cfg(not(windows))]
use std::path::Path;

#[cfg(not(windows))]
pub const DEFAULT_VIRTIO_PORT: &str = "/dev/virtio-ports/org.vmfe.guest";
const MAX_LINE: usize = 64 * 1024 * 1024;

pub struct Connection {
    reader: BufReader<Box<dyn Read + Send>>,
    writer: Box<dyn Write + Send>,
    retry_eof: bool,
    #[cfg(windows)]
    win_port: Option<(win::OverlappedPort, Vec<u8>)>,
}

impl Connection {
    pub fn from_halves<R: Read + Send + 'static, W: Write + Send + 'static>(r: R, w: W) -> Self {
        Self {
            reader: BufReader::new(Box::new(r)),
            writer: Box::new(w),
            retry_eof: false,
            #[cfg(windows)]
            win_port: None,
        }
    }

    pub fn stdio() -> Self {
        Self::from_halves(io::stdin(), io::stdout())
    }

    pub fn serial(path: &str) -> io::Result<Self> {
        #[cfg(windows)]
        if path.to_ascii_uppercase().starts_with("COM") || path.starts_with(r"\\.\") {
            return open_com(path.trim_start_matches(r"\\.\"));
        }
        let r = std::fs::OpenOptions::new().read(true).write(true).open(path)?;
        let w = r.try_clone()?;
        let mut c = Self::from_halves(r, w);
        c.retry_eof = true;
        Ok(c)
    }

    pub fn read_line(&mut self) -> io::Result<Option<String>> {
        #[cfg(windows)]
        if let Some((port, pending)) = &mut self.win_port {
            loop {
                if let Some(pos) = pending.iter().position(|&b| b == b'\n') {
                    let line: Vec<u8> = pending.drain(..=pos).collect();
                    return Ok(Some(
                        String::from_utf8_lossy(&line).trim_end_matches(['\r', '\n']).to_string(),
                    ));
                }
                let mut chunk = [0u8; 4096];
                match port.read_overlapped(&mut chunk) {
                    Ok(0) => std::thread::sleep(std::time::Duration::from_millis(50)),
                    Ok(n) => {
                        pending.extend_from_slice(&chunk[..n]);
                        if pending.len() > MAX_LINE {
                            return Err(io::Error::new(io::ErrorKind::InvalidData, "line too long"));
                        }
                    }
                    Err(e) if e.kind() == io::ErrorKind::Interrupted || win::is_transient_vioser(&e) => {
                        std::thread::sleep(std::time::Duration::from_millis(50));
                    }
                    Err(e) => return Err(e),
                }
            }
        }
        let mut buf = Vec::new();
        loop {
            let n = self.reader.read_until(b'\n', &mut buf)?;
            if n == 0 {
                if self.retry_eof {
                    buf.clear();
                    std::thread::sleep(std::time::Duration::from_millis(50));
                    continue;
                }
                if buf.is_empty() {
                    return Ok(None);
                }
                break;
            }
            if buf.ends_with(b"\n") {
                break;
            }
            if buf.len() > MAX_LINE {
                return Err(io::Error::new(io::ErrorKind::InvalidData, "line too long"));
            }
        }
        while matches!(buf.last(), Some(b'\r' | b'\n')) {
            buf.pop();
        }
        Ok(Some(String::from_utf8_lossy(&buf).into_owned()))
    }

    pub fn write_line(&mut self, line: &str) -> io::Result<()> {
        #[cfg(windows)]
        if let Some((port, _)) = &mut self.win_port {
            let mut data = Vec::with_capacity(line.len() + 1);
            data.extend_from_slice(line.as_bytes());
            data.push(b'\n');
            return port.write_all_overlapped(&data);
        }
        self.writer.write_all(line.as_bytes())?;
        self.writer.write_all(b"\n")?;
        self.writer.flush()
    }
}

#[cfg(not(windows))]
pub fn open_default_serial(timeout_ms: u64) -> io::Result<Connection> {
    let start = std::time::Instant::now();
    loop {
        if Path::new(DEFAULT_VIRTIO_PORT).exists() {
            if let Ok(c) = Connection::serial(DEFAULT_VIRTIO_PORT) {
                return Ok(c);
            }
        }
        if start.elapsed().as_millis() as u64 >= timeout_ms {
            return Err(io::Error::new(
                io::ErrorKind::NotFound,
                format!("{DEFAULT_VIRTIO_PORT} not found"),
            ));
        }
        std::thread::sleep(std::time::Duration::from_millis(100));
    }
}

pub fn serve_tcp(addr: &str, handler: &mut dyn FnMut(&mut Connection) -> bool) -> io::Result<()> {
    for stream in std::net::TcpListener::bind(addr)?.incoming() {
        let stream = stream?;
        let _ = stream.set_nodelay(true);
        let mut conn = Connection::from_halves(stream.try_clone()?, stream);
        if handler(&mut conn) {
            return Ok(());
        }
    }
    Ok(())
}

pub fn serve_unix(path: &str, handler: &mut dyn FnMut(&mut Connection) -> bool) -> io::Result<()> {
    #[cfg(unix)]
    {
        use std::os::unix::net::UnixListener;
        let _ = std::fs::remove_file(path);
        if let Some(p) = Path::new(path).parent() {
            std::fs::create_dir_all(p)?;
        }
        let listener = UnixListener::bind(path)?;
        let _ = std::fs::set_permissions(path, std::os::unix::fs::PermissionsExt::from_mode(0o600));
        for stream in listener.incoming() {
            let stream = stream?;
            let mut conn = Connection::from_halves(stream.try_clone()?, stream);
            if handler(&mut conn) {
                break;
            }
        }
        let _ = std::fs::remove_file(path);
        Ok(())
    }
    #[cfg(not(unix))]
    {
        let _ = (path, handler);
        Err(io::Error::new(io::ErrorKind::Unsupported, "unix sockets unsupported"))
    }
}

#[cfg(windows)]
mod win {
    use super::*;
    use core::ffi::c_void;

    const GENERIC_READ: u32 = 0x8000_0000;
    const GENERIC_WRITE: u32 = 0x4000_0000;
    const OPEN_EXISTING: u32 = 3;
    const FILE_FLAG_NO_BUFFERING: u32 = 0x2000_0000;
    const FILE_FLAG_OVERLAPPED: u32 = 0x4000_0000;
    const ERROR_IO_PENDING: u32 = 997;

    type Handle = *mut c_void;

    #[repr(C)]
    struct Overlapped {
        internal: usize,
        internal_high: usize,
        offset: u32,
        offset_high: u32,
        event: Handle,
    }

    #[repr(C)]
    struct Timeouts {
        ri: u32,
        rtm: u32,
        rtc: u32,
        wtm: u32,
        wtc: u32,
    }

    #[link(name = "kernel32")]
    extern "system" {
        fn CreateFileA(
            name: *const u8,
            access: u32,
            share: u32,
            sec: *mut c_void,
            disp: u32,
            flags: u32,
            tmpl: Handle,
        ) -> Handle;
        fn CreateEventA(sec: *mut c_void, manual_reset: i32, initial_state: i32, name: *const u8) -> Handle;
        fn ResetEvent(h: Handle) -> i32;
        fn ReadFile(h: Handle, buf: *mut u8, len: u32, read: *mut u32, ov: *mut Overlapped) -> i32;
        fn WriteFile(h: Handle, buf: *const u8, len: u32, written: *mut u32, ov: *mut Overlapped) -> i32;
        fn GetOverlappedResult(h: Handle, ov: *mut Overlapped, transferred: *mut u32, wait: i32) -> i32;
        fn GetLastError() -> u32;
        fn SetCommTimeouts(h: Handle, t: *const Timeouts) -> i32;
        fn CloseHandle(h: Handle) -> i32;
    }

    pub struct OverlappedPort {
        handle: Handle,
        read_ev: Handle,
        write_ev: Handle,
    }

    unsafe impl Send for OverlappedPort {}

    impl Drop for OverlappedPort {
        fn drop(&mut self) {
            unsafe {
                if !self.read_ev.is_null() {
                    CloseHandle(self.read_ev);
                }
                if !self.write_ev.is_null() {
                    CloseHandle(self.write_ev);
                }
                if !self.handle.is_null() && self.handle as isize != -1 {
                    CloseHandle(self.handle);
                }
            }
        }
    }

    impl OverlappedPort {
        pub fn read_overlapped(&mut self, buf: &mut [u8]) -> io::Result<usize> {
            unsafe {
                ResetEvent(self.read_ev);
                let mut ov = Overlapped {
                    internal: 0,
                    internal_high: 0,
                    offset: 0,
                    offset_high: 0,
                    event: self.read_ev,
                };
                let mut n: u32 = 0;
                let ok = ReadFile(self.handle, buf.as_mut_ptr(), buf.len() as u32, &mut n, &mut ov);
                if ok != 0 {
                    return Ok(n as usize);
                }
                if GetLastError() == ERROR_IO_PENDING && GetOverlappedResult(self.handle, &mut ov, &mut n, 1) != 0 {
                    return Ok(n as usize);
                }
                Err(io::Error::last_os_error())
            }
        }

        pub fn write_all_overlapped(&mut self, mut data: &[u8]) -> io::Result<()> {
            while !data.is_empty() {
                unsafe {
                    ResetEvent(self.write_ev);
                    let mut ov = Overlapped {
                        internal: 0,
                        internal_high: 0,
                        offset: 0,
                        offset_high: 0,
                        event: self.write_ev,
                    };
                    let mut n: u32 = 0;
                    let ok = WriteFile(self.handle, data.as_ptr(), data.len() as u32, &mut n, &mut ov);
                    if ok == 0
                        && (GetLastError() != ERROR_IO_PENDING
                            || GetOverlappedResult(self.handle, &mut ov, &mut n, 1) == 0)
                    {
                        return Err(io::Error::last_os_error());
                    }
                    if n == 0 {
                        return Err(io::Error::new(io::ErrorKind::WriteZero, "virtio-serial write returned 0"));
                    }
                    data = &data[n as usize..];
                }
            }
            Ok(())
        }
    }

    pub fn is_transient_vioser(e: &io::Error) -> bool {
        // vioserial returns ERROR_NO_SYSTEM_RESOURCES (1450) when no host client
        // is attached to the Unix socket, and 554/995/996/233 on host disconnect.
        matches!(e.raw_os_error(), Some(1450 | 554 | 995 | 996 | 233))
    }

    pub fn open_com(name: &str) -> io::Result<Connection> {
        let n = format!("\\\\.\\{name}\0");
        let flags = FILE_FLAG_NO_BUFFERING | FILE_FLAG_OVERLAPPED;
        let h = unsafe {
            CreateFileA(
                n.as_bytes().as_ptr(),
                GENERIC_READ | GENERIC_WRITE,
                0,
                std::ptr::null_mut(),
                OPEN_EXISTING,
                flags,
                std::ptr::null_mut(),
            )
        };
        if h.is_null() || h as isize == -1 {
            return Err(io::Error::last_os_error());
        }
        if name.to_ascii_uppercase().starts_with("COM") {
            let t = Timeouts {
                ri: 1,
                rtm: 0,
                rtc: 0,
                wtm: 0,
                wtc: 0,
            };
            unsafe {
                let _ = SetCommTimeouts(h, &t);
            }
        }
        let read_ev = unsafe { CreateEventA(std::ptr::null_mut(), 1, 0, std::ptr::null()) };
        let write_ev = unsafe { CreateEventA(std::ptr::null_mut(), 1, 0, std::ptr::null()) };
        if read_ev.is_null() || write_ev.is_null() {
            let err = io::Error::last_os_error();
            unsafe {
                if !read_ev.is_null() {
                    CloseHandle(read_ev);
                }
                if !write_ev.is_null() {
                    CloseHandle(write_ev);
                }
                CloseHandle(h);
            }
            return Err(err);
        }
        let port = OverlappedPort {
            handle: h,
            read_ev,
            write_ev,
        };
        Ok(Connection {
            reader: BufReader::new(Box::new(io::empty())),
            writer: Box::new(io::sink()),
            retry_eof: false,
            win_port: Some((port, Vec::new())),
        })
    }
}

#[cfg(windows)]
pub fn open_com(name: &str) -> io::Result<Connection> {
    win::open_com(name)
}

#[cfg(windows)]
pub fn serve_com(name: &str) -> io::Result<()> {
    let mut conn = win::open_com(name)?;
    let mut server = crate::server::Server::new();
    crate::server::serve_loop(&mut server, &mut conn)
}

#[cfg(windows)]
pub fn serve_default_windows() -> io::Result<()> {
    use std::time::Duration;
    let mut logged_err = false;
    loop {
        for name in ["Global\\org.vmfe.guest", "org.vmfe.guest"] {
            match win::open_com(name) {
                Ok(mut conn) => {
                    eprintln!("[vmfe-guest] opened \\\\.\\{name}");
                    logged_err = false;
                    let mut server = crate::server::Server::new();
                    if let Err(e) = crate::server::serve_loop(&mut server, &mut conn) {
                        eprintln!("[vmfe-guest] transport loop ended on {name}: {e}; reopening");
                    }
                    if server.shutdown {
                        return Ok(());
                    }
                }
                Err(e) => {
                    if !logged_err {
                        eprintln!("[vmfe-guest] waiting for \\\\.\\{name}: {e}");
                    }
                }
            }
        }
        logged_err = true;
        std::thread::sleep(Duration::from_millis(500));
    }
}

#[cfg(not(windows))]
pub fn serve_com(_name: &str) -> io::Result<()> {
    Err(io::Error::new(io::ErrorKind::Unsupported, "COM ports are Windows-only"))
}
