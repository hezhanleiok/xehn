use std::sync::OnceLock;

use super::{read_byte, read_uvarint, write_uvarint};

pub const PREFIX_LABEL: u8 = b'\r';
pub const ROOT_LABEL: u8 = b'\n';
pub const ANY_LABEL: u8 = b'*';
pub const SUFFIX_LABEL: u8 = 0x08; // '\b'

struct Tables {
    mask: [u64; 65],
    r_mask_upto: [u64; 64],
    select8: [u8; 256 * 8],
}

fn tables() -> &'static Tables {
    static TABLES: OnceLock<Tables> = OnceLock::new();
    TABLES.get_or_init(|| {
        let mut mask = [0u64; 65];
        for (i, slot) in mask.iter_mut().enumerate().take(64) {
            *slot = (1u64 << i) - 1;
        }
        mask[64] = u64::MAX;

        let mut r_mask_upto = [0u64; 64];
        for (i, slot) in r_mask_upto.iter_mut().enumerate() {
            let m = if i == 63 {
                u64::MAX
            } else {
                (1u64 << (i + 1)) - 1
            };
            *slot = !m;
        }

        let mut select8 = [0u8; 256 * 8];
        for i in 0..256usize {
            let mut w = i as u8;
            for j in 0..8usize {
                let x = w.trailing_zeros() as u8;
                w &= w.wrapping_sub(1);
                select8[i * 8 + j] = x;
            }
        }

        Tables {
            mask,
            r_mask_upto,
            select8,
        }
    })
}

/// Decodes one UTF-8 rune exactly like Go `utf8.DecodeRune(p)`: returns `(rune, consumed_bytes)`.
#[inline]
fn go_decode_rune(p: &[u8]) -> (char, usize) {
    if p.is_empty() {
        return ('\u{FFFD}', 0);
    }
    if p[0] < 0x80 {
        return (p[0] as char, 1);
    }
    match std::str::from_utf8(p) {
        Ok(s) => {
            let ch = s.chars().next().unwrap();
            (ch, ch.len_utf8())
        }
        Err(e) => {
            let valid_len = e.valid_up_to();
            if valid_len > 0 {
                let s = unsafe { std::str::from_utf8_unchecked(&p[..valid_len]) };
                let ch = s.chars().next().unwrap();
                (ch, ch.len_utf8())
            } else {
                ('\u{FFFD}', 1)
            }
        }
    }
}

/// Exact replica of Go `domain.reverseDomain` (`utf8.DecodeRuneInString` + `utf8.EncodeRune(b[l-i:], r)`).
pub fn reverse_domain_bytes(domain: &[u8]) -> Vec<u8> {
    let l = domain.len();
    if domain.is_ascii() {
        let mut b = Vec::with_capacity(l);
        for &ch in domain.iter().rev() {
            b.push(ch);
        }
        return b;
    }
    let mut b = vec![0u8; l];
    let mut i = 0usize;
    let mut tmp = [0u8; 4];
    while i < l {
        let (r, n) = go_decode_rune(&domain[i..]);
        i += n;
        let enc = r.encode_utf8(&mut tmp).as_bytes();
        let start = l - i;
        let copy_len = enc.len().min(l - start);
        b[start..start + copy_len].copy_from_slice(&enc[..copy_len]);
    }
    b
}

#[inline]
fn set_bit(bm: &mut Vec<u64>, i: usize, v: u64) {
    while (i >> 6) >= bm.len() {
        bm.push(0);
    }
    bm[i >> 6] |= v << (i & 63);
}

#[inline]
fn get_bit(bm: &[u64], i: usize) -> u64 {
    bm[i >> 6] & (1u64 << (i & 63))
}

#[inline]
fn rank64(words: &[u64], rindex: &[i32], i: i32) -> (i32, i32) {
    let t = tables();
    let word_i = (i >> 6) as usize;
    let j = (i & 63) as usize;
    let n = rindex[word_i];
    let w = words[word_i];
    let c1 = n + (w & t.mask[j]).count_ones() as i32;
    (c1, ((w >> j) & 1) as i32)
}

#[inline]
fn count_zeros(bm: &[u64], ranks: &[i32], i: usize) -> usize {
    let (a, _) = rank64(bm, ranks, i as i32);
    i - (a as usize)
}

