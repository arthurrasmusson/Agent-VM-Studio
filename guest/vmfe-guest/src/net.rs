//! Static / DHCP NIC configuration by MAC (Linux iproute2/netplan + Windows netsh).
use crate::exec::{self, ExecSpec};
use crate::json::Json;

#[derive(Debug, Clone)]
pub struct NetConfig {
    pub mac: String,
    pub ip: Option<String>,
    pub gateway: Option<String>,
    pub dhcp: bool,
}

impl NetConfig {
    pub fn from_json(v: &Json) -> Self {
        Self {
            mac: v.str_or("mac", "").to_ascii_lowercase(),
            ip: v.get("ip").and_then(Json::as_str).map(str::to_string),
            gateway: v.get("gateway").and_then(Json::as_str).map(str::to_string),
            dhcp: v.bool_or("dhcp", v.get("ip").is_none()),
        }
    }
}

pub fn is_valid_mac(mac: &str) -> bool {
    let parts: Vec<&str> = mac.split(':').collect();
    parts.len() == 6 && parts.iter().all(|p| p.len() == 2 && p.bytes().all(|b| b.is_ascii_hexdigit()))
}

#[cfg(any(windows, test))]
pub fn cidr_to_netmask(cidr: u32) -> String {
    let m: u32 = if cidr == 0 { 0 } else { u32::MAX << (32 - cidr.min(32)) };
    format!("{}.{}.{}.{}", (m >> 24) & 255, (m >> 16) & 255, (m >> 8) & 255, m & 255)
}

pub fn split_ip_prefix(addr: &str) -> (String, u32) {
    match addr.split_once('/') {
        Some((ip, p)) => (ip.to_string(), p.parse().unwrap_or(24)),
        None => (addr.to_string(), 24),
    }
}

fn run(args: &[&str]) -> Result<String, String> {
    let spec = ExecSpec {
        argv: args.iter().map(|s| (*s).to_string()).collect(),
        ..Default::default()
    };
    let r = exec::run_exec(&spec, &mut |_| Ok(()))?;
    let code = r.get("exit_code").and_then(Json::as_i64).unwrap_or(-1);
    if code == 0 {
        Ok(r.str_or("stdout", ""))
    } else {
        Err(format!("{}: exit {code}: {}", args.join(" "), r.str_or("stderr", "").trim()))
    }
}

#[cfg(unix)]
pub fn find_nic_by_mac(mac: &str, dir: &str) -> Result<String, String> {
    if !is_valid_mac(mac) {
        return Err(format!("invalid MAC address: {mac}"));
    }
    for e in std::fs::read_dir(dir).map_err(|e| e.to_string())?.flatten() {
        if std::fs::read_to_string(e.path().join("address"))
            .is_ok_and(|a| a.trim().eq_ignore_ascii_case(mac))
        {
            return Ok(e.file_name().to_string_lossy().into_owned());
        }
    }
    Err(format!("network interface not found for MAC {mac}"))
}

pub fn set_network(nets: &[NetConfig]) -> Result<Json, String> {
    let mut configured = Vec::new();
    for net in nets {
        if !net.mac.is_empty() && !is_valid_mac(&net.mac) {
            return Err(format!("invalid MAC address: {}", net.mac));
        }
        #[cfg(unix)]
        {
            let nic = find_nic_by_mac(&net.mac, "/sys/class/net")?;
            run(&["ip", "link", "set", &nic, "up"])?;
            if net.dhcp || net.ip.is_none() {
                let _ = run(&["ip", "addr", "flush", "dev", &nic]);
                if run(&["dhclient", "-1", &nic]).is_err() {
                    let _ = run(&["nmcli", "device", "connect", &nic]);
                }
            } else {
                let (addr, cidr) = split_ip_prefix(net.ip.as_deref().unwrap_or(""));
                let cidr_s = format!("{addr}/{cidr}");
                run(&["ip", "addr", "replace", &cidr_s, "dev", &nic])?;
                if let Some(gw) = &net.gateway {
                    let _ = run(&["ip", "route", "replace", "default", "via", &split_ip_prefix(gw).0, "dev", &nic]);
                }
                if std::path::Path::new("/etc/netplan").is_dir() {
                    let mut y = format!(
                        "network:\n  version: 2\n  ethernets:\n    {nic}:\n      match:\n        macaddress: \"{}\"\n      dhcp4: false\n      addresses: [{cidr_s}]\n",
                        net.mac
                    );
                    if let Some(gw) = &net.gateway {
                        y += &format!("      routes:\n        - to: default\n          via: {}\n", split_ip_prefix(gw).0);
                    }
                    if std::fs::write(format!("/etc/netplan/99-vmfe-{nic}.yaml"), y).is_ok() {
                        let _ = run(&["netplan", "apply"]);
                    }
                }
            }
            configured.push(nic);
        }
        #[cfg(windows)]
        {
            let nic = if net.mac.is_empty() {
                "Ethernet".to_string()
            } else {
                let sc = format!(
                    "(Get-NetAdapter | Where-Object {{ $_.MacAddress -eq '{}' }} | Select-Object -First 1).Name",
                    net.mac.replace(':', "-").to_ascii_uppercase()
                );
                let n = run(&["powershell", "-NoProfile", "-Command", &sc])?.trim().to_string();
                if n.is_empty() {
                    return Err(format!("network interface not found for MAC {}", net.mac));
                }
                n
            };
            if net.dhcp || net.ip.is_none() {
                run(&["netsh", "interface", "ip", "set", "address", &format!("name={nic}"), "source=dhcp"])?;
            } else {
                let (addr, cidr) = split_ip_prefix(net.ip.as_deref().unwrap_or(""));
                let gw = net
                    .gateway
                    .as_deref()
                    .map(|g| split_ip_prefix(g).0)
                    .unwrap_or_else(|| "0.0.0.0".into());
                run(&[
                    "netsh",
                    "interface",
                    "ip",
                    "set",
                    "address",
                    &format!("name={nic}"),
                    "static",
                    &addr,
                    &cidr_to_netmask(cidr),
                    &gw,
                ])?;
            }
            configured.push(nic);
        }
    }
    let mut out = Json::obj();
    out.insert("configured", Json::Arr(configured.into_iter().map(Json::Str).collect()));
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn helpers_and_mac_validation() {
        assert_eq!(cidr_to_netmask(24), "255.255.255.0");
        assert_eq!(split_ip_prefix("10.0.0.5/16"), ("10.0.0.5".into(), 16));
        assert!(is_valid_mac("52:54:00:ab:cd:ef"));
        assert!(!is_valid_mac("52:54:00:ab:cd;rm -rf /"));
        assert!(!is_valid_mac("not-a-mac"));
        #[cfg(unix)]
        {
            let mac = std::fs::read_to_string("/sys/class/net/lo/address").unwrap();
            assert_eq!(find_nic_by_mac(mac.trim(), "/sys/class/net").unwrap(), "lo");
            assert!(find_nic_by_mac("02:ff:ff:ff:ff:ff", "/sys/class/net").is_err());
        }
    }
}
