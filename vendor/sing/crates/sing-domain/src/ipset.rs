#[repr(C)]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct CRange4 {
    pub from: u32,
    pub to: u32,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct CRange6 {
    pub from: [u8; 16],
    pub to: [u8; 16],
}

pub fn validate_ranges4(ranges: &[CRange4]) -> Result<(), String> {
    for (i, r) in ranges.iter().enumerate() {
        if r.from > r.to {
            return Err(format!("ipset: malformed range {i}"));
        }
        if i > 0 && ranges[i - 1].to >= r.from {
            return Err(format!("ipset: unordered range {i}"));
        }
    }
    Ok(())
}

pub fn validate_ranges6(ranges: &[CRange6]) -> Result<(), String> {
    for (i, r) in ranges.iter().enumerate() {
        let from = u128::from_be_bytes(r.from);
        let to = u128::from_be_bytes(r.to);
        if from > to {
            return Err(format!("ipset: malformed range {i}"));
        }
        if i > 0 {
            let prev_to = u128::from_be_bytes(ranges[i - 1].to);
            if prev_to >= from {
                return Err(format!("ipset: unordered range {i}"));
            }
        }
    }
    Ok(())
}

pub fn contains_v4(ranges: &[CRange4], target: u32) -> bool {
    ranges
        .binary_search_by(|r| {
            if r.from > target {
                std::cmp::Ordering::Greater
            } else if r.to < target {
                std::cmp::Ordering::Less
            } else {
                std::cmp::Ordering::Equal
            }
        })
        .is_ok()
}

pub fn contains_v6(ranges: &[CRange6], target: &[u8; 16]) -> bool {
    let t = u128::from_be_bytes(*target);
    ranges
        .binary_search_by(|r| {
            let from = u128::from_be_bytes(r.from);
            if from > t {
                return std::cmp::Ordering::Greater;
            }
            let to = u128::from_be_bytes(r.to);
            if to < t {
                return std::cmp::Ordering::Less;
            }
            std::cmp::Ordering::Equal
        })
        .is_ok()
}

/// Merges sorted, non-overlapping ranges that touch (`prev.to + 1 == cur.from`), matching how
/// `netipx.IPSetBuilder` coalesces ranges before `IPSet.Prefixes()` decomposes them.
fn merge_adjacent_v4(ranges: &[CRange4]) -> Vec<(u64, u64)> {
    let mut out: Vec<(u64, u64)> = Vec::with_capacity(ranges.len());
    for r in ranges {
        if r.from > r.to {
            continue;
        }
        let (f, t) = (r.from as u64, r.to as u64);
        if let Some(last) = out.last_mut() {
            if last.1 + 1 >= f {
                if t > last.1 {
                    last.1 = t;
                }
                continue;
            }
        }
        out.push((f, t));
    }
    out
}

fn merge_adjacent_v6(ranges: &[CRange6]) -> Vec<(u128, u128)> {
    let mut out: Vec<(u128, u128)> = Vec::with_capacity(ranges.len());
    for r in ranges {
        let f = u128::from_be_bytes(r.from);
        let t = u128::from_be_bytes(r.to);
        if f > t {
            continue;
        }
        if let Some(last) = out.last_mut() {
            if last.1 == u128::MAX || last.1 + 1 >= f {
                if t > last.1 {
                    last.1 = t;
                }
                continue;
            }
        }
        out.push((f, t));
    }
    out
}

/// Decomposes inclusive IPv4 ranges `[from, to]` into canonical minimal `(addr, prefix_len)` CIDRs.
pub fn ranges4_to_prefixes(ranges: &[CRange4]) -> Vec<([u8; 4], u8)> {
    let mut out = Vec::new();
    for (from, to) in merge_adjacent_v4(ranges) {
        let mut cur = from;
        let end = to;
        while cur <= end {
            let tz = if cur == 0 {
                32
            } else {
                (cur as u32).trailing_zeros()
            };
            let rem = end - cur + 1;
            let max_rem_bits = 63 - rem.leading_zeros();
            let host_bits = tz.min(max_rem_bits);
            let prefix_len = (32 - host_bits) as u8;
            out.push(((cur as u32).to_be_bytes(), prefix_len));
            cur += 1u64 << host_bits;
        }
    }
    out
}

/// Decomposes inclusive IPv6 ranges `[from, to]` into canonical minimal `(addr, prefix_len)` CIDRs.
pub fn ranges6_to_prefixes(ranges: &[CRange6]) -> Vec<([u8; 16], u8)> {
    let mut out = Vec::new();
    for (from, to) in merge_adjacent_v6(ranges) {
        let mut cur = from;
        let end = to;
        loop {
            if cur == 0 && end == u128::MAX {
                out.push(([0u8; 16], 0));
                break;
            }
            let tz = if cur == 0 { 128 } else { cur.trailing_zeros() };
            // `end - cur` cannot overflow u128, and since !(cur == 0 && end == u128::MAX),
            // `end - cur < u128::MAX`, so `rem = (end - cur) + 1` fits in u128!
            let rem = (end - cur) + 1;
            let max_rem_bits = 127 - rem.leading_zeros();
            let host_bits = tz.min(max_rem_bits);
            let prefix_len = (128 - host_bits) as u8;
            out.push((cur.to_be_bytes(), prefix_len));
            let step = 1u128 << host_bits;
            match cur.checked_add(step) {
                Some(next) if next <= end => cur = next,
                _ => break,
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_ipset_validation_and_prefixes() {
        let r4 = [
            CRange4 {
                from: 0x0a000000,
                to: 0x0a0000ff,
            },
            CRange4 {
                from: 0xc0a80101,
                to: 0xc0a80102,
            },
        ];
        validate_ranges4(&r4).unwrap();
        assert!(contains_v4(&r4, 0x0a000042));
        assert!(!contains_v4(&r4, 0x0a000100));
        let p4 = ranges4_to_prefixes(&r4);
        assert_eq!(
            p4,
            vec![([10, 0, 0, 0], 24), ([192, 168, 1, 1], 32), ([192, 168, 1, 2], 32)]
        );

        let full_v6 = [CRange6 {
            from: [0u8; 16],
            to: [0xff; 16],
        }];
        assert_eq!(ranges6_to_prefixes(&full_v6), vec![([0u8; 16], 0)]);

        // Adjacent ranges coalesce before decomposition, like netipx.IPSet.Prefixes().
        let adj = [
            CRange4 { from: 0x0a000000, to: 0x0a00007f },
            CRange4 { from: 0x0a000080, to: 0x0a0000ff },
        ];
        validate_ranges4(&adj).unwrap();
        assert_eq!(ranges4_to_prefixes(&adj), vec![([10, 0, 0, 0], 24)]);
    }
}