#[inline]
fn select32_r64(words: &[u64], select_index: &[i32], rank_index: &[i32], i: i32) -> (i32, i32) {
    let t = tables();
    let l = words.len() as i32;
    let mut word_i = (select_index[(i >> 5) as usize] >> 6) as usize;
    while rank_index[word_i + 1] <= i {
        word_i += 1;
    }
    let mut w = words[word_i];
    let mut ww = w;
    let base = (word_i as i32) << 6;
    let mut find_ith = (i - rank_index[word_i]) as usize;
    let mut offset = 0i32;

    let ones32 = (ww as u32).count_ones() as usize;
    if ones32 <= find_ith {
        find_ith -= ones32;
        offset |= 32;
        ww >>= 32;
    }
    let ones16 = (ww as u16).count_ones() as usize;
    if ones16 <= find_ith {
        find_ith -= ones16;
        offset |= 16;
        ww >>= 16;
    }
    let ones8 = (ww as u8).count_ones() as usize;
    let mut a = if ones8 <= find_ith {
        (t.select8[(((ww >> 5) & 0x7f8) as usize) | (find_ith - ones8)] as i32) + offset + 8
    } else {
        (t.select8[(((ww & 0xff) << 3) as usize) | find_ith] as i32) + offset
    };
    a += base;
    w &= t.r_mask_upto[(a & 63) as usize];
    if w != 0 {
        return (a, base + (w.trailing_zeros() as i32));
    }
    word_i += 1;
    while (word_i as i32) < l {
        w = words[word_i];
        if w != 0 {
            return (a, ((word_i as i32) << 6) + (w.trailing_zeros() as i32));
        }
        word_i += 1;
    }
    (a, l << 6)
}

#[inline]
fn select_ith_one(bm: &[u64], ranks: &[i32], selects: &[i32], i: isize) -> isize {
    let (a, _) = select32_r64(bm, selects, ranks, i as i32);
    a as isize
}

pub fn index_select32_r64(words: &[u64]) -> (Vec<i32>, Vec<i32>) {
    let l = words.len() << 6;
    let mut sidx = Vec::with_capacity(words.len());
    let mut ith: i64 = -1;
    for i in 0..l {
        if (words[i >> 6] & (1u64 << (i & 63))) != 0 {
            ith += 1;
            if (ith & 31) == 0 {
                sidx.push(i as i32);
            }
        }
    }
    sidx.shrink_to_fit();

    let mut ridx = Vec::with_capacity(words.len() + 1);
    let mut n = 0i32;
    for &w in words {
        ridx.push(n);
        n += w.count_ones() as i32;
    }
    ridx.push(n);
    (sidx, ridx)
}

pub fn count_label_bitmap(label_bitmap: &[u64]) -> (usize, usize) {
    let mut ones_count = 0usize;
    let mut last_one_index: isize = -1;
    for (word_index, &word) in label_bitmap.iter().enumerate() {
        ones_count += word.count_ones() as usize;
        if word != 0 {
            last_one_index = ((word_index << 6) | (63 - word.leading_zeros() as usize)) as isize;
        }
    }
    let zeros_count = ((last_one_index + 1) - (ones_count as isize)).max(0) as usize;
    (ones_count, zeros_count)
}

/// Backing storage for `SuccinctSet`: either Rust-heap owned or raw pointers into an OS `mmap` region.
/// Note: `Borrowed` stores raw pointers and lengths (never `&'static [T]`), so dropping `Borrowed`
/// never dereferences memory even if `munmap` runs concurrently during Go GC cleanup!
pub enum SuccinctStorage {
    Owned {
        leaves: Vec<u64>,
        label_bitmap: Vec<u64>,
        labels: Vec<u8>,
        ranks: Vec<i32>,
        selects: Vec<i32>,
    },
    Borrowed {
        leaves_ptr: *const u64,
        leaves_len: usize,
        bitmap_ptr: *const u64,
        bitmap_len: usize,
        labels_ptr: *const u8,
        labels_len: usize,
        ranks_ptr: *const i32,
        ranks_len: usize,
        selects_ptr: *const i32,
        selects_len: usize,
    },
}

unsafe impl Send for SuccinctStorage {}
unsafe impl Sync for SuccinctStorage {}

pub struct SuccinctViews<'a> {
    pub leaves: &'a [u64],
    pub label_bitmap: &'a [u64],
    pub labels: &'a [u8],
    pub ranks: &'a [i32],
    pub selects: &'a [i32],
}

