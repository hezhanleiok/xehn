package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ---- the node-list sources ----
//
// There are three independent ways to learn which VPN Gate relays exist, and
// they used to be tried strictly in order: direct HTTPS, the running core's
// mixed port, then a throwaway WARP tunnel. That order is the reason a refresh
// on a blocked network always cost the sum of every failing route — the direct
// attempt can only ever time out there, and its whole 6s budget was spent
// waiting before the route that actually works was even started.
//
// They are now raced: every cheap route starts at once, the first answer paints
// the list, and anything else that lands inside vpnGateRaceGrace is merged in
// (the union is what makes a pool bigger than one snapshot). The expensive
// routes — a WARP tunnel, a subscription front — stay as sequential fallbacks,
// because building one is not something to do speculatively on every refresh.

const (
	// vpnGateRaceGrace is how long the race keeps collecting after the first
	// success. Long enough for a second source to add relays, short enough that
	// the user never notices it: the list is already painted when it elapses.
	vpnGateRaceGrace = 1500 * time.Millisecond
	// vpnGateCloudTimeout bounds the pre-aggregated pool download. It is one
	// small JSON file on a CDN; if it is not here in five seconds it is not
	// coming, and the direct fetch is already running in parallel.
	vpnGateCloudTimeout = 5 * time.Second
	// vpnGateCloudMaxAge bounds how old a cloud snapshot may be and still be
	// used. The aggregator refreshes every 20 minutes, so anything approaching
	// this age means the pipeline is broken rather than that the relays are
	// gone. Six hours, not twelve: VPN Gate's list churns hard enough that a
	// half-day-old snapshot is mostly relays that have already left.
	vpnGateCloudMaxAge = 6 * time.Hour
)

// vpnGatePoolURLs are the pool mirrors, freshest first.
//
// Order is by freshness, not by speed, because freshness decides whether the
// pool is worth anything: measured 2026-12-10, jsDelivr kept serving a branch
// snapshot from four minutes earlier even after an explicit purge, while
// ghproxy re-read raw.githubusercontent immediately.
//
// ghproxy.net proxies raw.githubusercontent.com and was one of the four mirrors
// that survived the 1.1.58 measurements. jsDelivr stays second: it is the most
// reliable of the group (it serves the repository with no github.com in the
// path, which is why it leads the geo-data list) but its branch alias is cached,
// so it is the "reachable but possibly minutes old" fallback. raw.githubusercontent
// is last because it is blocked on exactly the networks this route exists to
// serve — it only works once the tunnel is already up.
var vpnGatePoolURLs = []string{
	"https://ghproxy.net/https://raw.githubusercontent.com/hezhanleiok/xehn/pool/nodes.json",
	"https://cdn.jsdelivr.net/gh/hezhanleiok/xehn@pool/nodes.json",
	"https://raw.githubusercontent.com/hezhanleiok/xehn/pool/nodes.json",
}

// vpnGateRoute is one way to obtain the node list. Fetch returns nodes rather
// than raw bytes because the sources no longer share a wire format: the API
// answers with CSV, the cloud pool with pre-parsed JSON.
type vpnGateRoute struct {
	Label string
	Fetch func(context.Context) ([]vpnGateNode, error)
}

// vpnGateRouteOutcome is what one route produced.
type vpnGateRouteOutcome struct {
	Label string
	Nodes []vpnGateNode
	Err   error
}

// raceVPNGateRoutes runs every route concurrently, then merges whatever arrived
// inside the grace window. It returns the union (deduplicated by IP + protocol
// + port), the labels of the routes that contributed, and the failures.
//
// The merge is the point: two routes fetching the same list through different
// egress addresses do not necessarily see the same volunteers, and the union of
// two snapshots is strictly more nodes than either one alone.
func raceVPNGateRoutes(ctx context.Context, routes []vpnGateRoute, grace time.Duration, logf func(string)) ([]vpnGateNode, []string, []error) {
	if len(routes) == 0 {
		return nil, nil, []error{fmt.Errorf("没有可用的节点源")}
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan vpnGateRouteOutcome, len(routes))
	pending := len(routes)
	for _, r := range routes {
		r := r
		go func() {
			nodes, err := r.Fetch(rctx)
			if err == nil && len(nodes) == 0 {
				err = fmt.Errorf("返回的列表为空")
			}
			ch <- vpnGateRouteOutcome{Label: r.Label, Nodes: nodes, Err: err}
		}()
	}

	var outcomes []vpnGateRouteOutcome
	var graceC <-chan time.Time
collect:
	for pending > 0 {
		select {
		case o := <-ch:
			pending--
			outcomes = append(outcomes, o)
			if o.Err == nil && graceC == nil && pending > 0 {
				graceC = time.After(grace)
			}
		case <-graceC:
			// A source answered and the grace window closed: stop waiting for
			// the stragglers. Their ctx is cancelled so a hung TLS handshake
			// does not keep a goroutine (and a socket) alive behind the UI.
			break collect
		case <-ctx.Done():
			break collect
		}
	}
	cancel()

	var lists [][]vpnGateNode
	var labels []string
	var errs []error
	for _, o := range outcomes {
		if o.Err != nil {
			// An unconfigured route is not a failure worth telling the user
			// about; only routes that were supposed to work are reported.
			if !errors.Is(o.Err, errVPNGatePoolAbsent) {
				errs = append(errs, fmt.Errorf("%s: %w", o.Label, o.Err))
			}
			continue
		}
		lists = append(lists, o.Nodes)
		labels = append(labels, o.Label)
	}
	merged := unionVPNGateNodes(lists...)
	if logf != nil && len(labels) > 1 && len(merged) > 0 {
		parts := make([]string, 0, len(lists))
		for i, l := range lists {
			parts = append(parts, fmt.Sprintf("%s %d", labels[i], len(l)))
		}
		logf(fmt.Sprintf("节点源并发聚合：%s → 去重后 %d 个", strings.Join(parts, "、"), len(merged)))
	}
	return merged, labels, errs
}

