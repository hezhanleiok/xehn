//! Headroom-aware packet and stream buffer (`common/buf` parity + runtime low-memory mode).

use std::io::{self, Read, Write};
use std::ops::{Deref, DerefMut};
use std::sync::atomic::{AtomicBool, Ordering};

use bytes::{Bytes, BytesMut};
use rand::RngCore;

/// Standard stream buffer size (32 KiB) in normal mode.
pub const BUFFER_SIZE: usize = 32 * 1024;
/// Low-memory stream buffer size (4 KiB), matching Hiddify runtime low-memory relay (`9dcb251`).
pub const LOW_MEMORY_BUFFER_SIZE: usize = 4 * 1024;
/// Standard UDP packet buffer size (64 KiB - 1).
pub const UDP_BUFFER_SIZE: usize = 65535;
/// Low-memory UDP packet buffer size (16 KiB).
pub const LOW_MEMORY_UDP_BUFFER_SIZE: usize = 16 * 1024;

static LOW_MEMORY_ENABLED: AtomicBool = AtomicBool::new(false);

/// Enables or disables runtime low-memory buffer sizing globally (`common.SetLowMemory`).
#[inline]
pub fn set_low_memory(enabled: bool) {
    LOW_MEMORY_ENABLED.store(enabled, Ordering::Release);
}

/// Returns whether runtime low-memory mode is currently active (`common.LowMemory`).
#[inline]
pub fn is_low_memory() -> bool {
    LOW_MEMORY_ENABLED.load(Ordering::Acquire)
}

/// Returns the active stream relay buffer size based on runtime low-memory state.
#[inline]
pub fn preferred_stream_buffer_size() -> usize {
    if is_low_memory() {
        LOW_MEMORY_BUFFER_SIZE
    } else {
        BUFFER_SIZE
    }
}

/// Returns the active UDP packet buffer size based on runtime low-memory state.
#[inline]
pub fn preferred_udp_buffer_size() -> usize {
    if is_low_memory() {
        LOW_MEMORY_UDP_BUFFER_SIZE
    } else {
        UDP_BUFFER_SIZE
    }
}

/// Zero-copy slice window buffer supporting both front header prepending (`extend_header`)
/// and rear trailer reservation (`reserve` / `over_cap`), matching `sing/common/buf.Buffer`,
/// `sing-tun::PacketBuf`, and `sing-openvpn::Buffer`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PacketBuf {
    data: Vec<u8>,
    start: usize,
    end: usize,
    capacity: usize,
}

impl Default for PacketBuf {
    fn default() -> Self {
        Self::empty()
    }
}

impl PacketBuf {
    /// Creates an empty zero-capacity buffer.
    #[inline]
    pub const fn empty() -> Self {
        Self {
            data: Vec::new(),
            start: 0,
            end: 0,
            capacity: 0,
        }
    }

    /// Allocates a stream-sized buffer (`preferred_stream_buffer_size()`).
    #[inline]
    pub fn new_stream() -> Self {
        Self::with_size(preferred_stream_buffer_size())
    }

    /// Allocates a UDP-packet-sized buffer (`preferred_udp_buffer_size()`).
    #[inline]
    pub fn new_packet() -> Self {
        Self::with_size(preferred_udp_buffer_size())
    }

    /// Allocates a zero-initialized buffer of `size` bytes with `start = 0, end = 0`.
    #[inline]
    pub fn with_size(size: usize) -> Self {
        Self {
            data: vec![0u8; size],
            start: 0,
            end: 0,
            capacity: size,
        }
    }

    /// Allocates a buffer with `front_headroom`, `payload_cap`, and `rear_headroom`,
    /// positioning `start = end = front_headroom` and `capacity = front_headroom + payload_cap`.
    #[inline]
    pub fn with_headroom(front_headroom: usize, payload_cap: usize, rear_headroom: usize) -> Self {
        let raw_len = front_headroom + payload_cap + rear_headroom;
        Self {
            data: vec![0u8; raw_len],
            start: front_headroom,
            end: front_headroom,
            capacity: front_headroom + payload_cap,
        }
    }

    /// Copies `payload` into a buffer with `front_headroom` and `rear_headroom`.
    #[inline]
    pub fn from_slice_with_headroom(
        front_headroom: usize,
        payload: &[u8],
        rear_headroom: usize,
    ) -> Self {
        let raw_len = front_headroom + payload.len() + rear_headroom;
        let mut data = vec![0u8; raw_len];
        let end = front_headroom + payload.len();
        data[front_headroom..end].copy_from_slice(payload);
        Self {
            data,
            start: front_headroom,
            end,
            capacity: end,
        }
    }

