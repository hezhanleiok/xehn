//! `sing-domain`: LOUDS succinct domain/AdGuard matchers and IPv4/IPv6 range sets,
//! migrated from `hiddify-srs` with safe ergonomics and zero-copy `mmap` support.

#![allow(clippy::missing_safety_doc)]

use std::io::Read;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

pub mod adguard;
pub mod domain;
pub mod ipset;

pub use adguard::{format_adguard_from_groups, is_domain_name, parse_adguard_rules, AdGuardParsed};
pub use domain::{AdGuardMatcher, DomainMatcher, RawMmapSlices, SuccinctSet, SuccinctStorage};
pub use ipset::{
    contains_v4, contains_v6, ranges4_to_prefixes, ranges6_to_prefixes, validate_ranges4,
    validate_ranges6, CRange4, CRange6,
};

pub(crate) fn read_byte<R: Read>(r: &mut R) -> Result<u8, String> {
    let mut b = [0u8; 1];
    r.read_exact(&mut b).map_err(|e| format!("EOF: {e}"))?;
    Ok(b[0])
}

pub(crate) fn read_uvarint<R: Read>(r: &mut R) -> Result<u64, String> {
    sing_core::varbin::read_uvarint(r).map_err(|e| e.to_string())
}

pub(crate) fn write_uvarint(out: &mut Vec<u8>, mut x: u64) {
    while x >= 0x80 {
        out.push((x as u8) | 0x80);
        x >>= 7;
    }
    out.push(x as u8);
}

/// High-level safe IPv4 + IPv6 range set (`netipx.IPSet` / `common/ipset` parity).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct IpSet {
    pub ranges4: Vec<CRange4>,
    pub ranges6: Vec<CRange6>,
}

impl IpSet {
    pub fn from_sorted_ranges(ranges4: Vec<CRange4>, ranges6: Vec<CRange6>) -> Result<Self, String> {
        validate_ranges4(&ranges4)?;
        validate_ranges6(&ranges6)?;
        Ok(Self { ranges4, ranges6 })
    }

    pub fn from_cidrs<I>(prefixes: I) -> Self
    where
        I: IntoIterator<Item = (IpAddr, u8)>,
    {
        let mut raw4: Vec<(u32, u32)> = Vec::new();
        let mut raw6: Vec<(u128, u128)> = Vec::new();
        for (ip, bits) in prefixes {
            match ip {
                IpAddr::V4(v4) => {
                    let b = bits.min(32);
                    let mask = if b == 0 { 0 } else { !0u32 << (32 - b) };
                    let start = u32::from(v4) & mask;
                    let end = start | !mask;
                    raw4.push((start, end));
                }
                IpAddr::V6(v6) => {
                    let b = bits.min(128);
                    let mask = if b == 0 { 0 } else { !0u128 << (128 - b) };
                    let start = u128::from(v6) & mask;
                    let end = start | !mask;
                    raw6.push((start, end));
                }
            }
        }
        raw4.sort_by_key(|&(f, _)| f);
        raw6.sort_by_key(|&(f, _)| f);

        let mut ranges4: Vec<CRange4> = Vec::new();
        for (f, t) in raw4 {
            if let Some(last) = ranges4.last_mut() {
                if (last.to as u64) + 1 >= f as u64 {
                    if t > last.to {
                        last.to = t;
                    }
                    continue;
                }
            }
            ranges4.push(CRange4 { from: f, to: t });
        }

        let mut ranges6: Vec<CRange6> = Vec::new();
        for (f, t) in raw6 {
            if let Some(last) = ranges6.last_mut() {
                let last_to = u128::from_be_bytes(last.to);
                if last_to == u128::MAX || last_to + 1 >= f {
                    if t > last_to {
                        last.to = t.to_be_bytes();
                    }
                    continue;
                }
            }
            ranges6.push(CRange6 {
                from: f.to_be_bytes(),
                to: t.to_be_bytes(),
            });
        }

        Self { ranges4, ranges6 }
    }

    #[inline]
    pub fn contains(&self, ip: IpAddr) -> bool {
        match ip {
            IpAddr::V4(v4) => contains_v4(&self.ranges4, u32::from(v4)),
            IpAddr::V6(v6) => {
                if let Some(v4) = v6.to_ipv4_mapped() {
                    contains_v4(&self.ranges4, u32::from(v4))
                } else {
                    contains_v6(&self.ranges6, &v6.octets())
                }
            }
        }
    }

    pub fn prefixes(&self) -> Vec<(IpAddr, u8)> {
        let mut out = Vec::new();
        for (octets, bits) in ranges4_to_prefixes(&self.ranges4) {
            out.push((IpAddr::V4(Ipv4Addr::from(octets)), bits));
        }
        for (octets, bits) in ranges6_to_prefixes(&self.ranges6) {
            out.push((IpAddr::V6(Ipv6Addr::from(octets)), bits));
        }
        out
    }
}

impl DomainMatcher {
    /// Safe match helper when backed by owned storage.
    #[inline]
    pub fn matches_str(&self, domain: &str) -> bool {
        unsafe { self.match_domain(domain.as_bytes()) }
    }
}

impl AdGuardMatcher {
    /// Safe match helper when backed by owned storage.
    #[inline]
    pub fn matches_str(&self, domain: &str) -> bool {
        unsafe { self.match_domain(domain.as_bytes()) }
    }
}
