//! Comment-aware JSON unmarshaling, `Listable<T>`, `HumanDuration`, `MemoryBytes`,
//! and `BadJson` object merging (`common/json`, `badoption`, `badjson`, `byteformats` parity).

use std::fmt;
use std::ops::Deref;
use std::str::FromStr;
use std::time::Duration;

use serde::de::DeserializeOwned;
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::{Map, Value};

/// Strips `#`, `//`, and `/* ... */` comments outside quoted strings while preserving exact
/// newline positions (so error line numbers match the original input), matching `common/json/comment.go`
/// including Hiddify's out-of-bounds and EOF-slash fixes (`643b9d0`, `abac2f3`).
pub fn strip_json_comments(input: &str) -> String {
    #[derive(Clone, Copy, PartialEq, Eq)]
    enum State {
        Content,
        Escape,
        DoubleQuote,
        DoubleQuoteEscape,
        SingleQuote,
        SingleQuoteEscape,
        LineComment,
        Slash,
        BlockComment,
        BlockCommentStar,
    }

    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut state = State::Content;

    for &b in bytes {
        match state {
            State::Content => match b {
                b'"' => {
                    out.push(b);
                    state = State::DoubleQuote;
                }
                b'\'' => {
                    out.push(b);
                    state = State::SingleQuote;
                }
                b'\\' => {
                    state = State::Escape;
                }
                b'#' => {
                    state = State::LineComment;
                }
                b'/' => {
                    state = State::Slash;
                }
                _ => out.push(b),
            },
            State::Escape => {
                out.push(b'\\');
                out.push(b);
                state = State::Content;
            }
            State::DoubleQuote => match b {
                b'"' => {
                    out.push(b);
                    state = State::Content;
                }
                b'\\' => {
                    state = State::DoubleQuoteEscape;
                }
                _ => out.push(b),
            },
            State::DoubleQuoteEscape => {
                out.push(b'\\');
                out.push(b);
                state = State::DoubleQuote;
            }
            State::SingleQuote => match b {
                b'\'' => {
                    out.push(b);
                    state = State::Content;
                }
                b'\\' => {
                    state = State::SingleQuoteEscape;
                }
                _ => out.push(b),
            },
            State::SingleQuoteEscape => {
                out.push(b'\\');
                out.push(b);
                state = State::SingleQuote;
            }
            State::LineComment => {
                if b == b'\n' {
                    out.push(b'\n');
                    state = State::Content;
                }
            }
            State::Slash => match b {
                b'/' => {
                    state = State::LineComment;
                }
                b'*' => {
                    state = State::BlockComment;
                }
                _ => {
                    out.push(b'/');
                    out.push(b);
                    state = State::Content;
                }
            },
            State::BlockComment => match b {
                b'*' => {
                    state = State::BlockCommentStar;
                }
                b'\n' => out.push(b'\n'),
                _ => {}
            },
            State::BlockCommentStar => match b {
                b'/' => {
                    state = State::Content;
                }
                b'*' => {}
                b'\n' => {
                    out.push(b'\n');
                    state = State::BlockComment;
                }
                _ => {
                    state = State::BlockComment;
                }
            },
        }
    }

    if state == State::Slash {
        out.push(b'/');
    }

    // Input was valid UTF-8 and we only stripped ASCII comment characters.
    String::from_utf8(out).unwrap_or_default()
}

/// Parses JSON with comments (`//`, `#`, `/* */`) into `T`.
pub fn from_str_jsonc<T: DeserializeOwned>(input: &str) -> Result<T, serde_json::Error> {
    let cleaned = strip_json_comments(input);
    serde_json::from_str(&cleaned)
}

/// Recursively merges `overlay` into `base` (`common/json/badjson` object merge parity).
pub fn merge_json_values(base: Value, overlay: Value, append_arrays: bool) -> Value {
    match (base, overlay) {
        (Value::Object(mut a), Value::Object(b)) => {
            for (k, v) in b {
                match a.remove(&k) {
                    Some(existing) => {
                        a.insert(k, merge_json_values(existing, v, append_arrays));
                    }
                    None => {
                        a.insert(k, v);
                    }
                }
            }
            Value::Object(a)
        }
        (Value::Array(mut a), Value::Array(b)) if append_arrays => {
            a.extend(b);
            Value::Array(a)
        }
        (_, b) => b,
    }
}

