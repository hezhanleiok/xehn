package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ---- the node-list sources ----

const (
	// vpnGateRaceGrace is how long the race keeps collecting after the first
	// success. Long enough for a second source to add relays, short enough that
	// the user never notices it.
	vpnGateRaceGrace = 1500 * time.Millisecond
)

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
			errs = append(errs, fmt.Errorf("%s: %w", o.Label, o.Err))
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

// joinVPNGateErrs folds every route failure into one short line for the popup.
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
