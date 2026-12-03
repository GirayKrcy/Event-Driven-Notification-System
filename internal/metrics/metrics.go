package metrics

import (
	"math"
	"sort"
	"sync"
	"time"
)

const ringSize = 2048

// ring keeps the last N samples to compute percentiles cheaply.
type ring struct {
	buf [ringSize]float64
	n   int
	pos int
}

func (r *ring) add(v float64) {
	r.buf[r.pos] = v
	r.pos = (r.pos + 1) % ringSize
	if r.n < ringSize {
		r.n++
	}
}

type Percentiles struct {
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
	P99   float64 `json:"p99_ms"`
	Count int     `json:"samples"`
}

func (r *ring) percentiles() Percentiles {
	if r.n == 0 {
		return Percentiles{}
	}
	s := make([]float64, r.n)
	copy(s, r.buf[:r.n])
	sort.Float64s(s)
	at := func(p float64) float64 {
		i := int(math.Ceil(p*float64(r.n))) - 1
		if i < 0 {
			i = 0
		}
		return math.Round(s[i]*100) / 100
	}
	return Percentiles{P50: at(0.50), P95: at(0.95), P99: at(0.99), Count: r.n}
}

type channel struct {
	sent, failed, retried int64
	provider, e2e         ring
}

type Metrics struct {
	mu    sync.Mutex
	ch    map[string]*channel
	start time.Time
}

func New() *Metrics { return &Metrics{ch: map[string]*channel{}, start: time.Now()} }

func (m *Metrics) get(c string) *channel { // caller holds lock
	x, ok := m.ch[c]
	if !ok {
		x = &channel{}
		m.ch[c] = x
	}
	return x
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// ObserveProvider records the latency of one provider call.
func (m *Metrics) ObserveProvider(c string, d time.Duration) {
	m.mu.Lock()
	m.get(c).provider.add(ms(d))
	m.mu.Unlock()
}

// Sent records a success; e2e is time from creation to delivery.
func (m *Metrics) Sent(c string, e2e time.Duration) {
	m.mu.Lock()
	x := m.get(c)
	x.sent++
	x.e2e.add(ms(e2e))
	m.mu.Unlock()
}

func (m *Metrics) Failed(c string)  { m.mu.Lock(); m.get(c).failed++; m.mu.Unlock() }
func (m *Metrics) Retried(c string) { m.mu.Lock(); m.get(c).retried++; m.mu.Unlock() }

type ChannelStats struct {
	Sent        int64       `json:"sent"`
	Failed      int64       `json:"failed"`
	Retried     int64       `json:"retried"`
	SuccessRate float64     `json:"success_rate"`
	FailureRate float64     `json:"failure_rate"`
	Provider    Percentiles `json:"provider_latency"`
	EndToEnd    Percentiles `json:"end_to_end_latency"`
}

type Snapshot struct {
	UptimeSeconds int64                   `json:"uptime_seconds"`
	Channels      map[string]ChannelStats `json:"channels"`
}

func (m *Metrics) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Snapshot{UptimeSeconds: int64(time.Since(m.start).Seconds()), Channels: map[string]ChannelStats{}}
	for name, c := range m.ch {
		st := ChannelStats{Sent: c.sent, Failed: c.failed, Retried: c.retried,
			Provider: c.provider.percentiles(), EndToEnd: c.e2e.percentiles()}
		if total := c.sent + c.failed; total > 0 {
			st.SuccessRate = math.Round(float64(c.sent)/float64(total)*10000) / 10000
			st.FailureRate = math.Round(float64(c.failed)/float64(total)*10000) / 10000
		}
		out.Channels[name] = st
	}
	return out
}
