package main

import (
	"testing"
	"time"
)

// TestColdProbeWindowLetsMASQUEDialFinish pins the fix for the false
// "数据面验证失败" verdicts that made a MASQUE connect cost 90 seconds.
//
// mihomo dials CONNECT-IP lazily on the first request through the outbound, so
// the connect gate's first probe *is* the dial. With the steady-state 5s ceiling
// that request is cancelled while the exchange is still running, and because
// cancelling it aborts the dial, the 2s retry starts over and fails the same
// way. Measured on this line against 162.159.198.1/2: first request 2.58-4.13s
// typical, 7.18s on a bad draw, 0.71-3.04s once warm. Four working candidates
// produced three failures and one success.
func TestColdProbeWindowLetsMASQUEDialFinish(t *testing.T) {
	for _, proto := range []string{protoMASQUE, protoMASQUEH2} {
		srcTO, budget := coldProbeWindow(proto)
		if srcTO <= probeTimeout {
			t.Fatalf("%s: per-source ceiling %v must exceed the steady-state %v, or the cold dial is cut again",
				proto, srcTO, probeTimeout)
		}
		// The worst healthy first request measured on this line was 7.18s. A
		// ceiling below that turns a healthy endpoint back into a false failure.
		if srcTO < 7*time.Second+200*time.Millisecond {
			t.Fatalf("%s: per-source ceiling %v is below the 7.18s worst healthy cold start", proto, srcTO)
		}
		// The budget has to leave room for one slow source plus a second
		// opinion, otherwise the wider ceiling is clipped and changes nothing.
		if budget <= srcTO {
			t.Fatalf("%s: budget %v must exceed the per-source ceiling %v", proto, budget, srcTO)
		}
	}
}

// TestColdProbeWindowLeavesOtherProtocolsAlone is the containment check: the
// wider window exists only because MASQUE's dial is lazy. WireGuard/AWG finish
// their handshake before the core reports ready, so giving them 9s per source
// would only make a genuinely dead endpoint take longer to reject.
func TestColdProbeWindowLeavesOtherProtocolsAlone(t *testing.T) {
	for _, proto := range []string{protoWG, protoAWG, protoWWarp, protoMASQUEMASQUE, ""} {
		srcTO, budget := coldProbeWindow(proto)
		if srcTO != probeTimeout || budget != probeBudget {
			t.Fatalf("%q: got (%v, %v), want the steady-state (%v, %v)", proto, srcTO, budget, probeTimeout, probeBudget)
		}
	}
}

// TestColdProbeBudgetStillFailsADeadEndpoint bounds the cost of the fix. A
// wider window must not turn "this endpoint is dark" into a multi-minute wait:
// the two probes (first + one retry, spaced by verifyRetryDelay) are the whole
// worst case and have to stay well inside a connect the user will sit through.
func TestColdProbeBudgetStillFailsADeadEndpoint(t *testing.T) {
	srcTO, budget := coldProbeWindow(protoMASQUE)
	worst := 2*budget + verifyRetryDelay
	if worst > 30*time.Second {
		t.Fatalf("a dead MASQUE endpoint costs up to %v to reject, which is too long for one candidate", worst)
	}
	if srcTO <= 0 || budget <= 0 {
		t.Fatalf("degenerate window: sourceTimeout=%v budget=%v", srcTO, budget)
	}
}

// TestProbeBudgetReachesTheSourcesItAdvertises pins the arithmetic that made a
// Psiphon exit look dead on every check.
//
// dataPlaneSources lists four URLs, and the comment above it explains that a
// single refusal proves nothing — the sources exist precisely so that a filtered
// egress can answer on one of the later ones. With probeBudget at 9s and
// probeTimeout at 5s, a probe could only ever attempt two: the first burned its
// full 5s, the second got the remaining 4s, and the budget was spent before
// cloudflare trace or amazonaws were reached. Measured on 1.1.51 against a
// Psiphon exit: `数据面探测失败 (3/3): Get "https://api64.ipify.org": context
// deadline exceeded` three times, then an unnecessary Psiphon restart.
func TestProbeBudgetReachesTheSourcesItAdvertises(t *testing.T) {
	// Two sources are the floor: one primary plus one second opinion, which is
	// what the budget was originally sized for and what must never regress.
	if n := int(probeBudget / probeTimeout); n < 2 {
		t.Fatalf("probeBudget %v only covers %d source(s) at %v each; a single refusal must not decide the verdict",
			probeBudget, n, probeTimeout)
	}
	// Three is what the shipped source list needs to honour its own comment.
	if probeBudget < 3*probeTimeout {
		t.Fatalf("probeBudget %v cannot reach three sources at %v each, so the last two are unreachable code",
			probeBudget, probeTimeout)
	}
	// And it must stay bounded: the guard polls every healthInterval, so a probe
	// that outlives its interval silently turns three checks into one.
	if probeBudget > 3*healthInterval {
		t.Fatalf("probeBudget %v is longer than three poll intervals (%v); a dead endpoint would be noticed too late",
			probeBudget, 3*healthInterval)
	}
}