#[repr(C)]
#[derive(Clone, Copy)]
pub struct RawMmapSlices {
    pub leaves_ptr: *const u64,
    pub leaves_len: usize,
    pub bitmap_ptr: *const u64,
    pub bitmap_len: usize,
    pub labels_ptr: *const u8,
    pub labels_len: usize,
    pub ranks_ptr: *const i32,
    pub ranks_len: usize,
    pub selects_ptr: *const i32,
    pub selects_len: usize,
    pub is_borrowed: u8,
}

pub struct SuccinctSet {
    storage: SuccinctStorage,
}

impl SuccinctSet {
    pub fn build(keys: &[Vec<u8>]) -> Self {
        let mut leaves = Vec::new();
        let mut label_bitmap = Vec::new();
        let mut labels = Vec::new();

        if keys.is_empty() {
            leaves.push(0);
            label_bitmap.push(1);
            let (selects, ranks) = index_select32_r64(&label_bitmap);
            return Self {
                storage: SuccinctStorage::Owned {
                    leaves,
                    label_bitmap,
                    labels,
                    ranks,
                    selects,
                },
            };
        }

        struct QElt {
            s: usize,
            e: usize,
            col: usize,
        }
        let mut l_idx = 0usize;
        let mut queue = vec![QElt {
            s: 0,
            e: keys.len(),
            col: 0,
        }];
        let mut i = 0usize;
        while i < queue.len() {
            let mut s = queue[i].s;
            let e = queue[i].e;
            let col = queue[i].col;
            if s < e && col == keys[s].len() {
                s += 1;
                set_bit(&mut leaves, i, 1);
            }
            let mut j = s;
            while j < e {
                let frm = j;
                let ch = keys[frm][col];
                while j < e && keys[j][col] == ch {
                    j += 1;
                }
                queue.push(QElt {
                    s: frm,
                    e: j,
                    col: col + 1,
                });
                labels.push(ch);
                set_bit(&mut label_bitmap, l_idx, 0);
                l_idx += 1;
            }
            set_bit(&mut label_bitmap, l_idx, 1);
            l_idx += 1;
            i += 1;
        }
        let leaves_words = ((l_idx - labels.len()) + 63) >> 6;
        if leaves.len() < leaves_words {
            leaves.resize(leaves_words, 0);
        }
        let (selects, ranks) = index_select32_r64(&label_bitmap);
        Self {
            storage: SuccinctStorage::Owned {
                leaves,
                label_bitmap,
                labels,
                ranks,
                selects,
            },
        }
    }

    pub fn from_varbin_bytes(data: &[u8]) -> Result<(Self, usize), String> {
        let mut cursor = std::io::Cursor::new(data);
        let _version = read_byte(&mut cursor)?;
        let leaves_len = read_uvarint(&mut cursor)? as usize;
        if leaves_len > (1 << 23) {
            return Err("domain: malformed succinct set".to_string());
        }
        let pos = cursor.position() as usize;
        let leaves_bytes = leaves_len
            .checked_mul(8)
            .ok_or_else(|| "domain: malformed succinct set".to_string())?;
        if pos + leaves_bytes > data.len() {
            return Err("EOF".to_string());
        }
        let mut leaves = Vec::with_capacity(leaves_len);
        for &chunk in data[pos..pos + leaves_bytes].as_chunks::<8>().0 {
            leaves.push(u64::from_be_bytes(chunk));
        }
        cursor.set_position((pos + leaves_bytes) as u64);

        let bm_len = read_uvarint(&mut cursor)? as usize;
        if bm_len > (1 << 23) {
            return Err("domain: malformed succinct set".to_string());
        }
        let pos = cursor.position() as usize;
        let bm_bytes = bm_len
            .checked_mul(8)
            .ok_or_else(|| "domain: malformed succinct set".to_string())?;
        if pos + bm_bytes > data.len() {
            return Err("EOF".to_string());
        }
        let mut label_bitmap = Vec::with_capacity(bm_len);
        for &chunk in data[pos..pos + bm_bytes].as_chunks::<8>().0 {
            label_bitmap.push(u64::from_be_bytes(chunk));
        }
        cursor.set_position((pos + bm_bytes) as u64);

        let labels_len = read_uvarint(&mut cursor)? as usize;
        if labels_len > (1 << 26) {
            return Err("domain: malformed succinct set".to_string());
        }
        let pos = cursor.position() as usize;
        if pos + labels_len > data.len() {
            return Err("EOF".to_string());
        }
        let labels = data[pos..pos + labels_len].to_vec();
        let consumed = pos + labels_len;

        let set = Self::from_owned_parts(leaves, label_bitmap, labels)?;
        Ok((set, consumed))
    }

