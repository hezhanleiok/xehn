//! Android Binary XML v0 (`ABX\x00`) streaming token reader (`common/abx` parity + Hiddify `9faf3c2`).

use std::io::{self, Cursor, Read};

use base64::Engine;

pub const ABX_MAGIC_V0: [u8; 4] = *b"ABX\x00";

const START_DOCUMENT: u8 = 0;
const END_DOCUMENT: u8 = 1;
const START_TAG: u8 = 2;
const END_TAG: u8 = 3;
const TEXT: u8 = 4;
const CDSECT: u8 = 5;
const ENTITY_REF: u8 = 6;
const IGNORABLE_WHITESPACE: u8 = 7;
const PROCESSING_INSTRUCTION: u8 = 8;
const COMMENT: u8 = 9;
const DOCDECL: u8 = 10;
const ATTRIBUTE: u8 = 15;

const TYPE_NULL: u8 = 1 << 4;
const TYPE_STRING: u8 = 2 << 4;
const TYPE_STRING_INTERNED: u8 = 3 << 4;
const TYPE_BYTES_HEX: u8 = 4 << 4;
const TYPE_BYTES_BASE64: u8 = 5 << 4;
const TYPE_INT: u8 = 6 << 4;
const TYPE_INT_HEX: u8 = 7 << 4;
const TYPE_LONG: u8 = 8 << 4;
const TYPE_LONG_HEX: u8 = 9 << 4;
const TYPE_FLOAT: u8 = 10 << 4;
const TYPE_DOUBLE: u8 = 11 << 4;
const TYPE_BOOLEAN_TRUE: u8 = 12 << 4;
const TYPE_BOOLEAN_FALSE: u8 = 13 << 4;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AbxAttribute {
    pub name: String,
    pub value: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AbxToken {
    StartDocument,
    StartElement {
        name: String,
        attributes: Vec<AbxAttribute>,
    },
    EndElement {
        name: String,
    },
    Text(String),
    CData(String),
    Comment(String),
    Ignored,
}

/// Streaming Android Binary XML v0 reader (`abx.NewReader`).
pub struct AbxReader<'a> {
    cursor: Cursor<&'a [u8]>,
    string_refs: Vec<String>,
}

impl<'a> AbxReader<'a> {
    pub fn new(content: &'a [u8]) -> Option<Self> {
        if content.len() < 4 || content[..4] != ABX_MAGIC_V0 {
            return None;
        }
        Some(Self {
            cursor: Cursor::new(&content[4..]),
            string_refs: Vec::new(),
        })
    }