    /// Wraps an owned `Vec<u8>` as a full payload (`start = 0, end = len`).
    #[inline]
    pub fn from_vec(data: Vec<u8>) -> Self {
        let len = data.len();
        Self {
            data,
            start: 0,
            end: len,
            capacity: len,
        }
    }

    /// Wraps an owned `Vec<u8>` as empty writable storage (`start = 0, end = 0, capacity = data.len()`).
    #[inline]
    pub fn with_backing(data: Vec<u8>) -> Self {
        let capacity = data.len();
        Self {
            data,
            start: 0,
            end: 0,
            capacity,
        }
    }

    #[inline]
    pub fn start(&self) -> usize {
        self.start
    }

    #[inline]
    pub fn end(&self) -> usize {
        self.end
    }

    #[inline]
    pub fn len(&self) -> usize {
        self.end - self.start
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.end == self.start
    }

    #[inline]
    pub fn is_full(&self) -> bool {
        self.end >= self.capacity
    }

    #[inline]
    pub fn cap(&self) -> usize {
        self.capacity
    }

    #[inline]
    pub fn raw_cap(&self) -> usize {
        self.data.len()
    }

    #[inline]
    pub fn front_headroom(&self) -> usize {
        self.start
    }

    #[inline]
    pub fn free_len(&self) -> usize {
        self.capacity.saturating_sub(self.end)
    }

    #[inline]
    pub fn rear_reserved(&self) -> usize {
        self.data.len().saturating_sub(self.capacity)
    }

    #[inline]
    pub fn as_slice(&self) -> &[u8] {
        &self.data[self.start..self.end]
    }

    #[inline]
    pub fn bytes(&self) -> &[u8] {
        &self.data[self.start..self.end]
    }

    #[inline]
    pub fn bytes_mut(&mut self) -> &mut [u8] {
        &mut self.data[self.start..self.end]
    }

    #[inline]
    pub fn free_bytes_mut(&mut self) -> &mut [u8] {
        &mut self.data[self.end..self.capacity]
    }

    /// Prepends `n` bytes into front headroom and returns a mutable slice to the new header region.
    #[inline]
    pub fn extend_header(&mut self, n: usize) -> &mut [u8] {
        assert!(
            self.start >= n,
            "buffer front headroom overflow: start {}, need {}",
            self.start,
            n
        );
        self.start -= n;
        &mut self.data[self.start..self.start + n]
    }

    /// Appends `n` uninitialized/zeroed bytes at the tail within `capacity`.
    #[inline]
    pub fn extend(&mut self, n: usize) -> &mut [u8] {
        let new_end = self.end + n;
        assert!(
            new_end <= self.capacity,
            "buffer tail overflow: capacity {}, end {}, need {}",
            self.capacity,
            self.end,
            n
        );
        let old_end = self.end;
        self.end = new_end;
        &mut self.data[old_end..new_end]
    }

    /// Appends `data`, growing the backing `Vec` if needed when used as dynamic builder.
    #[inline]
    pub fn put_slice(&mut self, src: &[u8]) {
        if self.end + src.len() > self.capacity {
            let extra = (self.end + src.len()) - self.capacity;
            let rear = self.rear_reserved();
            self.data.resize(self.data.len() + extra, 0);
            self.capacity = self.data.len() - rear;
        }
        self.data[self.end..self.end + src.len()].copy_from_slice(src);
        self.end += src.len();
    }

    /// Writes `n` cryptographically random bytes at the tail.
    pub fn write_random(&mut self, n: usize) -> &mut [u8] {
        let slice = self.extend(n);
        rand::thread_rng().fill_bytes(slice);
        slice
    }

    /// Advances `start` forward by `n` bytes, clamping `end` if `start > end`.
    #[inline]
    pub fn advance(&mut self, n: usize) {
        self.start = (self.start + n).min(self.capacity);
        if self.end < self.start {
            self.end = self.start;
        }
    }

    /// Marks `n` bytes newly written into `free_bytes_mut()` as initialized payload.
    #[inline]
    pub fn advance_end(&mut self, n: usize) {
        assert!(
            self.end + n <= self.capacity,
            "advance_end overflow: end {}, n {}, capacity {}",
            self.end,
            n,
            self.capacity
        );
        self.end += n;
    }

