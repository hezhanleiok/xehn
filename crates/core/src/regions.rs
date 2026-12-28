//! Psiphon egress region table.
//!
//! The built-in list was pulled from Psiphon's live server list on 2026-12-17
//! (`server_list_compressed` -> zlib -> hex JSON -> distinct `region` values)
//! and is shipped as the client's default list so the region picker works
//! before the first Psiphon session updates it. Once a Psiphon session connects
//! successfully the client re-fetches the official list and replaces the
//! cached table (`psiphon-regions.json`), mirroring the Go client's
//! `refreshPsiphonRegionsFromDataStore` / `savePsiphonRegions` flow.
//!
//! Order is grouped by common picks first, then alphabetical.

use std::io::Read;
use std::path::PathBuf;
use std::time::Duration;

/// (ISO alpha-2, Chinese name, English name)
pub const PSIPHON_REGIONS: &[(&str, &str, &str)] = &[
    ("US", "美国", "United States"),
    ("GB", "英国", "United Kingdom"),
    ("JP", "日本", "Japan"),
    ("SG", "新加坡", "Singapore"),
    ("DE", "德国", "Germany"),
    ("FR", "法国", "France"),
    ("NL", "荷兰", "Netherlands"),
    ("CA", "加拿大", "Canada"),
    ("AU", "澳大利亚", "Australia"),
    ("IN", "印度", "India"),
    ("AT", "奥地利", "Austria"),
    ("BE", "比利时", "Belgium"),
    ("BR", "巴西", "Brazil"),
    ("CH", "瑞士", "Switzerland"),
    ("CZ", "捷克", "Czechia"),
    ("DK", "丹麦", "Denmark"),
    ("ES", "西班牙", "Spain"),
    ("ID", "印尼", "Indonesia"),
    ("IE", "爱尔兰", "Ireland"),
    ("IT", "意大利", "Italy"),
    ("LT", "立陶宛", "Lithuania"),
    ("NO", "挪威", "Norway"),
    ("PL", "波兰", "Poland"),
    ("RO", "罗马尼亚", "Romania"),
    ("RS", "塞尔维亚", "Serbia"),
    ("SE", "瑞典", "Sweden"),
];

/// Official Psiphon server-list endpoints (the first is the S3 mirror the
/// official client ships; the second is the obfuscated host fallback).
const SERVER_LIST_URLS: &[&str] = &[
    "https://www.raceegguxdas.com/web/mjr4-p23r-puwl/server_list_compressed",
    "https://s3.amazonaws.com/psiphon/web/mjr4-p23r-puwl/server_list_compressed",
];

/// Look up a region code in the built-in table.
pub fn psiphon_region(cc: &str) -> Option<(&'static str, &'static str, &'static str)> {
    let cc = cc.trim().to_ascii_uppercase();
    PSIPHON_REGIONS.iter().copied().find(|r| r.0 == cc)
}

#[derive(Clone, Debug, Default, serde::Serialize, serde::Deserialize)]
struct RegionsFile {
    #[serde(default)]
    at: String,
    #[serde(default)]
    regions: Vec<String>,
}

pub fn cache_path() -> PathBuf {
    crate::data_dir().join("psiphon-regions.json")
}

fn normalize_codes<I: IntoIterator<Item = String>>(codes: I) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for raw in codes {
        let cc = raw.trim().to_ascii_uppercase();
        if cc.len() == 2
            && cc.chars().all(|c| c.is_ascii_alphabetic())
            && !out.iter().any(|x| x == &cc)
        {
            out.push(cc);
        }
    }
    out
}

/// Cached region codes (empty when no session has refreshed the list yet).
pub fn cached_codes() -> Vec<String> {
    let raw = match std::fs::read(cache_path()) {
        Ok(r) => r,
        Err(_) => return Vec::new(),
    };
    serde_json::from_slice::<RegionsFile>(&raw)
        .map(|f| normalize_codes(f.regions))
        .unwrap_or_default()
}

