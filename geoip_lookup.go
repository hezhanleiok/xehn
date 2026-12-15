package main

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/xhwarp/warp-client/internal/core"
)

// Minimal read-only MaxMind MMDB reader for MetaCubeX geoip.metadb so exit IPs
// returned by IP-only probes (or Psiphon tunnels) always resolve to an ISO
// alpha-2 country code offline without waiting on external GeoIP HTTP APIs.

var mmdbMarker = []byte("\xab\xcd\xefMaxMind.com")

type mmdbDB struct {
	data       []byte
	nodeCount  int
	recordSize int
	nodeBytes  int
	dataStart  int
	ipVersion  int
	ipv4Start  int
}

var mmdbCache struct {
	mu   sync.Mutex
	key  string
	db   *mmdbDB
	none bool
}

func openMMDB(path string) (*mmdbDB, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseMMDB(raw)
}

func parseMMDB(raw []byte) (*mmdbDB, error) {
	scanStart := len(raw) - 128*1024
	if scanStart < 0 {
		scanStart = 0
	}
	rel := bytes.LastIndex(raw[scanStart:], mmdbMarker)
	if rel < 0 {
		return nil, os.ErrInvalid
	}
	metaOff := scanStart + rel + len(mmdbMarker)
	db := &mmdbDB{data: raw}
	val, _, err := db.decodeAt(raw, metaOff, 0)
	if err != nil {
		return nil, err
	}
	meta, ok := val.(map[string]any)
	if !ok {
		return nil, os.ErrInvalid
	}
	db.nodeCount = asInt(meta["node_count"])
	db.recordSize = asInt(meta["record_size"])
	db.ipVersion = asInt(meta["ip_version"])
	if db.nodeCount <= 0 || (db.recordSize != 24 && db.recordSize != 28 && db.recordSize != 32) {
		return nil, os.ErrInvalid
	}
	db.nodeBytes = db.recordSize / 4
	treeSize := db.nodeCount * db.nodeBytes
	db.dataStart = treeSize + 16
	if db.dataStart > len(raw) {
		return nil, os.ErrInvalid
	}
	if db.ipVersion == 6 {
		// Descend 96 zero bits to locate the IPv4 subtree root (standard MMDB).
		node := 0
		for i := 0; i < 96 && node < db.nodeCount; i++ {
			node = db.readNode(node, 0)
		}
		db.ipv4Start = node
	}
	return db, nil
}

func asInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case uint64:
		return int(x)
	default:
		return 0
	}
}

func (db *mmdbDB) readNode(node, bit int) int {
	off := node * db.nodeBytes
	if off+db.nodeBytes > db.nodeCount*db.nodeBytes {
		return db.nodeCount
	}
	b := db.data[off : off+db.nodeBytes]
	switch db.recordSize {
	case 24:
		if bit == 0 {
			return int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		}
		return int(b[3])<<16 | int(b[4])<<8 | int(b[5])
	case 28:
		if bit == 0 {
			return int(b[3]>>4)<<24 | int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		}
		return int(b[3]&0x0f)<<24 | int(b[4])<<16 | int(b[5])<<8 | int(b[6])
	case 32:
		if bit == 0 {
			return int(binary.BigEndian.Uint32(b[0:4]))
		}
		return int(binary.BigEndian.Uint32(b[4:8]))
	default:
		return db.nodeCount
	}
}

func (db *mmdbDB) lookupCountry(ipStr string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return ""
	}
	addr = addr.Unmap()
	var (
		ipBytes []byte
		node    int
	)
	if addr.Is4() {
		a4 := addr.As4()
		ipBytes = a4[:]
		node = db.ipv4Start
	} else {
		if db.ipVersion == 4 {
			return ""
		}
		a16 := addr.As16()
		ipBytes = a16[:]
		node = 0
	}
	bits := len(ipBytes) * 8
	for i := 0; i < bits; i++ {
		if node >= db.nodeCount {
			break
		}
		bit := int((ipBytes[i>>3] >> (7 - (i & 7))) & 1)
		node = db.readNode(node, bit)
	}
	if node <= db.nodeCount {
		return ""
	}
	resolved := (node - db.nodeCount) - 16
	if resolved < 0 || db.dataStart+resolved >= len(db.data) {
		return ""
	}
	val, _, err := db.decodeAt(db.data, db.dataStart+resolved, db.dataStart)
	if err != nil {
		return ""
	}
	return extractISOFromRecord(val)
}

func extractISOFromRecord(v any) string {
	switch x := v.(type) {
	case string:
		return normalizeCountryCode(x)
	case []any:
		for _, item := range x {
			if cc := extractISOFromRecord(item); cc != "" {
				return cc
			}
		}
	case map[string]any:
		if iso, ok := x["iso_code"].(string); ok {
			if cc := normalizeCountryCode(iso); cc != "" {
				return cc
			}
		}
		for _, key := range []string{"country", "registered_country", "represented_country"} {
			if sub, ok := x[key]; ok {
				if cc := extractISOFromRecord(sub); cc != "" {
					return cc
				}
			}
		}
	}
	return ""
}

func normalizeCountryCode(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' {
		if s == "ZZ" || s == "XX" {
			return ""
		}
		return s
	}
	return ""
}