    /// Reads the next XML token, returning `Ok(None)` cleanly at `EndDocument` or clean EOF,
    /// and returning `Err(UnexpectedEof)` on truncated mid-record input (`9faf3c2`).
    pub fn next_token(&mut self) -> io::Result<Option<AbxToken>> {
        let mut ev = [0u8; 1];
        if self.cursor.read(&mut ev)? == 0 {
            return Ok(None);
        }
        let token_type = ev[0] & 0x0f;
        let event_type = ev[0] & 0xf0;
        match token_type {
            START_DOCUMENT => Ok(Some(AbxToken::StartDocument)),
            END_DOCUMENT => Ok(None),
            START_TAG => {
                let name = self.read_interned_utf()?;
                let attributes = self.read_attributes()?;
                Ok(Some(AbxToken::StartElement { name, attributes }))
            }
            END_TAG => {
                let name = self.read_interned_utf()?;
                Ok(Some(AbxToken::EndElement { name }))
            }
            TEXT => Ok(Some(AbxToken::Text(self.read_utf()?))),
            CDSECT => Ok(Some(AbxToken::CData(self.read_utf()?))),
            COMMENT => Ok(Some(AbxToken::Comment(self.read_utf()?))),
            PROCESSING_INSTRUCTION | DOCDECL | IGNORABLE_WHITESPACE | ENTITY_REF => {
                let _ = self.read_utf()?;
                Ok(Some(AbxToken::Ignored))
            }
            ATTRIBUTE => {
                let _ = self.read_attribute_body(event_type)?;
                Ok(Some(AbxToken::Ignored))
            }
            _ => Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("unknown ABX token type {token_type} with event {event_type}"),
            )),
        }
    }

    fn read_attributes(&mut self) -> io::Result<Vec<AbxAttribute>> {
        let mut attrs = Vec::new();
        loop {
            let pos = self.cursor.position();
            let mut ev = [0u8; 1];
            if self.cursor.read(&mut ev)? == 0 {
                break;
            }
            let token_type = ev[0] & 0x0f;
            let event_type = ev[0] & 0xf0;
            if token_type != ATTRIBUTE {
                self.cursor.set_position(pos);
                break;
            }
            attrs.push(self.read_attribute_body(event_type)?);
        }
        Ok(attrs)
    }

    fn read_attribute_body(&mut self, event_type: u8) -> io::Result<AbxAttribute> {
        let name = self.read_interned_utf()?;
        let value = match event_type {
            TYPE_NULL => String::new(),
            TYPE_BOOLEAN_TRUE => "true".to_string(),
            TYPE_BOOLEAN_FALSE => "false".to_string(),
            TYPE_STRING => self.read_utf()?,
            TYPE_STRING_INTERNED => self.read_interned_utf()?,
            TYPE_BYTES_HEX => hex::encode(self.read_bytes()?),
            TYPE_BYTES_BASE64 => {
                base64::engine::general_purpose::STANDARD.encode(self.read_bytes()?)
            }
            TYPE_INT => {
                let mut b = [0u8; 4];
                self.cursor.read_exact(&mut b)?;
                i32::from_be_bytes(b).to_string()
            }
            TYPE_INT_HEX => {
                let mut b = [0u8; 4];
                self.cursor.read_exact(&mut b)?;
                format!("0x{:x}", i32::from_be_bytes(b))
            }
            TYPE_LONG => {
                let mut b = [0u8; 8];
                self.cursor.read_exact(&mut b)?;
                i64::from_be_bytes(b).to_string()
            }
            TYPE_LONG_HEX => {
                let mut b = [0u8; 8];
                self.cursor.read_exact(&mut b)?;
                format!("0x{:x}", i64::from_be_bytes(b))
            }
            TYPE_FLOAT => {
                let mut b = [0u8; 4];
                self.cursor.read_exact(&mut b)?;
                f32::from_be_bytes(b).to_string()
            }
            TYPE_DOUBLE => {
                let mut b = [0u8; 8];
                self.cursor.read_exact(&mut b)?;
                f64::from_be_bytes(b).to_string()
            }
            _ => {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!("unexpected ABX attribute type: {event_type}"),
                ))
            }
        };
        Ok(AbxAttribute { name, value })
    }

    fn read_u16(&mut self) -> io::Result<u16> {
        let mut b = [0u8; 2];
        self.cursor.read_exact(&mut b)?;
        Ok(u16::from_be_bytes(b))
    }

    fn read_interned_utf(&mut self) -> io::Result<String> {
        let reference = self.read_u16()?;
        if reference == u16::MAX {
            let s = self.read_utf()?;
            if self.string_refs.len() < u16::MAX as usize {
                self.string_refs.push(s.clone());
            }
            return Ok(s);
        }
        self.string_refs
            .get(reference as usize)
            .cloned()
            .ok_or_else(|| {
                io::Error::new(
                    io::ErrorKind::InvalidData,
                    format!("invalid ABX interned string reference: {reference}"),
                )
            })
    }

    fn read_utf(&mut self) -> io::Result<String> {
        let bytes = self.read_bytes()?;
        String::from_utf8(bytes).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
    }

    fn read_bytes(&mut self) -> io::Result<Vec<u8>> {
        let len = self.read_u16()? as usize;
        let mut buf = vec![0u8; len];
        self.cursor.read_exact(&mut buf)?;
        Ok(buf)
    }
}
