//! Thin helpers wrapping the guest `docker` CLI for image and container transfer.
use crate::exec::{self, ExecSpec};
use crate::json::Json;

fn docker(args: &[&str], timeout_ms: Option<u64>) -> Result<Json, String> {
    let mut argv = vec!["docker".to_string()];
    argv.extend(args.iter().map(|s| (*s).to_string()));
    let res = exec::run_exec(&ExecSpec { argv, timeout_ms, ..Default::default() }, &mut |_| Ok(()))?;
    if res.get("exit_code").and_then(Json::as_i64).unwrap_or(-1) == 0 {
        Ok(res)
    } else {
        Err(format!(
            "docker {} failed: {}",
            args.join(" "),
            res.str_or("stderr", "unknown error").trim()
        ))
    }
}

pub fn call(req: &Json) -> Result<Json, String> {
    let a = req.str_or("action", "");
    let to = req.u64_opt("timeout_ms");
    let need = |k: &str| -> Result<String, String> {
        let v = req.str_or(k, "");
        if v.is_empty() {
            Err(format!("docker {a} requires '{k}'"))
        } else {
            Ok(v)
        }
    };
    match a.as_str() {
        "version" => docker(&["version", "--format", "{{.Server.Version}}"], to),
        "images" => docker(&["images", "--format", "{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}"], to),
        "ps" => docker(&["ps", "-a", "--format", "{{.ID}} {{.Names}} {{.Image}} {{.Status}}"], to),
        "load" => docker(&["load", "-i", &need("path")?], to),
        "save" => docker(&["save", "-o", &need("path")?, &need("image")?], to),
        "tag" => docker(&["tag", &need("source")?, &need("target")?], to),
        "pull" => docker(&["pull", &need("image")?], to),
        "inspect" => docker(&["inspect", &need("name")?], to),
        "start" => docker(&["start", &need("name")?], to),
        "stop" => docker(&["stop", &need("name")?], to),
        "rm" => docker(&["rm", "-f", &need("name")?], to),
        "volume_inspect" => docker(&["volume", "inspect", &need("name")?], to),
        "volume_create" => docker(&["volume", "create", &need("name")?], to),
        other => Err(format!("unsupported docker action: {other}")),
    }
}
