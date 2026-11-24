package proxypool

import (
	"math"
	"net/http"
	"time"
)

// Scoring. Every outcome, from a health check or a real download, lands in
// the same record:
//
//   - succ and fail are counts that halve every halfLife, so a proxy's past
//     fades and a recovered one earns its way back.
//   - The score is the Wilson lower bound of the success ratio (pessimistic
//     while there are few samples), times a latency factor (1 at 0 ms, 0.75
//     at 1 s, towards 0.5) and a throughput factor from download speed.
//   - A failure that is the proxy's fault (no connection, a broken or
//     altered body, 403/407/429, 5xx) adds a failure, benches the proxy for
//     a cooldown that doubles with each failure in a row (capped), and after
//     deadAfter in a row marks it dead. A site's own errors (404, 410, 416…)
//     say nothing about the proxy and change nothing.
//   - A success clears the streak and the cooldown.
const (
	halfLife        = 6 * time.Hour
	deadAfter       = 5
	cooldownBase    = 20 * time.Second
	cooldown429     = time.Minute
	cooldownCap     = time.Hour
	deadRecheck     = time.Hour     // a dead proxy gets one check an hour
	deadEvictAfter  = 6 * time.Hour // dead list proxies are dropped after this
	minSpeedSample  = 64 << 10      // bytes; smaller transfers don't measure speed
	speedSmoothing  = 0.3
	goodBytesPerSec = 512 << 10 // throughput that earns the full factor
)

// State is a proxy's health.
type State string

// States. Disabled is a separate flag and shown in place of the state.
const (
	StateUnchecked State = "unchecked"
	StateHealthy   State = "healthy"
	StateCooling   State = "cooling"
	StateDead      State = "dead"
	StateDisabled  State = "disabled"
)

// StatusCanceled is the report status of an abandoned try (media's
// PieceCanceled): no verdict.
const StatusCanceled = -1

// StatusTampered is the report status of a try whose TLS certificate failed
// through the proxy on a host that verified elsewhere (media's
// PieceTampered): the proxy intercepts TLS. It is marked dead at once and
// left out of scheduled checks; only a manual re-check can clear it.
const StatusTampered = -2

// tamperedErr starts the last error of a banned proxy (and marks it so
// after a restart).
const tamperedErr = "TLS interception"

// proxyFault says whether a failed request's status is the proxy's doing.
func proxyFault(status int) bool {
	switch {
	case status == 0, status == StatusTampered, status == http.StatusForbidden, status == http.StatusProxyAuthRequired,
		status == http.StatusTooManyRequests, status == http.StatusRequestTimeout:
		return true
	case status >= 500:
		return true
	}
	return false
}

// decay ages the counts to now.
func (p *proxy) decay(now time.Time) {
	if !p.decayAt.IsZero() && now.After(p.decayAt) {
		f := math.Exp2(-now.Sub(p.decayAt).Hours() / halfLife.Hours())
		p.succ *= f
		p.fail *= f
	}
	p.decayAt = now
}

// score is in [0, 1]; higher is leased first.
func (p *proxy) score() float64 {
	n := p.succ + p.fail
	ratio := 0.5 // unknown
	if n > 0 {
		ratio = wilsonLower(p.succ, n, 1.0)
	}
	lat := 1.0
	if p.latency > 0 {
		lat = 0.5 + 0.5/(1+p.latency.Seconds())
	}
	speed := 0.85 // not measured yet
	if p.bps > 0 {
		speed = 0.7 + 0.3*math.Min(1, p.bps/goodBytesPerSec)
	}
	return ratio * lat * speed
}

// wilsonLower is the lower bound of the Wilson score interval for s
// successes out of n at z standard deviations.
func wilsonLower(s, n, z float64) float64 {
	if n <= 0 {
		return 0
	}
	ph := s / n
	z2 := z * z
	v := (ph + z2/(2*n) - z*math.Sqrt((ph*(1-ph)+z2/(4*n))/n)) / (1 + z2/n)
	return math.Max(0, math.Min(1, v))
}

// record applies one outcome. dur and bytes describe a transfer (speed);
// latency, when > 0, is a health check's round trip.
// check marks a health-check outcome. A passing check makes a proxy leasable
// again but does not clear a streak that downloads built: a proxy that
// tunnels to the check URL yet cannot carry media must keep backing off.
func (p *proxy) record(now time.Time, ok bool, bytes int64, dur, latency time.Duration, status int, msg string, check bool) {
	if !ok && (status == StatusCanceled || !proxyFault(status)) {
		return
	}
	p.decay(now)
	p.dirty = true
	if ok && p.tampered {
		// Only a check asked for by name lifts a ban. A piece that was
		// already in flight when the ban landed, or a scheduled check, must
		// not: an interceptor passes whatever it chooses to.
		if !check || !p.unban {
			return
		}
		p.tampered = false
		p.lastErr = "was banned for TLS interception; cleared by a manual check"
	}
	if ok {
		p.succ++
		p.totalOK++
		keep := check && p.dlFail
		if !keep {
			p.consec, p.dlFail = 0, false
		}
		p.cooldown = time.Time{}
		p.deadSince = time.Time{}
		p.state = StateHealthy
		p.lastOK = now
		if !keep {
			p.lastErr = "" // keep the download error a check cannot vouch against
		}
		if latency > 0 {
			p.latency = latency
		}
		if bytes >= minSpeedSample && dur > 0 {
			bps := float64(bytes) / dur.Seconds()
			if p.bps == 0 {
				p.bps = bps
			} else {
				p.bps = p.bps*(1-speedSmoothing) + bps*speedSmoothing
			}
		}
		return
	}
	if status == StatusTampered {
		p.fail++
		p.totalFail++
		p.consec = max(p.consec+1, deadAfter)
		p.dlFail = true
		p.tampered = true
		p.lastErr = truncate(tamperedErr+": "+msg, 300)
		if p.state != StateDead || p.deadSince.IsZero() {
			p.deadSince = now
		}
		p.state = StateDead
		p.cooldown = now.Add(deadRecheck)
		return
	}
	wasDead := p.state == StateDead
	if !check {
		p.dlFail = true
	}
	p.fail++
	p.totalFail++
	p.consec++
	if msg != "" {
		p.lastErr = truncate(msg, 300)
	}
	base := cooldownBase
	if status == http.StatusTooManyRequests {
		base = cooldown429 // rate limited: back off harder, but it is alive
	}
	wait := base << min(p.consec-1, 16)
	if wait > cooldownCap || wait <= 0 {
		wait = cooldownCap
	}
	p.cooldown = now.Add(wait)
	p.state = StateCooling
	if p.consec >= deadAfter {
		if !wasDead || p.deadSince.IsZero() {
			p.deadSince = now
		}
		p.state = StateDead
		p.cooldown = now.Add(deadRecheck)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