// vpnGateCSVRoute wraps a CSV transport as a route.
func vpnGateCSVRoute(label string, fetch func(context.Context) ([]byte, error)) vpnGateRoute {
	return vpnGateRoute{
		Label: label,
		Fetch: func(ctx context.Context) ([]vpnGateNode, error) {
			raw, err := fetch(ctx)
			if err != nil {
				return nil, err
			}
			return parseVPNGateCSV(raw), nil
		},
	}
}

// vpnGateCloudRoute is the pre-aggregated pool published by the scheduled
// workflow in this repository.
//
// Why this route exists at all: every other source needs to reach vpngate.net
// from the user's own network, and on a blocked network that means a WARP
// handshake (or a subscription front) before a single node is known. The cloud
// pool is a single small JSON file on a CDN that is reachable from the mainland
// without any tunnel, so the list arrives in a few hundred milliseconds instead
// of after a handshake — and it carries the union of the last several hours of
// snapshots taken from a network that can actually see the API.
func vpnGateCloudRoute() vpnGateRoute {
	return vpnGateRoute{
		Label: "云端聚合",
		Fetch: func(ctx context.Context) ([]vpnGateNode, error) {
			return fetchVPNGateCloudPool(ctx)
		},
	}
}

// errVPNGatePoolAbsent means the pool branch does not exist (or is not public)
// yet. It is not a fetch failure: the route simply is not configured, so it must
// not show up in the "every source failed" message the user reads.
var errVPNGatePoolAbsent = fmt.Errorf("云端节点池未发布")

// fetchVPNGateCloudPool downloads and validates the pre-aggregated pool.
//
// A node without a profile is useless, so entries are validated here rather
// than trusted: the file is served from a CDN and a truncated or malformed copy
// must degrade to "this route failed", never to "the pool is empty".
func fetchVPNGateCloudPool(ctx context.Context) ([]vpnGateNode, error) {
	cctx, cancel := context.WithTimeout(ctx, vpnGateCloudTimeout)
	defer cancel()

	absent := true
	var lastErr error
	for _, url := range vpnGatePoolURLs {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
		if err != nil {
			lastErr = err
			absent = false
			continue
		}
		req.Header.Set("User-Agent", "xehn/"+shortVersion())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			absent = false
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			absent = false
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			// Branch missing or repository private: the route is unconfigured,
			// not broken.
			continue
		}
		absent = false
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		nodes, at, perr := parseVPNGatePool(body)
		if perr != nil {
			lastErr = perr
			continue
		}
		if time.Since(at) > vpnGateCloudMaxAge {
			lastErr = fmt.Errorf("快照已过期（%s 前）", time.Since(at).Round(time.Hour))
			continue
		}
		return nodes, nil
	}
	if absent && lastErr == nil {
		return nil, errVPNGatePoolAbsent
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可用的云端节点池")
	}
	return nil, lastErr
}

// joinVPNGateErrs folds every route failure into one short line for the popup.
// All of them are reported, not just the first: on a blocked network the useful
// information is which routes were tried, and the old chain only ever showed
// the last one.
func joinVPNGateErrs(errs []error) string {
	if len(errs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		if e == nil {
			continue
		}
		parts = append(parts, vpnShortErr(e))
	}
	return strings.Join(parts, "；")
}

// parseVPNGatePool decodes a nodes.json snapshot and drops unusable rows.
func parseVPNGatePool(raw []byte) ([]vpnGateNode, time.Time, error) {
	var f vpnGateCacheFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, time.Time{}, fmt.Errorf("云端节点池格式错误: %w", err)
	}
	if len(f.Nodes) == 0 {
		return nil, time.Time{}, fmt.Errorf("云端节点池为空")
	}
	out := make([]vpnGateNode, 0, len(f.Nodes))
	for _, n := range f.Nodes {
		if n.IP == "" || n.Port <= 0 || strings.TrimSpace(n.Profile) == "" {
			continue
		}
		if n.Proto == "" {
			n.Proto = "tcp"
		}
		if n.Class == "" {
			n.Class = "residential"
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, time.Time{}, fmt.Errorf("云端节点池里没有可用节点")
	}
	at := f.At
	if at.IsZero() {
		// No timestamp means the snapshot's age is unknown. Treat it as just
		// written: a missing field is not evidence that the data is stale, and
		// refusing it would disable the route for a schema slip.
		at = time.Now()
	}
	sortVPNGateNodesByLatency(out)
	return out, at, nil
}