func (db *mmdbDB) decodeAt(buf []byte, off, dataBase int) (any, int, error) {
	if off < 0 || off >= len(buf) {
		return nil, off, os.ErrInvalid
	}
	ctrl := buf[off]
	off++
	typ := int(ctrl >> 5)
	if typ == 0 {
		// Extended type
		if off >= len(buf) {
			return nil, off, os.ErrInvalid
		}
		typ = int(buf[off]) + 7
		off++
	}
	if typ == 1 {
		// Pointer
		if off > len(buf) {
			return nil, off, os.ErrInvalid
		}
		ptrSize := int((ctrl >> 3) & 0x3)
		if off+ptrSize+1 > len(buf) {
			return nil, off, os.ErrInvalid
		}
		valBits := uint32(ctrl & 0x7)
		var ptr int
		switch ptrSize {
		case 0:
			ptr = int(valBits<<8|uint32(buf[off])) + dataBase
			off++
		case 1:
			ptr = int(valBits<<16|uint32(buf[off])<<8|uint32(buf[off+1])) + 2048 + dataBase
			off += 2
		case 2:
			ptr = int(valBits<<24|uint32(buf[off])<<16|uint32(buf[off+1])<<8|uint32(buf[off+2])) + 526336 + dataBase
			off += 3
		case 3:
			ptr = int(binary.BigEndian.Uint32(buf[off:off+4])) + dataBase
			off += 4
		}
		v, _, err := db.decodeAt(buf, ptr, dataBase)
		return v, off, err
	}

	size := int(ctrl & 0x1f)
	switch size {
	case 29:
		if off >= len(buf) {
			return nil, off, os.ErrInvalid
		}
		size = 29 + int(buf[off])
		off++
	case 30:
		if off+2 > len(buf) {
			return nil, off, os.ErrInvalid
		}
		size = 285 + int(binary.BigEndian.Uint16(buf[off:off+2]))
		off += 2
	case 31:
		if off+3 > len(buf) {
			return nil, off, os.ErrInvalid
		}
		size = 65821 + (int(buf[off])<<16 | int(buf[off+1])<<8 | int(buf[off+2]))
		off += 3
	}

	switch typ {
	case 2: // utf8_string
		if off+size > len(buf) {
			return nil, off, os.ErrInvalid
		}
		s := string(buf[off : off+size])
		return s, off + size, nil
	case 3, 4: // double, bytes
		if off+size > len(buf) {
			return nil, off, os.ErrInvalid
		}
		return nil, off + size, nil
	case 5, 6, 9, 10: // uint16, uint32, uint64, uint128
		if off+size > len(buf) {
			return nil, off, os.ErrInvalid
		}
		var u uint64
		for i := 0; i < size && i < 8; i++ {
			u = (u << 8) | uint64(buf[off+i])
		}
		return u, off + size, nil
	case 8: // int32
		if off+size > len(buf) {
			return nil, off, os.ErrInvalid
		}
		var v int
		for i := 0; i < size; i++ {
			v = (v << 8) | int(buf[off+i])
		}
		return v, off + size, nil
	case 7: // map
		m := make(map[string]any, size)
		for i := 0; i < size; i++ {
			kRaw, next, err := db.decodeAt(buf, off, dataBase)
			if err != nil {
				return nil, next, err
			}
			vRaw, next2, err := db.decodeAt(buf, next, dataBase)
			if err != nil {
				return nil, next2, err
			}
			if ks, ok := kRaw.(string); ok {
				m[ks] = vRaw
			}
			off = next2
		}
		return m, off, nil
	case 11: // array
		arr := make([]any, 0, size)
		for i := 0; i < size; i++ {
			item, next, err := db.decodeAt(buf, off, dataBase)
			if err != nil {
				return nil, next, err
			}
			arr = append(arr, item)
			off = next
		}
		return arr, off, nil
	case 12, 13: // cache container, end marker
		return nil, off, nil
	case 14: // bool
		return size != 0, off, nil
	case 15: // float32
		if off+4 > len(buf) {
			return nil, off, os.ErrInvalid
		}
		return nil, off + 4, nil
	default:
		return nil, off, os.ErrInvalid
	}
}

func findGeoIPMetadbPath() string {
	var cands []string
	if cDir, err := coreDir(); err == nil && cDir != "" {
		cands = append(cands, filepath.Join(cDir, "geoip.metadb"))
	}
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), coreDirName, "geoip.metadb"))
	}
	cands = append(cands, filepath.Join(coreDirName, "geoip.metadb"))
	for _, p := range cands {
		if fi, err := os.Stat(p); err == nil && fi.Size() > 1024 {
			return p
		}
	}
	return ""
}

// lookupCountryMMDB resolves an IP string to an ISO alpha-2 country code using
// the locally bundled core/geoip.metadb database. Returns "" if absent or unknown.
func lookupCountryMMDB(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.IsPrivate() || addr.IsLoopback() || addr.IsUnspecified() {
		return ""
	}
	path := findGeoIPMetadbPath()
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	key := path + "|" + strconv.FormatInt(fi.Size(), 10) + "|" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
	mmdbCache.mu.Lock()
	if mmdbCache.key == key {
		db := mmdbCache.db
		mmdbCache.mu.Unlock()
		if db == nil {
			return ""
		}
		return db.lookupCountry(ip)
	}
	mmdbCache.mu.Unlock()

	db, err := openMMDB(path)
	mmdbCache.mu.Lock()
	if err != nil {
		mmdbCache.key = key
		mmdbCache.db = nil
		mmdbCache.none = true
		mmdbCache.mu.Unlock()
		return ""
	}
	mmdbCache.key = key
	mmdbCache.db = db
	mmdbCache.none = false
	mmdbCache.mu.Unlock()
	_ = core.ExeName // keeps internal/core import intentional alongside coreDirName
	return db.lookupCountry(ip)
}