/// Deserializes either a single `T` or a JSON array `[T, ...]` (`badoption.Listable[T]` parity).
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct Listable<T>(pub Vec<T>);

impl<T> Default for Listable<T> {
    fn default() -> Self {
        Self(Vec::new())
    }
}

impl<T> Listable<T> {
    #[inline]
    pub fn into_vec(self) -> Vec<T> {
        self.0
    }

    #[inline]
    pub fn as_slice(&self) -> &[T] {
        &self.0
    }
}

impl<T> Deref for Listable<T> {
    type Target = [T];

    fn deref(&self) -> &Self::Target {
        &self.0
    }
}

impl<T> From<Vec<T>> for Listable<T> {
    fn from(v: Vec<T>) -> Self {
        Self(v)
    }
}

impl<T> From<T> for Listable<T> {
    fn from(item: T) -> Self {
        Self(vec![item])
    }
}

impl<T: Serialize> Serialize for Listable<T> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        if self.0.len() == 1 {
            self.0[0].serialize(serializer)
        } else {
            self.0.serialize(serializer)
        }
    }
}

impl<'de, T: Deserialize<'de>> Deserialize<'de> for Listable<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum OneOrMany<U> {
            Many(Vec<U>),
            One(U),
        }
        match OneOrMany::<T>::deserialize(deserializer)? {
            OneOrMany::Many(v) => Ok(Self(v)),
            OneOrMany::One(item) => Ok(Self(vec![item])),
        }
    }
}

/// Go-compatible duration parser supporting `"d"`, `"h"`, `"m"`, `"s"`, `"ms"`, `"us"`, `"µs"`, `"ns"`
/// as well as integer nanoseconds/milliseconds (`badoption.Duration` parity).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct HumanDuration(pub Duration);

impl HumanDuration {
    pub fn parse_str(input: &str) -> Result<Self, String> {
        let s = input.trim();
        if s.is_empty() || s == "0" {
            return Ok(Self(Duration::ZERO));
        }
        let s = s.strip_prefix('+').unwrap_or(s);
        if s.starts_with('-') {
            return Err(format!("negative duration unsupported: {input}"));
        }
        let bytes = s.as_bytes();
        let mut i = 0usize;
        let mut total_nanos: u128 = 0;

        while i < bytes.len() {
            let num_start = i;
            let mut has_dot = false;
            while i < bytes.len() && (bytes[i].is_ascii_digit() || bytes[i] == b'.') {
                if bytes[i] == b'.' {
                    if has_dot {
                        return Err(format!("invalid duration: {input}"));
                    }
                    has_dot = true;
                }
                i += 1;
            }
            if i == num_start {
                return Err(format!("invalid duration number in: {input}"));
            }
            let num_str = &s[num_start..i];
            let unit_start = i;
            while i < bytes.len() && !bytes[i].is_ascii_digit() && bytes[i] != b'.' {
                i += 1;
            }
            let unit = &s[unit_start..i];
            let unit_nanos: u128 = match unit {
                "ns" => 1,
                "us" | "µs" | "μs" => 1_000,
                "ms" => 1_000_000,
                "s" => 1_000_000_000,
                "m" => 60 * 1_000_000_000,
                "h" => 3600 * 1_000_000_000,
                "d" => 86_400 * 1_000_000_000,
                _ => return Err(format!("unknown duration unit '{unit}' in: {input}")),
            };

            let nanos = if let Some((int_part, frac_part)) = num_str.split_once('.') {
                let whole: u128 = if int_part.is_empty() {
                    0
                } else {
                    int_part
                        .parse()
                        .map_err(|_| format!("invalid duration: {input}"))?
                };
                let mut frac_scaled: u128 = 0;
                let mut scale: u128 = 1;
                for ch in frac_part.bytes().take(9) {
                    frac_scaled = frac_scaled * 10 + (ch - b'0') as u128;
                    scale *= 10;
                }
                whole
                    .checked_mul(unit_nanos)
                    .and_then(|w| w.checked_add((frac_scaled * unit_nanos) / scale))
                    .ok_or_else(|| format!("duration overflow: {input}"))?
            } else {
                let whole: u128 = num_str
                    .parse()
                    .map_err(|_| format!("invalid duration: {input}"))?;
                whole
                    .checked_mul(unit_nanos)
                    .ok_or_else(|| format!("duration overflow: {input}"))?
            };

            total_nanos = total_nanos
                .checked_add(nanos)
                .ok_or_else(|| format!("duration overflow: {input}"))?;
        }

        let secs = u64::try_from(total_nanos / 1_000_000_000)
            .map_err(|_| format!("duration overflow: {input}"))?;
        let sub_nanos = (total_nanos % 1_000_000_000) as u32;
        Ok(Self(Duration::new(secs, sub_nanos)))
    }
}