    pub fn from_owned_parts(
        mut leaves: Vec<u64>,
        label_bitmap: Vec<u64>,
        labels: Vec<u8>,
    ) -> Result<Self, String> {
        let (ones_count, zeros_count) = count_label_bitmap(&label_bitmap);
        if ones_count != zeros_count + 1 || labels.len() != zeros_count {
            return Err("domain: malformed succinct set".to_string());
        }
        let leaves_word_count = (ones_count + 63) >> 6;
        if leaves.len() < leaves_word_count {
            leaves.resize(leaves_word_count, 0);
        }
        let (selects, ranks) = index_select32_r64(&label_bitmap);
        Ok(Self {
            storage: SuccinctStorage::Owned {
                leaves,
                label_bitmap,
                labels,
                ranks,
                selects,
            },
        })
    }

    /// Validates mmap slices identically to Go `newSuccinctSetFromMmap` and stores raw pointers.
    pub unsafe fn from_borrowed_mmap(raw: RawMmapSlices) -> Result<Self, String> {
        let leaves = if raw.leaves_ptr.is_null() || raw.leaves_len == 0 {
            &[]
        } else {
            std::slice::from_raw_parts(raw.leaves_ptr, raw.leaves_len)
        };
        let label_bitmap = if raw.bitmap_ptr.is_null() || raw.bitmap_len == 0 {
            &[]
        } else {
            std::slice::from_raw_parts(raw.bitmap_ptr, raw.bitmap_len)
        };
        let labels = if raw.labels_ptr.is_null() || raw.labels_len == 0 {
            &[]
        } else {
            std::slice::from_raw_parts(raw.labels_ptr, raw.labels_len)
        };
        let ranks = if raw.ranks_ptr.is_null() || raw.ranks_len == 0 {
            &[]
        } else {
            std::slice::from_raw_parts(raw.ranks_ptr, raw.ranks_len)
        };
        let selects = if raw.selects_ptr.is_null() || raw.selects_len == 0 {
            &[]
        } else {
            std::slice::from_raw_parts(raw.selects_ptr, raw.selects_len)
        };

        let (ones_count, zeros_count) = count_label_bitmap(label_bitmap);
        if ones_count != zeros_count + 1 || labels.len() != zeros_count {
            return Err("domain: malformed succinct set".to_string());
        }
        if leaves.len() < ((ones_count + 63) >> 6) {
            return Err("domain: malformed succinct set leaves".to_string());
        }
        if ranks.len() != label_bitmap.len() + 1 {
            return Err("domain: malformed succinct set ranks".to_string());
        }
        let mut rank = 0i32;
        for (i, &word) in label_bitmap.iter().enumerate() {
            if ranks[i] != rank {
                return Err("domain: malformed succinct set ranks".to_string());
            }
            rank += word.count_ones() as i32;
        }
        if ranks[label_bitmap.len()] != rank {
            return Err("domain: malformed succinct set ranks".to_string());
        }
        if selects.len() != ((ones_count + 31) >> 5) {
            return Err("domain: malformed succinct set selects".to_string());
        }
        let mut ith: isize = -1;
        for i in 0..(label_bitmap.len() << 6) {
            if (label_bitmap[i >> 6] & (1u64 << (i & 63))) == 0 {
                continue;
            }
            ith += 1;
            if (ith & 31) == 0 && selects[(ith >> 5) as usize] != (i as i32) {
                return Err("domain: malformed succinct set selects".to_string());
            }
        }

        Ok(Self {
            storage: SuccinctStorage::Borrowed {
                leaves_ptr: raw.leaves_ptr,
                leaves_len: raw.leaves_len,
                bitmap_ptr: raw.bitmap_ptr,
                bitmap_len: raw.bitmap_len,
                labels_ptr: raw.labels_ptr,
                labels_len: raw.labels_len,
                ranks_ptr: raw.ranks_ptr,
                ranks_len: raw.ranks_len,
                selects_ptr: raw.selects_ptr,
                selects_len: raw.selects_len,
            },
        })
    }

