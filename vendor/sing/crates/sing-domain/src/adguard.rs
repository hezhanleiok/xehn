use std::net::IpAddr;

/// Exact port of Go stdlib `net.isDomainName`.
pub fn is_domain_name(s: &str) -> bool {
    if s == "." {
        return true;
    }
    let bytes = s.as_bytes();
    let l = bytes.len();
    if l == 0 || l > 254 || (l == 254 && bytes[l - 1] != b'.') {
        return false;
    }
    let mut last = b'.';
    let mut non_numeric = false;
    let mut partlen = 0usize;
    for &c in bytes {
        match c {
            b'a'..=b'z' | b'A'..=b'Z' | b'_' => {
                non_numeric = true;
                partlen += 1;
            }
            b'0'..=b'9' => {
                partlen += 1;
            }
            b'-' => {
                if last == b'.' {
                    return false;
                }
                partlen += 1;
                non_numeric = true;
            }
            b'.' => {
                if last == b'.' || last == b'-' {
                    return false;
                }
                if partlen > 63 || partlen == 0 {
                    return false;
                }
                partlen = 0;
            }
            _ => return false,
        }
        last = c;
    }
    if last == b'-' || partlen > 63 {
        return false;
    }
    non_numeric
}

fn substring_before<'a>(s: &'a str, pat: &str) -> &'a str {
    match s.find(pat) {
        Some(idx) => &s[..idx],
        None => s,
    }
}

fn substring_after<'a>(s: &'a str, pat: &str) -> &'a str {
    match s.find(pat) {
        Some(idx) => &s[idx + pat.len()..],
        None => s,
    }
}

fn is_unspecified_ip(s: &str) -> Option<bool> {
    let ip: IpAddr = s.parse().ok()?;
    Some(ip.is_unspecified())
}

fn parse_adguard_host_line(line: &str) -> Result<String, ()> {
    let (before, after) = line.split_once(' ').ok_or(())?;
    let unspec = is_unspecified_ip(before).ok_or(())?;
    if !unspec {
        return Ok(String::new());
    }
    if !is_domain_name(after) {
        return Err(());
    }
    Ok(after.to_string())
}

fn is_adguard_ipcidr_line(mut line: &str) -> bool {
    let mut is_prefix = false;
    if let Some(stripped) = line.strip_suffix('.') {
        is_prefix = true;
        line = stripped;
    }
    let parts: Vec<&str> = line.split('.').collect();
    if parts.len() > 4 || (parts.len() < 4 && !is_prefix) {
        return false;
    }
    parts.iter().all(|p| p.parse::<u8>().is_ok())
}

fn ignore_ipcidr_regexp(mut line: &str) -> bool {
    if let Some(rest) = line.strip_prefix(r"(http?:\/\/)") {
        line = rest;
    } else if let Some(rest) = line.strip_prefix(r"(https?:\/\/)") {
        line = rest;
    } else if let Some(rest) = line.strip_prefix('^') {
        line = rest;
    }
    substring_before(line, r"\.").parse::<u8>().is_ok()
        || substring_before(line, ".").parse::<u8>().is_ok()
}

struct ParsedLine {
    rule_line: String,
    is_raw_domain: bool,
    is_exclude: bool,
    is_suffix: bool,
    has_start: bool,
    has_end: bool,
    is_regexp: bool,
    is_important: bool,
}

impl ParsedLine {
    fn map_domain(&self) -> String {
        let mut s = String::with_capacity(self.rule_line.len() + 3);
        if self.is_suffix {
            s.push_str("||");
        } else if self.has_start {
            s.push('|');
        }
        s.push_str(&self.rule_line);
        if self.has_end {
            s.push('^');
        }
        s
    }
}