/// Current region table: the cached list when present, otherwise the built-in
/// table. Unknown codes still get a row (code shown as the name) so a newly
/// added Psiphon region is never silently dropped.
pub fn list() -> Vec<(String, String, String)> {
    let codes = cached_codes();
    if codes.is_empty() {
        return PSIPHON_REGIONS
            .iter()
            .map(|(cc, zh, en)| ((*cc).to_string(), (*zh).to_string(), (*en).to_string()))
            .collect();
    }
    let mut known: Vec<(String, String, String)> = Vec::new();
    let mut unknown: Vec<(String, String, String)> = Vec::new();
    for cc in &codes {
        match psiphon_region(cc) {
            Some((_, zh, en)) => known.push((cc.clone(), zh.to_string(), en.to_string())),
            None => unknown.push((cc.clone(), cc.clone(), cc.clone())),
        }
    }
    // Keep the familiar built-in ordering for known regions, then append any
    // new codes alphabetically.
    known.sort_by_key(|(cc, _, _)| {
        PSIPHON_REGIONS
            .iter()
            .position(|r| r.0 == cc)
            .unwrap_or(usize::MAX)
    });
    unknown.sort_by(|a, b| a.0.cmp(&b.0));
    known.extend(unknown);
    known
}

/// Persist a refreshed list atomically; unchanged lists keep the old file so
/// the recorded timestamp stays "when the set last changed".
pub fn save_codes(codes: &[String]) -> Result<(), String> {
    let codes = normalize_codes(codes.iter().cloned());
    if codes.is_empty() {
        return Err("empty Psiphon region list".into());
    }
    if cached_codes() == codes {
        return Ok(());
    }
    let path = cache_path();
    if let Some(dir) = path.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0);
    let file = RegionsFile {
        at: format!("unix:{now}"),
        regions: codes,
    };
    let json = serde_json::to_vec_pretty(&file).map_err(|e| format!("encode regions: {e}"))?;
    let tmp = path.with_extension("json.tmp");
    std::fs::write(&tmp, json).map_err(|e| format!("write {}: {e}", tmp.display()))?;
    std::fs::rename(&tmp, &path).map_err(|e| format!("rename {}: {e}", path.display()))
}

fn extract_regions(raw: &str) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    let mut rest = raw;
    while let Some(i) = rest.find("\"region\"") {
        rest = &rest[i + 8..];
        let bytes = rest.as_bytes();
        let mut j = 0;
        while j < bytes.len() && bytes[j].is_ascii_whitespace() {
            j += 1;
        }
        if j < bytes.len() && bytes[j] == b':' {
            j += 1;
        }
        while j < bytes.len() && bytes[j].is_ascii_whitespace() {
            j += 1;
        }
        if j < bytes.len() && bytes[j] == b'"' {
            j += 1;
            let start = j;
            while j < bytes.len() && bytes[j] != b'"' {
                j += 1;
            }
            let s = &rest[start..j];
            if s.len() == 2 && s.chars().all(|c| c.is_ascii_alphabetic()) {
                let cc = s.to_ascii_uppercase();
                if !out.iter().any(|x| x == &cc) {
                    out.push(cc);
                }
            }
            rest = &rest[j..];
        }
    }
    out.sort();
    out
}

fn hex_decode(s: &str) -> Result<Vec<u8>, String> {
    // The server list's hex payload is line-wrapped with newlines.
    let bytes: Vec<u8> = s.bytes().filter(|b| !b.is_ascii_whitespace()).collect();
    if !bytes.len().is_multiple_of(2) {
        return Err("odd hex length".into());
    }
    let mut out = Vec::with_capacity(bytes.len() / 2);
    let val = |c: u8| -> Result<u8, String> {
        match c {
            b'0'..=b'9' => Ok(c - b'0'),
            b'a'..=b'f' => Ok(c - b'a' + 10),
            b'A'..=b'F' => Ok(c - b'A' + 10),
            _ => Err("bad hex digit".into()),
        }
    };
    for pair in bytes.chunks(2) {
        out.push((val(pair[0])? << 4) | val(pair[1])?);
    }
    Ok(out)
}