    #[inline]
    pub unsafe fn views(&self) -> SuccinctViews<'_> {
        match &self.storage {
            SuccinctStorage::Owned {
                leaves,
                label_bitmap,
                labels,
                ranks,
                selects,
            } => SuccinctViews {
                leaves,
                label_bitmap,
                labels,
                ranks,
                selects,
            },
            SuccinctStorage::Borrowed {
                leaves_ptr,
                leaves_len,
                bitmap_ptr,
                bitmap_len,
                labels_ptr,
                labels_len,
                ranks_ptr,
                ranks_len,
                selects_ptr,
                selects_len,
            } => SuccinctViews {
                leaves: if *leaves_len == 0 {
                    &[]
                } else {
                    std::slice::from_raw_parts(*leaves_ptr, *leaves_len)
                },
                label_bitmap: if *bitmap_len == 0 {
                    &[]
                } else {
                    std::slice::from_raw_parts(*bitmap_ptr, *bitmap_len)
                },
                labels: if *labels_len == 0 {
                    &[]
                } else {
                    std::slice::from_raw_parts(*labels_ptr, *labels_len)
                },
                ranks: if *ranks_len == 0 {
                    &[]
                } else {
                    std::slice::from_raw_parts(*ranks_ptr, *ranks_len)
                },
                selects: if *selects_len == 0 {
                    &[]
                } else {
                    std::slice::from_raw_parts(*selects_ptr, *selects_len)
                },
            },
        }
    }

    pub fn raw_mmap_slices(&self) -> RawMmapSlices {
        match &self.storage {
            SuccinctStorage::Owned {
                leaves,
                label_bitmap,
                labels,
                ranks,
                selects,
            } => RawMmapSlices {
                leaves_ptr: if leaves.is_empty() {
                    std::ptr::null()
                } else {
                    leaves.as_ptr()
                },
                leaves_len: leaves.len(),
                bitmap_ptr: if label_bitmap.is_empty() {
                    std::ptr::null()
                } else {
                    label_bitmap.as_ptr()
                },
                bitmap_len: label_bitmap.len(),
                labels_ptr: if labels.is_empty() {
                    std::ptr::null()
                } else {
                    labels.as_ptr()
                },
                labels_len: labels.len(),
                ranks_ptr: if ranks.is_empty() {
                    std::ptr::null()
                } else {
                    ranks.as_ptr()
                },
                ranks_len: ranks.len(),
                selects_ptr: if selects.is_empty() {
                    std::ptr::null()
                } else {
                    selects.as_ptr()
                },
                selects_len: selects.len(),
                is_borrowed: 0,
            },
            SuccinctStorage::Borrowed {
                leaves_ptr,
                leaves_len,
                bitmap_ptr,
                bitmap_len,
                labels_ptr,
                labels_len,
                ranks_ptr,
                ranks_len,
                selects_ptr,
                selects_len,
            } => RawMmapSlices {
                leaves_ptr: *leaves_ptr,
                leaves_len: *leaves_len,
                bitmap_ptr: *bitmap_ptr,
                bitmap_len: *bitmap_len,
                labels_ptr: *labels_ptr,
                labels_len: *labels_len,
                ranks_ptr: *ranks_ptr,
                ranks_len: *ranks_len,
                selects_ptr: *selects_ptr,
                selects_len: *selects_len,
                is_borrowed: 1,
            },
        }
    }

    pub unsafe fn write_varbin(&self) -> Vec<u8> {
        let v = self.views();
        let mut out =
            Vec::with_capacity(16 + v.leaves.len() * 8 + v.label_bitmap.len() * 8 + v.labels.len());
        out.push(0);
        write_uvarint(&mut out, v.leaves.len() as u64);
        for &w in v.leaves {
            out.extend_from_slice(&w.to_be_bytes());
        }
        write_uvarint(&mut out, v.label_bitmap.len() as u64);
        for &w in v.label_bitmap {
            out.extend_from_slice(&w.to_be_bytes());
        }
        write_uvarint(&mut out, v.labels.len() as u64);
        out.extend_from_slice(v.labels);
        out
    }

    pub unsafe fn keys(&self) -> Vec<Vec<u8>> {
        let v = self.views();
        let mut result = Vec::new();
        if v.label_bitmap.is_empty() {
            return result;
        }
        if !v.leaves.is_empty() && get_bit(v.leaves, 0) != 0 {
            result.push(Vec::new());
        }
        struct Frame {
            node_id: usize,
            bm_idx: usize,
        }
        let mut current_key = Vec::new();
        let mut stack = vec![Frame {
            node_id: 0,
            bm_idx: 0,
        }];
        while let Some(top) = stack.last() {
            let node_id = top.node_id;
            let bm_idx = top.bm_idx;
            if get_bit(v.label_bitmap, bm_idx) != 0 {
                stack.pop();
                if let Some(parent) = stack.last_mut() {
                    current_key.pop();
                    parent.bm_idx += 1;
                }
                continue;
            }
            current_key.push(v.labels[bm_idx - node_id]);
            let next_node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
            let next_bm_idx = (select_ith_one(
                v.label_bitmap,
                v.ranks,
                v.selects,
                (next_node_id as isize) - 1,
            ) + 1) as usize;
            if get_bit(v.leaves, next_node_id) != 0 {
                result.push(current_key.clone());
            }
            stack.push(Frame {
                node_id: next_node_id,
                bm_idx: next_bm_idx,
            });
        }
        result
    }
}

