package warp

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestVerifyCandidateEgressStrictRejectsProvenCache(t *testing.T) {
	origProbe := egressProbeStrictFn
	origAlive := stackDialedAliveFn
	t.Cleanup(func() {
		egressProbeStrictFn = origProbe
		stackDialedAliveFn = origAlive
	})

	ep := "8.35.211.104:2408"
	proven := map[string]bool{ep: true}

	// Simulate exact log condition: TCP dialed alive, but strict HTTPS probe timed out (0 bytes).
	egressProbeStrictFn = func(ctx context.Context, tn tunnel, timeout time.Duration, strict bool) (string, string, bool) {
		return "", "隧道内 TCP 能连，但 HTTPS 没有任何响应（数据面不可用）", false
	}
	stackDialedAliveFn = func(tn tunnel) bool { return true }

	_, why, passed := verifyCandidateEgress(context.Background(), nil, ep, Options{
		RequireEgress: true,
		VerifyTimeout: 6 * time.Second,
	}, proven)
	if passed {
		t.Fatalf("RequireEgress=true must NOT let proven cache bypass a dead HTTPS endpoint (got passed=true, why=%q)", why)
	}

	// Non-strict mode retains existing proven fallback behavior when dialed alive.
	_, _, passedLoose := verifyCandidateEgress(context.Background(), nil, ep, Options{
		RequireEgress: false,
		VerifyTimeout: 6 * time.Second,
	}, proven)
	if !passedLoose {
		t.Fatalf("RequireEgress=false with proven+dialedAlive should allow bypass")
	}
}

func TestFetchVPNGateTextWithFallbackSkipsDeadEndpointOnRetry(t *testing.T) {
	deadEP := "8.35.211.104:2408"
	sameIPSibling := "8.35.211.104:500"
	goodEP := "162.159.193.10:2408"

	var dialedOpts []VPNGateFetchOptions
	var markedDead []string

	opts := VPNGateFetchOptions{
		UnderlayProto:      "awg",
		UnderlayPrefer:     deadEP,
		UnderlayPreferList: []string{deadEP, sameIPSibling, goodEP},
		UnderlayOnDead: func(ep string) {
			markedDead = append(markedDead, ep)
		},
		dialUnderlayFn: func(ctx context.Context, o VPNGateFetchOptions) (*Session, error) {
			dialedOpts = append(dialedOpts, o)
			if len(dialedOpts) == 1 {
				return &Session{Endpoint: deadEP}, nil
			}
			return &Session{Endpoint: goodEP}, nil
		},
		fetchTextFn: func(ctx context.Context, sess *Session, o VPNGateFetchOptions) (string, error) {
			if sess.Endpoint == deadEP {
				return "", context.DeadlineExceeded
			}
			return "ok-csv", nil
		},
	}

	text, sess, _, err := fetchVPNGateTextWithFallback(context.Background(), opts)
	if err != nil {
		t.Fatalf("expected retry on healthy endpoint to succeed, got err: %v", err)
	}
	if text != "ok-csv" {
		t.Fatalf("unexpected fetched text %q", text)
	}
	if sess == nil || sess.Endpoint != goodEP {
		t.Fatalf("expected session on %s, got %+v", goodEP, sess)
	}
	if len(markedDead) != 1 || markedDead[0] != deadEP {
		t.Fatalf("expected UnderlayOnDead(%q), got %v", deadEP, markedDead)
	}
	if len(dialedOpts) != 2 {
		t.Fatalf("expected 2 dial attempts, got %d", len(dialedOpts))
	}
	retry := dialedOpts[1]
	if retry.UnderlayPrefer != "" {
		t.Fatalf("retry must clear UnderlayPrefer, got %q", retry.UnderlayPrefer)
	}
	if retry.UnderlaySkip != deadEP {
		t.Fatalf("retry must set UnderlaySkip=%q, got %q", deadEP, retry.UnderlaySkip)
	}
	if len(retry.UnderlayPreferList) != 1 || retry.UnderlayPreferList[0] != goodEP {
		t.Fatalf("retry UnderlayPreferList must strip dead IP (%v), got %v", []string{goodEP}, retry.UnderlayPreferList)
	}
}

func TestCandidatesExcludesSkippedEndpointFromPreferAndPool(t *testing.T) {
	list, err := candidates(Options{
		Proto:      "awg",
		Prefer:     "8.35.211.104:2408",
		PreferList: []string{"8.35.211.104:2408", "162.159.193.10:2408"},
		Skip:       "8.35.211.104:2408",
	})
	if err != nil {
		t.Fatalf("candidates err: %v", err)
	}
	skipped := netip.MustParseAddr("8.35.211.104")
	good := netip.MustParseAddr("162.159.193.10")
	if len(list) == 0 || list[0] != good {
		t.Fatalf("expected %s first after skipping %s, got first=%v (len=%d)", good, skipped, list[0], len(list))
	}
	for _, ip := range list {
		if ip == skipped {
			t.Fatalf("skipped IP %s must not remain in candidates", skipped)
		}
	}
}
