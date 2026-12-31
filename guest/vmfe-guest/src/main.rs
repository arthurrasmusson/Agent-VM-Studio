//! vmfe-guest: cross-platform guest agent for vmfe over virtio-serial, Unix sockets, TCP, or stdio.
mod docker;
mod exec;
mod json;
mod mount;
mod net;
mod server;
mod transport;

use std::io;

fn usage() -> ! {
    eprintln!(
        "vmfe-guest {}\n\n\
         USAGE:\n  \
         vmfe-guest [--transport auto|stdio|virtio|unix:<path>|tcp:<addr>|serial:<path>|com:<name>] [--timeout <secs>]\n\n  \
         --transport <spec>  Transport to serve (default: auto -> virtio-serial / COM)\n  \
         --port <path|COM>   Shorthand for serial:<path> or com:<name>\n  \
         --timeout <secs>    Wait for virtio-serial port on Linux (default 30)\n  \
         --version | -V      Print version\n  \
         --help | -h         Show this help",
        server::AGENT_VERSION
    );
    std::process::exit(2);
}

fn parse_args() -> (String, u64) {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let (mut spec, mut timeout) = (String::from("auto"), 30u64);
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--transport" => {
                i += 1;
                spec = args.get(i).cloned().unwrap_or_default();
                if spec.is_empty() {
                    usage();
                }
            }
            "--port" => {
                i += 1;
                let v = args.get(i).cloned().unwrap_or_default();
                if v.is_empty() {
                    usage();
                }
                spec = if v.to_ascii_uppercase().starts_with("COM") {
                    format!("com:{v}")
                } else {
                    format!("serial:{v}")
                };
            }
            "--timeout" => {
                i += 1;
                timeout = args.get(i).and_then(|s| s.parse().ok()).unwrap_or(30);
            }
            "--version" | "-V" => {
                println!("vmfe-guest {}", server::AGENT_VERSION);
                std::process::exit(0);
            }
            "-h" | "--help" => usage(),
            other => {
                eprintln!("unknown argument: {other}");
                usage();
            }
        }
        i += 1;
    }
    (spec, timeout)
}

fn main() {
    let (spec, timeout) = parse_args();
    #[cfg(windows)]
    let _ = timeout;

    let result: io::Result<()> = if spec == "stdio" {
        let mut s = server::Server::new();
        server::serve_loop(&mut s, &mut transport::Connection::stdio())
    } else if spec == "auto" || spec == "virtio" {
        #[cfg(windows)]
        {
            transport::serve_default_windows()
        }
        #[cfg(not(windows))]
        {
            match transport::open_default_serial(timeout * 1000) {
                Ok(mut conn) => {
                    let mut s = server::Server::new();
                    server::serve_loop(&mut s, &mut conn)
                }
                Err(e) => {
                    eprintln!("vmfe-guest: {e}");
                    std::process::exit(1);
                }
            }
        }
    } else if let Some(path) = spec.strip_prefix("unix:") {
        transport::serve_unix(path, &mut |conn| {
            let mut s = server::Server::new();
            let _ = server::serve_loop(&mut s, conn);
            s.shutdown
        })
    } else if let Some(addr) = spec.strip_prefix("tcp:") {
        transport::serve_tcp(addr, &mut |conn| {
            let mut s = server::Server::new();
            let _ = server::serve_loop(&mut s, conn);
            s.shutdown
        })
    } else if let Some(path) = spec.strip_prefix("serial:") {
        match transport::Connection::serial(path) {
            Ok(mut conn) => {
                let mut s = server::Server::new();
                server::serve_loop(&mut s, &mut conn)
            }
            Err(e) => {
                eprintln!("vmfe-guest: serial {path}: {e}");
                std::process::exit(1);
            }
        }
    } else if let Some(name) = spec.strip_prefix("com:") {
        transport::serve_com(name)
    } else {
        eprintln!("unknown transport: {spec}");
        usage();
    };

    if let Err(e) = result {
        eprintln!("vmfe-guest: transport error: {e}");
        std::process::exit(1);
    }
}