pub struct DomainMatcher {
    pub set: SuccinctSet,
}

impl DomainMatcher {
    pub fn new(domains: &[&[u8]], domain_suffix: &[&[u8]], generate_legacy: bool) -> Self {
        let mut seen = std::collections::HashSet::with_capacity(domains.len() + domain_suffix.len() * 2);
        let mut domain_list = Vec::with_capacity(domains.len() + domain_suffix.len() * 2);

        for &d in domain_suffix {
            if !seen.insert(d.to_vec()) {
                continue;
            }
            if !d.is_empty() && d[0] == b'.' {
                let mut prefixed = Vec::with_capacity(1 + d.len());
                prefixed.push(PREFIX_LABEL);
                prefixed.extend_from_slice(d);
                domain_list.push(reverse_domain_bytes(&prefixed));
            } else if generate_legacy {
                domain_list.push(reverse_domain_bytes(d));
                let mut suffix_domain = Vec::with_capacity(1 + d.len());
                suffix_domain.push(b'.');
                suffix_domain.extend_from_slice(d);
                if seen.insert(suffix_domain.clone()) {
                    let mut prefixed = Vec::with_capacity(1 + suffix_domain.len());
                    prefixed.push(PREFIX_LABEL);
                    prefixed.extend_from_slice(&suffix_domain);
                    domain_list.push(reverse_domain_bytes(&prefixed));
                }
            } else {
                let mut rooted = Vec::with_capacity(1 + d.len());
                rooted.push(ROOT_LABEL);
                rooted.extend_from_slice(d);
                domain_list.push(reverse_domain_bytes(&rooted));
            }
        }

        for &d in domains {
            if !seen.insert(d.to_vec()) {
                continue;
            }
            domain_list.push(reverse_domain_bytes(d));
        }

        domain_list.sort();
        domain_list.dedup();
        Self {
            set: SuccinctSet::build(&domain_list),
        }
    }

    pub unsafe fn match_domain(&self, domain: &[u8]) -> bool {
        if domain.is_ascii() && domain.len() <= 256 {
            let mut stack_buf = [0u8; 256];
            let l = domain.len();
            for (dst, &src) in stack_buf[..l].iter_mut().rev().zip(domain.iter()) {
                *dst = src;
            }
            return self.has(&stack_buf[..l]);
        }
        let rev = reverse_domain_bytes(domain);
        self.has(&rev)
    }

    unsafe fn has(&self, key: &[u8]) -> bool {
        let v = self.set.views();
        if v.label_bitmap.is_empty() {
            return false;
        }
        let mut node_id = 0usize;
        let mut bm_idx = 0usize;
        for &current_char in key {
            loop {
                if get_bit(v.label_bitmap, bm_idx) != 0 {
                    return false;
                }
                let next_label = v.labels[bm_idx - node_id];
                if next_label == PREFIX_LABEL {
                    return true;
                }
                if next_label == ROOT_LABEL {
                    let next_node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
                    let has_next = get_bit(v.leaves, next_node_id) != 0;
                    if current_char == b'.' && has_next {
                        return true;
                    }
                }
                if next_label == current_char {
                    break;
                }
                bm_idx += 1;
            }
            node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
            bm_idx = (select_ith_one(v.label_bitmap, v.ranks, v.selects, (node_id as isize) - 1)
                + 1) as usize;
        }
        if get_bit(v.leaves, node_id) != 0 {
            return true;
        }
        loop {
            if get_bit(v.label_bitmap, bm_idx) != 0 {
                return false;
            }
            let next_label = v.labels[bm_idx - node_id];
            if next_label == PREFIX_LABEL || next_label == ROOT_LABEL {
                return true;
            }
            bm_idx += 1;
        }
    }

