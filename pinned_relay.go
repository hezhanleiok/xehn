package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// pinnedRelayName is the record of the relay the user pinned in the picker.
//
// Why a whole node and not just the id: settings only stores
// "country-ip-port", and VPN Gate rewrites its list constantly. A refresh that
// drops the pinned address (the volunteer's IP changed, or the node fell out of
// the top N) made vpnGateCandidates come back without it, and the connect then
// announced 「固定节点 X 不在当前列表中，本次按排序自动选点」 and connected
// somewhere else. From the user's side that is exactly "the pin is ignored".
// Keeping the node itself — address, port and the full .ovpn profile — means the
// pin survives every refresh, because connecting never needs the list again.
const pinnedRelayName = "pinned-relay.json"

type pinnedRelayRecord struct {
	Node    vpnGateNode `json:"node"`
	SavedAt time.Time   `json:"saved_at"`
}

func pinnedRelayPath() (string, error) {
	d, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, pinnedRelayName), nil
}

// savePinnedRelay stores the node the user just picked. A failure is not fatal:
// the connect still works while the relay stays in the fetched list, it just
// loses the ability to survive a refresh.
func savePinnedRelay(n vpnGateNode) {
	p, err := pinnedRelayPath()
	if err != nil || n.id() == "" || n.Profile == "" {
		return
	}
	b, err := json.MarshalIndent(pinnedRelayRecord{Node: n, SavedAt: time.Now()}, "", "  ")
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
	}
}

// clearPinnedRelay removes the record when the user unpins or picks a region
// instead of a node. Leaving it behind would resurrect an old pick later.
func clearPinnedRelay() {
	if p, err := pinnedRelayPath(); err == nil {
		_ = os.Remove(p)
	}
}

// loadPinnedRelay returns the stored node when it is the one being pinned.
// A record for a different id is stale (the user has since picked another node
// or a region) and is ignored rather than deleted: the caller may be a
// read-only path such as the settings preview.
func loadPinnedRelay(id string) (vpnGateNode, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return vpnGateNode{}, false
	}
	p, err := pinnedRelayPath()
	if err != nil {
		return vpnGateNode{}, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return vpnGateNode{}, false
	}
	var rec pinnedRelayRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return vpnGateNode{}, false
	}
	n := rec.Node
	if n.id() != id || n.IP == "" || n.Port <= 0 || n.Profile == "" {
		return vpnGateNode{}, false
	}
	// Latency and speed are session measurements, never part of the record.
	n.LatencyMS = 0
	n.MeasuredBps = 0
	return n, true
}

// withPinnedRelay guarantees the pinned node is in the candidate list.
//
// The list is whatever VPN Gate answered this time. When the pinned address is
// missing from it the stored record is appended, so the ordering code finds the
// pin and puts it first instead of silently falling back to auto selection.
func withPinnedRelay(nodes []vpnGateNode, pin string) []vpnGateNode {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return nodes
	}
	for _, n := range nodes {
		if n.id() == pin {
			return nodes
		}
	}
	rec, ok := loadPinnedRelay(pin)
	if !ok {
		return nodes
	}
	stageMsg("固定节点 " + pin + " 不在本次 VPN Gate 列表中，已按上次保存的节点信息继续使用")
	return append(append([]vpnGateNode(nil), nodes...), rec)
}