impl FromStr for HumanDuration {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse_str(s)
    }
}

impl fmt::Display for HumanDuration {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let mut secs = self.0.as_secs();
        let nanos = self.0.subsec_nanos();
        if secs == 0 && nanos == 0 {
            return write!(f, "0s");
        }
        if secs >= 86_400 && secs.is_multiple_of(86_400) && nanos == 0 {
            return write!(f, "{}d", secs / 86_400);
        }
        if secs >= 3600 {
            write!(f, "{}h", secs / 3600)?;
            secs %= 3600;
        }
        if secs >= 60 {
            write!(f, "{}m", secs / 60)?;
            secs %= 60;
        }
        if secs > 0 && nanos == 0 {
            write!(f, "{secs}s")?;
        } else if nanos > 0 {
            if secs > 0 {
                write!(f, "{secs}s")?;
            }
            if nanos.is_multiple_of(1_000_000) {
                write!(f, "{}ms", nanos / 1_000_000)?;
            } else if nanos.is_multiple_of(1_000) {
                write!(f, "{}us", nanos / 1_000)?;
            } else {
                write!(f, "{nanos}ns")?;
            }
        }
        Ok(())
    }
}

impl Serialize for HumanDuration {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.to_string())
    }
}

impl<'de> Deserialize<'de> for HumanDuration {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum RawDur {
            Str(String),
            Nanos(u64),
        }
        match RawDur::deserialize(deserializer)? {
            RawDur::Str(s) => Self::parse_str(&s).map_err(serde::de::Error::custom),
            RawDur::Nanos(ns) => Ok(Self(Duration::from_nanos(ns))),
        }
    }
}

/// Byte size parser (`common/byteformats.MemoryBytes` / `NetworkBytes` parity: `B`, `KB`/`KiB`, `MB`/`MiB`, `GB`/`GiB`, `TB`).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct MemoryBytes(pub u64);

impl MemoryBytes {
    pub fn parse_str(input: &str) -> Result<Self, String> {
        let s = input.trim();
        if let Ok(raw) = s.parse::<u64>() {
            return Ok(Self(raw));
        }
        let idx = s
            .find(|c: char| !c.is_ascii_digit() && c != '.' && !c.is_ascii_whitespace())
            .ok_or_else(|| format!("invalid byte size: {input}"))?;
        let num: f64 = s[..idx]
            .trim()
            .parse()
            .map_err(|_| format!("invalid byte number: {input}"))?;
        let unit = s[idx..].trim().to_ascii_lowercase();
        let mult: f64 = match unit.as_str() {
            "b" | "byte" | "bytes" => 1.0,
            "k" | "kb" | "kib" => 1024.0,
            "m" | "mb" | "mib" => 1024.0 * 1024.0,
            "g" | "gb" | "gib" => 1024.0 * 1024.0 * 1024.0,
            "t" | "tb" | "tib" => 1024.0 * 1024.0 * 1024.0 * 1024.0,
            _ => return Err(format!("unknown byte unit '{unit}' in: {input}")),
        };
        Ok(Self((num * mult) as u64))
    }
}

impl Serialize for MemoryBytes {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_u64(self.0)
    }
}

impl<'de> Deserialize<'de> for MemoryBytes {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum RawBytes {
            Num(u64),
            Str(String),
        }
        match RawBytes::deserialize(deserializer)? {
            RawBytes::Num(n) => Ok(Self(n)),
            RawBytes::Str(s) => Self::parse_str(&s).map_err(serde::de::Error::custom),
        }
    }
}

pub type JsonObject = Map<String, Value>;