    pub unsafe fn dump(&self) -> (Vec<Vec<u8>>, Vec<Vec<u8>>) {
        let mut domain_map = std::collections::BTreeSet::new();
        let mut prefix_map = std::collections::BTreeSet::new();
        let mut prefix_list = Vec::new();

        for raw_key in self.set.keys() {
            let key = reverse_domain_bytes(&raw_key);
            if key.is_empty() {
                domain_map.insert(key);
                continue;
            }
            match key[0] {
                PREFIX_LABEL => {
                    prefix_map.insert(key[1..].to_vec());
                }
                ROOT_LABEL => {
                    prefix_list.push(key[1..].to_vec());
                }
                _ => {
                    domain_map.insert(key);
                }
            }
        }

        for raw_prefix in prefix_map {
            if !raw_prefix.is_empty() && raw_prefix[0] == b'.' {
                let root_domain = &raw_prefix[1..];
                if domain_map.remove(root_domain) {
                    prefix_list.push(root_domain.to_vec());
                    continue;
                }
            }
            prefix_list.push(raw_prefix);
        }

        let domain_list: Vec<Vec<u8>> = domain_map.into_iter().collect();
        prefix_list.sort();
        (domain_list, prefix_list)
    }
}

pub struct AdGuardMatcher {
    pub set: SuccinctSet,
}

impl AdGuardMatcher {
    pub fn new(rule_lines: &[&[u8]]) -> Self {
        let mut rule_list = Vec::with_capacity(rule_lines.len());
        for &raw_line in rule_lines {
            let mut line = raw_line;
            let mut is_suffix = false;
            let mut has_start = false;
            let mut has_end = false;

            if line.starts_with(b"||") {
                line = &line[2..];
                is_suffix = true;
            } else if line.starts_with(b"|") {
                line = &line[1..];
                has_start = true;
            }
            if line.ends_with(b"^") {
                line = &line[..line.len() - 1];
                has_end = true;
            }

            let mut built = Vec::with_capacity(line.len() + 2);
            if is_suffix {
                built.push(ROOT_LABEL);
            } else if !has_start {
                built.push(PREFIX_LABEL);
            }
            built.extend_from_slice(line);
            if !has_end {
                // Strip at most ONE trailing '.', matching Go `strings.TrimSuffix(ruleLine, ".")`!
                if built.last() == Some(&b'.') {
                    built.pop();
                }
                built.push(SUFFIX_LABEL);
            }
            rule_list.push(reverse_domain_bytes(&built));
        }
        rule_list.sort();
        rule_list.dedup();
        Self {
            set: SuccinctSet::build(&rule_list),
        }
    }

    pub unsafe fn match_domain(&self, domain: &[u8]) -> bool {
        let v = self.set.views();
        if v.label_bitmap.is_empty() {
            return false;
        }
        let rev = reverse_domain_bytes(domain);
        if Self::has_with_depth(&v, &rev, 0, 0, 0) {
            return true;
        }
        let mut sub_start = 0usize;
        let mut scratch = Vec::with_capacity(1 + rev.len());
        loop {
            let slice = &rev[sub_start..];
            scratch.clear();
            scratch.push(SUFFIX_LABEL);
            scratch.extend_from_slice(slice);
            if Self::has_with_depth(&v, &scratch, 0, 0, 0) {
                return true;
            }
            match slice.iter().position(|&b| b == b'.') {
                Some(idx) => sub_start += idx + 1,
                None => return false,
            }
        }
    }