pub struct AdGuardParsed {
    pub all_raw_domains: bool,
    pub raw_domains: Vec<String>,
    pub important_domain: Vec<String>,
    pub important_domain_regex: Vec<String>,
    pub important_exclude_domain: Vec<String>,
    pub important_exclude_domain_regex: Vec<String>,
    pub domain: Vec<String>,
    pub domain_regex: Vec<String>,
    pub exclude_domain: Vec<String>,
    pub exclude_domain_regex: Vec<String>,
    pub valid_lines: usize,
    pub ignored_lines: usize,
}

pub fn parse_adguard_rules(input: &str) -> Result<AdGuardParsed, String> {
    let mut rule_lines: Vec<ParsedLine> = Vec::new();
    let mut ignored_lines = 0usize;

    'parse_line: for raw_line in input.lines() {
        let mut rule_line = raw_line.strip_suffix('\r').unwrap_or(raw_line);
        if rule_line.is_empty() || rule_line.starts_with('!') || rule_line.starts_with('#') {
            continue;
        }
        if is_domain_name(rule_line) {
            rule_lines.push(ParsedLine {
                rule_line: rule_line.to_string(),
                is_raw_domain: true,
                is_exclude: false,
                is_suffix: false,
                has_start: false,
                has_end: false,
                is_regexp: false,
                is_important: false,
            });
            continue;
        }
        if let Ok(host_line) = parse_adguard_host_line(rule_line) {
            if !host_line.is_empty() {
                rule_lines.push(ParsedLine {
                    rule_line: host_line,
                    is_raw_domain: true,
                    is_exclude: false,
                    is_suffix: false,
                    has_start: true,
                    has_end: true,
                    is_regexp: false,
                    is_important: false,
                });
            }
            continue;
        }

        rule_line = rule_line.strip_suffix('|').unwrap_or(rule_line);
        let mut is_exclude = false;
        let mut is_suffix = false;
        let mut has_start = false;
        let mut has_end = false;
        let mut is_regexp = false;
        let mut is_important = false;

        if !rule_line.starts_with('/') && rule_line.contains('$') {
            let params = substring_after(rule_line, "$");
            for param in params.split(',') {
                let parts: Vec<&str> = param.split('=').collect();
                let mut accepted = false;
                if !parts.is_empty() && parts.len() <= 2 {
                    match parts[0] {
                        "important" => {
                            accepted = true;
                            is_important = true;
                        }
                        "dnsrewrite"
                            if parts.len() == 2 && is_unspecified_ip(parts[1]) == Some(true) =>
                        {
                            accepted = true;
                        }
                        _ => {}
                    }
                }
                if !accepted {
                    ignored_lines += 1;
                    continue 'parse_line;
                }
            }
            rule_line = substring_before(rule_line, "$");
        }

        if let Some(rest) = rule_line.strip_prefix("@@") {
            rule_line = rest;
            is_exclude = true;
        }
        rule_line = rule_line.strip_suffix('|').unwrap_or(rule_line);
        if let Some(rest) = rule_line.strip_prefix("||") {
            rule_line = rest;
            is_suffix = true;
        } else if let Some(rest) = rule_line.strip_prefix('|') {
            rule_line = rest;
            has_start = true;
        }
        if let Some(rest) = rule_line.strip_suffix('^') {
            rule_line = rest;
            has_end = true;
        }

        if rule_line.len() >= 2 && rule_line.starts_with('/') && rule_line.ends_with('/') {
            let inner = &rule_line[1..rule_line.len() - 1];
            if ignore_ipcidr_regexp(inner) {
                ignored_lines += 1;
                continue;
            }
            rule_line = inner;
            is_regexp = true;
        } else {
            if rule_line.contains("://") {
                rule_line = substring_after(rule_line, "://");
                is_suffix = true;
            }
            if rule_line.contains('/')
                || rule_line.contains('?')
                || rule_line.contains('&')
                || rule_line.contains('[')
                || rule_line.contains(']')
                || rule_line.contains('(')
                || rule_line.contains(')')
                || rule_line.contains('!')
                || rule_line.contains('#')
                || rule_line.contains('~')
                || rule_line.is_empty()
            {
                ignored_lines += 1;
                continue;
            }
            let mut domain_check = if rule_line.starts_with('.') || rule_line.starts_with('-') {
                format!("r{rule_line}")
            } else {
                rule_line.to_string()
            };
            if domain_check.contains('*') {
                domain_check = domain_check.replace('*', "x");
            }
            if !is_domain_name(&domain_check) {
                let _ = is_adguard_ipcidr_line(rule_line);
                ignored_lines += 1;
                continue;
            }
        }

        rule_lines.push(ParsedLine {
            rule_line: rule_line.to_string(),
            is_raw_domain: false,
            is_exclude,
            is_suffix,
            has_start,
            has_end,
            is_regexp,
            is_important,
        });
    }

    if rule_lines.is_empty() {
        return Err("AdGuard rule-set is empty or all rules are unsupported".to_string());
    }

    let valid_lines = rule_lines.len();
    if rule_lines.iter().all(|it| it.is_raw_domain) {
        return Ok(AdGuardParsed {
            all_raw_domains: true,
            raw_domains: rule_lines.into_iter().map(|it| it.rule_line).collect(),
            important_domain: Vec::new(),
            important_domain_regex: Vec::new(),
            important_exclude_domain: Vec::new(),
            important_exclude_domain_regex: Vec::new(),
            domain: Vec::new(),
            domain_regex: Vec::new(),
            exclude_domain: Vec::new(),
            exclude_domain_regex: Vec::new(),
            valid_lines,
            ignored_lines,
        });
    }

    let mut out = AdGuardParsed {
        all_raw_domains: false,
        raw_domains: Vec::new(),
        important_domain: Vec::new(),
        important_domain_regex: Vec::new(),
        important_exclude_domain: Vec::new(),
        important_exclude_domain_regex: Vec::new(),
        domain: Vec::new(),
        domain_regex: Vec::new(),
        exclude_domain: Vec::new(),
        exclude_domain_regex: Vec::new(),
        valid_lines,
        ignored_lines,
    };

    for it in rule_lines {
        let mapped = it.map_domain();
        match (it.is_important, it.is_regexp, it.is_exclude) {
            (true, false, false) => out.important_domain.push(mapped),
            (true, true, false) => out.important_domain_regex.push(mapped),
            (true, false, true) => out.important_exclude_domain.push(mapped),
            (true, true, true) => out.important_exclude_domain_regex.push(mapped),
            (false, false, false) => out.domain.push(mapped),
            (false, true, false) => out.domain_regex.push(mapped),
            (false, false, true) => out.exclude_domain.push(mapped),
            (false, true, true) => out.exclude_domain_regex.push(mapped),
        }
    }
    Ok(out)
}

