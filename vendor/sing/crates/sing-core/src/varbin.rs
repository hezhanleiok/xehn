//! Variable-length integer and typed binary slice codecs (`common/varbin` & `common/rw` parity).

use std::io::{self, Read, Write};

pub const MAX_VARINT_LEN64: usize = 10;
pub const MAX_SLICE_ITEMS: u64 = 1 << 20;
pub const MAX_STRING_BYTES: u64 = 1 << 24;

pub fn read_uvarint<R: Read>(reader: &mut R) -> io::Result<u64> {
    let mut x = 0u64;
    let mut s = 0u32;
    let mut byte = [0u8; 1];
    for i in 0..MAX_VARINT_LEN64 {
        reader.read_exact(&mut byte)?;
        let b = byte[0];
        if b < 0x80 {
            if i == MAX_VARINT_LEN64 - 1 && b > 1 {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "uvarint overflow",
                ));
            }
            return Ok(x | ((b as u64) << s));
        }
        x |= ((b & 0x7f) as u64) << s;
        s += 7;
    }
    Err(io::Error::new(
        io::ErrorKind::InvalidData,
        "uvarint overflow",
    ))
}

pub fn write_uvarint<W: Write>(writer: &mut W, mut x: u64) -> io::Result<usize> {
    let mut buf = [0u8; MAX_VARINT_LEN64];
    let mut i = 0usize;
    while x >= 0x80 {
        buf[i] = (x as u8) | 0x80;
        x >>= 7;
        i += 1;
    }
    buf[i] = x as u8;
    i += 1;
    writer.write_all(&buf[..i])?;
    Ok(i)
}

#[inline]
pub fn uvarint_len(mut x: u64) -> usize {
    let mut n = 1usize;
    while x >= 0x80 {
        x >>= 7;
        n += 1;
    }
    n
}

pub fn read_varint<R: Read>(reader: &mut R) -> io::Result<i64> {
    let ux = read_uvarint(reader)?;
    let mut x = (ux >> 1) as i64;
    if (ux & 1) != 0 {
        x = !x;
    }
    Ok(x)
}

pub fn write_varint<W: Write>(writer: &mut W, x: i64) -> io::Result<usize> {
    let mut ux = (x as u64) << 1;
    if x < 0 {
        ux = !ux;
    }
    write_uvarint(writer, ux)
}

pub fn read_varbin_string<R: Read>(reader: &mut R) -> io::Result<String> {
    let len = read_uvarint(reader)?;
    if len > MAX_STRING_BYTES {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("varbin string too long: {len}"),
        ));
    }
    if len == 0 {
        return Ok(String::new());
    }
    let mut bytes = vec![0u8; len as usize];
    reader.read_exact(&mut bytes)?;
    String::from_utf8(bytes).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
}

pub fn write_varbin_string<W: Write>(writer: &mut W, s: &str) -> io::Result<()> {
    write_uvarint(writer, s.len() as u64)?;
    writer.write_all(s.as_bytes())
}

pub fn read_varbin_strings<R: Read>(reader: &mut R) -> io::Result<Vec<String>> {
    let count = read_uvarint(reader)?;
    if count > MAX_SLICE_ITEMS {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("too many varbin strings: {count}"),
        ));
    }
    let mut out = Vec::with_capacity((count as usize).min(4096));
    for _ in 0..count {
        out.push(read_varbin_string(reader)?);
    }
    Ok(out)
}

pub fn write_varbin_strings<W: Write>(writer: &mut W, items: &[String]) -> io::Result<()> {
    write_uvarint(writer, items.len() as u64)?;
    for item in items {
        write_varbin_string(writer, item)?;
    }
    Ok(())
}