    unsafe fn has_with_depth(
        v: &SuccinctViews<'_>,
        key: &[u8],
        mut node_id: usize,
        mut bm_idx: usize,
        depth: usize,
    ) -> bool {
        const MAX_DEPTH: usize = 100;
        if depth > MAX_DEPTH {
            return false;
        }
        let key_len = key.len();
        for i in 0..key_len {
            let current_char = key[i];
            loop {
                if get_bit(v.label_bitmap, bm_idx) != 0 {
                    return false;
                }
                let next_label = v.labels[bm_idx - node_id];
                if next_label == PREFIX_LABEL {
                    return true;
                }
                if next_label == ROOT_LABEL {
                    let next_node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
                    let has_next = get_bit(v.leaves, next_node_id) != 0;
                    if current_char == b'.' && has_next {
                        return true;
                    }
                }
                if next_label == current_char {
                    break;
                }
                if next_label == ANY_LABEL || next_label == SUFFIX_LABEL {
                    let next_node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
                    let next_bm_idx = (select_ith_one(
                        v.label_bitmap,
                        v.ranks,
                        v.selects,
                        (next_node_id as isize) - 1,
                    ) + 1) as usize;
                    if Self::has_with_depth(v, &key[i..], next_node_id, next_bm_idx, depth + 1) {
                        return true;
                    }
                    for j in (i + 1)..=key_len {
                        if Self::has_with_depth(v, &key[j..], next_node_id, next_bm_idx, depth + 1)
                        {
                            return true;
                        }
                    }
                }
                bm_idx += 1;
            }
            node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
            bm_idx = (select_ith_one(v.label_bitmap, v.ranks, v.selects, (node_id as isize) - 1)
                + 1) as usize;
        }
        if get_bit(v.leaves, node_id) != 0 {
            return true;
        }
        loop {
            if get_bit(v.label_bitmap, bm_idx) != 0 {
                return false;
            }
            let next_label = v.labels[bm_idx - node_id];
            if next_label == PREFIX_LABEL || next_label == ROOT_LABEL || next_label == SUFFIX_LABEL
            {
                return true;
            }
            if next_label == ANY_LABEL {
                let next_node_id = count_zeros(v.label_bitmap, v.ranks, bm_idx + 1);
                let next_bm_idx = (select_ith_one(
                    v.label_bitmap,
                    v.ranks,
                    v.selects,
                    (next_node_id as isize) - 1,
                ) + 1) as usize;
                return Self::has_with_depth(v, &[], next_node_id, next_bm_idx, depth + 1);
            }
            bm_idx += 1;
        }
    }

    pub unsafe fn dump(&self) -> Vec<Vec<u8>> {
        let mut rule_lines = Vec::new();
        for raw_key in self.set.keys() {
            let mut key = reverse_domain_bytes(&raw_key);
            if key.is_empty() {
                rule_lines.push(key);
                continue;
            }
            let mut is_suffix = false;
            let mut has_start = false;
            let mut has_end = false;
            match key[0] {
                PREFIX_LABEL => {
                    key.remove(0);
                }
                ROOT_LABEL => {
                    key.remove(0);
                    is_suffix = true;
                }
                _ => {
                    has_start = true;
                }
            }
            if key.last() == Some(&SUFFIX_LABEL) {
                key.pop();
            } else {
                has_end = true;
            }
            let mut out = Vec::with_capacity(key.len() + 3);
            if is_suffix {
                out.extend_from_slice(b"||");
            } else if has_start {
                out.push(b'|');
            }
            out.extend_from_slice(&key);
            if has_end {
                out.push(b'^');
            }
            rule_lines.push(out);
        }
        rule_lines
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_domain_and_adguard_matcher_equivalence() {
        let m = DomainMatcher::new(
            &[b"example.com", b"sub.test.io"],
            &[b"org", b".cn"],
            false,
        );
        unsafe {
            assert!(m.match_domain(b"example.com"));
            assert!(!m.match_domain(b"a.example.com"));
            assert!(m.match_domain(b"org"));
            assert!(m.match_domain(b"www.example.org"));
            assert!(m.match_domain(b"foo.cn"));
            assert!(!m.match_domain(b"cn"));

            let wire = m.set.write_varbin();
            let (restored_set, consumed) = SuccinctSet::from_varbin_bytes(&wire).unwrap();
            assert_eq!(consumed, wire.len());
            let restored = DomainMatcher { set: restored_set };
            assert_eq!(m.dump(), restored.dump());
        }

        let ag = AdGuardMatcher::new(&[b"||ads.example.net^", b"|http*", b"tracker."]);
        unsafe {
            assert!(ag.match_domain(b"ads.example.net"));
            assert!(ag.match_domain(b"sub.ads.example.net"));
            assert!(!ag.match_domain(b"example.net"));
            assert!(ag.match_domain(b"http-api.com"));
            assert!(ag.match_domain(b"mytracker.org"));
            assert_eq!(ag.dump().len(), 3);
        }
    }
}