#[allow(clippy::too_many_arguments)]
pub fn format_adguard_from_groups(
    important_domain: &[String],
    important_domain_regex: &[String],
    important_exclude_domain: &[String],
    important_exclude_domain_regex: &[String],
    domain: &[String],
    domain_regex: &[String],
    exclude_domain: &[String],
    exclude_domain_regex: &[String],
) -> Vec<u8> {
    let mut out = String::new();
    for s in important_domain {
        out.push_str(s);
        out.push_str("$important\n");
    }
    for s in important_domain_regex {
        out.push('/');
        out.push_str(s);
        out.push_str("/$important\n");
    }
    for s in important_exclude_domain {
        out.push_str("@@");
        out.push_str(s);
        out.push_str("$important\n");
    }
    for s in important_exclude_domain_regex {
        out.push_str("@@/");
        out.push_str(s);
        out.push_str("/$important\n");
    }
    for s in domain {
        out.push_str(s);
        out.push('\n');
    }
    for s in domain_regex {
        out.push('/');
        out.push_str(s);
        out.push_str("/\n");
    }
    for s in exclude_domain {
        out.push_str("@@");
        out.push_str(s);
        out.push('\n');
    }
    for s in exclude_domain_regex {
        out.push_str("@@/");
        out.push_str(s);
        out.push_str("/\n");
    }
    out.into_bytes()
}