/// Decode the Psiphon `server_list_compressed` payload: zlib -> JSON with a
/// hex-encoded inner JSON document -> distinct `region` codes.
pub fn parse_server_list(compressed: &[u8]) -> Result<Vec<String>, String> {
    let mut decoder = flate2::read::ZlibDecoder::new(compressed);
    let mut decoded = Vec::new();
    decoder
        .read_to_end(&mut decoded)
        .map_err(|e| format!("zlib: {e}"))?;
    let outer: serde_json::Value =
        serde_json::from_slice(&decoded).map_err(|e| format!("outer json: {e}"))?;
    let hex = outer
        .get("data")
        .and_then(|v| v.as_str())
        .ok_or_else(|| "server list has no data field".to_string())?;
    let inner = hex_decode(hex)?;
    let text = String::from_utf8_lossy(&inner);
    let codes = extract_regions(&text);
    if codes.is_empty() {
        return Err("no regions found in server list".into());
    }
    Ok(codes)
}

fn fetch_bytes(url: &str) -> Result<Vec<u8>, String> {
    let mut cmd = std::process::Command::new("curl.exe");
    cmd.args([
        "-sS",
        "--http1.1",
        "-m",
        "35",
        "-L",
        "-A",
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) xehn/0.1",
        "--noproxy",
        "*",
        url,
    ]);
    cmd.stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped());
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x0800_0000;
        cmd.creation_flags(CREATE_NO_WINDOW);
    }
    let out = cmd.output().map_err(|e| format!("run curl: {e}"))?;
    if !out.status.success() || out.stdout.is_empty() {
        return Err(format!(
            "curl status {:?}: {}",
            out.status.code(),
            String::from_utf8_lossy(&out.stderr).trim()
        ));
    }
    Ok(out.stdout)
}

/// Pull the current region list from Psiphon's official server list. Called
/// after a Psiphon session connects successfully; the result replaces the
/// cached list so the picker shows the latest regions.
pub fn fetch_official() -> Result<Vec<String>, String> {
    let mut last_err = String::new();
    for url in SERVER_LIST_URLS {
        match fetch_bytes(url) {
            Ok(raw) => match parse_server_list(&raw) {
                Ok(codes) => return Ok(codes),
                Err(e) => last_err = format!("{url}: {e}"),
            },
            Err(e) => last_err = format!("{url}: {e}"),
        }
    }
    Err(format!("拉取 Psiphon 地区列表失败: {last_err}"))
}

/// Fetch and persist the latest list (best effort; returns the new codes).
pub fn refresh() -> Result<Vec<String>, String> {
    let codes = fetch_official()?;
    save_codes(&codes)?;
    Ok(codes)
}

/// Timeout budget used by the background refresh.
pub const REFRESH_TIMEOUT: Duration = Duration::from_secs(20);

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn builtin_table_has_common_regions() {
        assert!(psiphon_region("jp").is_some());
        assert!(list().len() >= PSIPHON_REGIONS.len());
    }

    #[test]
    #[ignore]
    fn fetch_live_server_list() {
        let codes = fetch_official().expect("fetch official Psiphon server list");
        assert!(codes.len() >= 20, "codes={codes:?}");
        eprintln!("Psiphon regions: {} ({codes:?})", codes.len());
    }

    #[test]
    fn extracts_region_codes() {
        let raw = r#"{"servers":[{"region":"US","ip":"1"},{"region":"jp"},{"region":"US"},{"region":"XYZ"}]}"#;
        assert_eq!(extract_regions(raw), vec!["JP".to_string(), "US".to_string()]);
    }
}