    /// Truncates active payload length to `len` bytes from `start`.
    #[inline]
    pub fn truncate(&mut self, len: usize) {
        let new_end = self.start + len;
        assert!(new_end <= self.capacity, "truncate exceeds capacity");
        self.end = new_end;
    }

    /// Resets `start = start_offset` and `end = start_offset + len`.
    #[inline]
    pub fn resize_window(&mut self, start_offset: usize, len: usize) {
        assert!(
            start_offset + len <= self.data.len(),
            "resize_window out of bounds"
        );
        self.start = start_offset;
        self.end = start_offset + len;
    }

    /// Reserves `n` bytes at the rear so `free_bytes_mut()` stops early (`buf.Reserve`).
    #[inline]
    pub fn reserve_rear(&mut self, n: usize) {
        assert!(
            n <= self.capacity && self.capacity - n >= self.end,
            "reserve_rear overflow"
        );
        self.capacity -= n;
    }

    /// Reclaims `n` previously reserved rear bytes (`buf.OverCap`).
    #[inline]
    pub fn over_cap(&mut self, n: usize) {
        assert!(
            self.capacity + n <= self.data.len(),
            "over_cap exceeds raw backing length"
        );
        self.capacity += n;
    }

    /// Resets window to empty (`start = 0, end = 0, capacity = raw_cap()`).
    #[inline]
    pub fn reset(&mut self) {
        self.start = 0;
        self.end = 0;
        self.capacity = self.data.len();
    }

    /// Resets window to empty with `front_headroom` offset.
    #[inline]
    pub fn reset_with_headroom(&mut self, front_headroom: usize, rear_headroom: usize) {
        assert!(front_headroom + rear_headroom <= self.data.len());
        self.start = front_headroom;
        self.end = front_headroom;
        self.capacity = self.data.len() - rear_headroom;
    }

    /// Ensures the packet has at least `front` and `rear` headroom, reallocating only if needed.
    pub fn ensure_headroom(&mut self, front: usize, rear: usize) {
        if self.start >= front && self.data.len() - self.end >= rear {
            return;
        }
        let next = Self::from_slice_with_headroom(front, self.as_slice(), rear);
        *self = next;
    }

    /// Consumes the buffer and returns the active payload as a compact `Vec<u8>`.
    pub fn into_vec(mut self) -> Vec<u8> {
        if self.start == 0 && self.end == self.data.len() {
            return self.data;
        }
        let len = self.len();
        self.data.copy_within(self.start..self.end, 0);
        self.data.truncate(len);
        self.data
    }

    #[inline]
    pub fn to_bytes(&self) -> Bytes {
        Bytes::copy_from_slice(self.as_slice())
    }

    #[inline]
    pub fn to_bytes_mut(&self) -> BytesMut {
        BytesMut::from(self.as_slice())
    }
}

impl Deref for PacketBuf {
    type Target = [u8];

    #[inline]
    fn deref(&self) -> &Self::Target {
        self.bytes()
    }
}

impl DerefMut for PacketBuf {
    #[inline]
    fn deref_mut(&mut self) -> &mut Self::Target {
        self.bytes_mut()
    }
}

impl From<Vec<u8>> for PacketBuf {
    #[inline]
    fn from(v: Vec<u8>) -> Self {
        Self::from_vec(v)
    }
}

impl From<&[u8]> for PacketBuf {
    #[inline]
    fn from(s: &[u8]) -> Self {
        Self::from_vec(s.to_vec())
    }
}

impl Read for PacketBuf {
    fn read(&mut self, dst: &mut [u8]) -> io::Result<usize> {
        if self.is_empty() {
            return Ok(0);
        }
        let n = dst.len().min(self.len());
        dst[..n].copy_from_slice(&self.data[self.start..self.start + n]);
        self.start += n;
        Ok(n)
    }
}

impl Write for PacketBuf {
    fn write(&mut self, src: &[u8]) -> io::Result<usize> {
        if src.is_empty() {
            return Ok(0);
        }
        if self.is_full() {
            return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
        }
        let n = src.len().min(self.free_len());
        self.data[self.end..self.end + n].copy_from_slice(&src[..n]);
        self.end += n;
        Ok(n)
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

/// Alias matching Go `buf.Buffer`.
pub type Buffer = PacketBuf;
