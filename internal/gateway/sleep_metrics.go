package gateway

// Reading Traefik's metrics: the idle signal of sleeping apps (sleep.go)
// and each app's traffic (traffic.go). Traefik serves Prometheus text on
// its metrics port; the installer turns on its per-service labels, its
// duration buckets and a Service in front of it (internal/cluster,
// TraefikACME). Four families are read:
//
//	traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 42
//	traefik_service_request_duration_seconds_bucket{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes",le="0.1"} 40
//	traefik_service_requests_bytes_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 5120
//	traefik_service_responses_bytes_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 901120
//
// The two byte counters (Traefik v3) are what Traefik received for a
// service (data in) and sent for it (data out); an older Traefik has
// neither, and the bytes stay 0.
//
// The read also takes process_start_time_seconds, which Traefik's
// Prometheus registry exports with the Go process collector: it names the
// Traefik process that answered (traffic.go keeps a baseline for each,
// since the gateway reaches Traefik through a Service and several Traefik
// pods may answer in turn).
//
// For sleep, requests are summed per service over everything but HEAD
// and OPTIONS, which uptime checks and browsers' pre-flight requests use
// and no person does. For traffic every request counts, and those
// answered 5xx are errors.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The families read.
const (
	traefikRequestsFamily = "traefik_service_requests_total"
	traefikDurationFamily = "traefik_service_request_duration_seconds_bucket"
	traefikBytesInFamily  = "traefik_service_requests_bytes_total"
	traefikBytesOutFamily = "traefik_service_responses_bytes_total"
	// processStartFamily names the process; it has no labels.
	processStartFamily = "process_start_time_seconds"
)

// traefikFamilies are the families read; every other line is skipped.
var traefikFamilies = map[string]bool{
	traefikRequestsFamily: true, traefikDurationFamily: true,
	traefikBytesInFamily: true, traefikBytesOutFamily: true,
}

// notVisits are the methods that never count as a visit.
var notVisits = map[string]bool{"HEAD": true, "OPTIONS": true}

// ServiceMetrics are one Traefik service's counters, since Traefik
// started.
type ServiceMetrics struct {
	// Visits are requests other than HEAD and OPTIONS (sleep).
	Visits float64
	// Requests are all requests, Errors those answered with a 5xx code.
	Requests, Errors float64
	// Buckets is the request-duration histogram: by upper bound in
	// seconds (+Inf included), how many requests took at most that long.
	Buckets map[float64]float64
	// BytesIn is what Traefik received for the service (requests'
	// bytes), BytesOut what it sent (responses' bytes); Bytes says either
	// counter was there.
	BytesIn, BytesOut float64
	Bytes             bool
	// Heads are the HEAD requests among Requests, HeadErrors those
	// answered 5xx and HeadBuckets their histogram: the uptime probe's
	// requests are HEADs, and the traffic leaves them out (traffic.go).
	Heads, HeadErrors float64
	HeadBuckets       map[float64]float64
}

// TraefikMetrics are the counters of every Traefik service, by service
// name without the "@kubernetes" provider suffix.
type TraefikMetrics map[string]*ServiceMetrics

// TraefikRead is one read of Traefik's metrics.
type TraefikRead struct {
	Services TraefikMetrics
	// Process names the Traefik process that answered, from its start
	// time (processKey), and Started is that time; "" and zero when
	// Traefik does not export it.
	Process string
	Started time.Time
	// Capped says the read held more than model.TrafficMaxServices
	// services, those past it left out, or (TooBig) that the body was
	// longer than model.TrafficMaxMetricsBytes and was cut: either way it
	// counts no traffic, and serves sleep only.
	Capped, TooBig bool
}

// processKey names a process by its start time in seconds.
func processKey(start float64) string { return strconv.FormatFloat(start, 'f', -1, 64) }

// Visits are the sleep counters: Visits per service.
func (m TraefikMetrics) Visits() map[string]float64 {
	out := make(map[string]float64, len(m))
	for svc, s := range m {
		out[svc] = s.Visits
	}
	return out
}

// ParseTraefikMetrics reads the request counters, the request-duration
// histogram and the byte counters per service from Prometheus text, each
// summed over its series (codes, methods, entry points), and the start
// time of the process. It holds at most model.TrafficMaxServices
// services: lines of a service past them are skipped and the read is
// marked Capped, while the services held keep every family, so the read
// still serves sleep. Other families, comments
// and lines it cannot read are skipped. A body with no request counter
// that names a service is an error: Traefik's per-service labels are off,
// so traffic cannot be seen, and no app may be put to sleep. (On a box
// the agent's own calls to the gateway pass Traefik every minute, so the
// family is never empty there.)
func ParseTraefikMetrics(r io.Reader) (TraefikRead, error) {
	out := TraefikMetrics{}
	var read TraefikRead
	// get is the service's counters; nil past the cap.
	get := func(svc string) *ServiceMetrics {
		s := out[svc]
		if s == nil {
			if len(out) >= model.TrafficMaxServices {
				read.Capped = true
				return nil
			}
			s = &ServiceMetrics{}
			out[svc] = s
		}
		return s
	}
	seen := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, processStartFamily+" "); ok {
			if f := strings.Fields(v); len(f) > 0 {
				if start, err := strconv.ParseFloat(f[0], 64); err == nil && start > 0 && !math.IsInf(start, 0) {
					read.Process = processKey(start)
					sec, frac := math.Modf(start)
					read.Started = time.Unix(int64(sec), int64(frac*1e9))
				}
			}
			continue
		}
		family, rest, ok := strings.Cut(line, "{")
		if !ok || !traefikFamilies[family] {
			continue
		}
		end := strings.LastIndex(rest, "}")
		if end < 0 {
			continue
		}
		labels, ok := parseLabels(rest[:end])
		if !ok {
			continue
		}
		fields := strings.Fields(rest[end+1:])
		if len(fields) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			continue
		}
		svc := strings.TrimSuffix(labels["service"], "@kubernetes")
		if svc == "" {
			continue
		}
		s := get(svc)
		if s == nil {
			continue // past the cap
		}
		if family == traefikDurationFamily {
			le, err := strconv.ParseFloat(labels["le"], 64)
			if err != nil || math.IsNaN(le) || le < 0 {
				continue
			}
			if s.Buckets == nil {
				s.Buckets = map[float64]float64{}
			}
			s.Buckets[le] += v
			if strings.EqualFold(labels["method"], http.MethodHead) {
				if s.HeadBuckets == nil {
					s.HeadBuckets = map[float64]float64{}
				}
				s.HeadBuckets[le] += v
			}
			continue
		}
		if family == traefikBytesInFamily || family == traefikBytesOutFamily {
			s.Bytes = true
			if family == traefikBytesInFamily {
				s.BytesIn += v
			} else {
				s.BytesOut += v
			}
			continue
		}
		seen = true
		s.Requests += v
		head := strings.EqualFold(labels["method"], http.MethodHead)
		if head {
			s.Heads += v
		}
		if strings.HasPrefix(labels["code"], "5") {
			s.Errors += v
			if head {
				s.HeadErrors += v
			}
		}
		if !notVisits[strings.ToUpper(labels["method"])] {
			s.Visits += v
		}
	}
	if err := sc.Err(); err != nil {
		return TraefikRead{}, fmt.Errorf("Traefik's metrics could not be read: %v", err)
	}
	if !seen {
		return TraefikRead{}, errors.New("Traefik's metrics count no requests per service; its service labels may be off (hatchyard upgrade turns them on)")
	}
	read.Services = out
	return read, nil
}

// ParseServiceRequests sums traefik_service_requests_total per service,
// leaving out HEAD and OPTIONS (ParseTraefikMetrics, Visits). A service
// with no such request is listed at 0.
func ParseServiceRequests(r io.Reader) (map[string]float64, error) {
	read, err := ParseTraefikMetrics(r)
	if err != nil {
		return nil, err
	}
	m := read.Services
	out := m.Visits()
	for svc, s := range m {
		if s.Requests == 0 && s.Visits == 0 && (s.Buckets != nil || s.Bytes) {
			delete(out, svc) // only in the histogram or bytes: no counter line
		}
	}
	return out, nil
}

// parseLabels reads name="value",... with Prometheus escapes (\\, \", \n).
func parseLabels(s string) (map[string]string, bool) {
	out := map[string]string{}
	for {
		s = strings.TrimLeft(s, " ,")
		if s == "" {
			return out, true
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 || len(s) < eq+2 || s[eq+1] != '"' {
			return nil, false
		}
		name := strings.TrimSpace(s[:eq])
		s = s[eq+2:]
		var b strings.Builder
		closed := false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				default:
					b.WriteByte(s[i])
				}
				continue
			}
			if c == '"' {
				s, closed = s[i+1:], true
				break
			}
			b.WriteByte(c)
		}
		if !closed {
			return nil, false
		}
		out[name] = b.String()
	}
}

// MetricsReader reads Traefik's metrics once.
type MetricsReader func(ctx context.Context) (TraefikRead, error)

// TraefikScrape is a MetricsReader over Traefik's metrics at url
// (http://traefik-metrics.kube-system.svc:9100/metrics on the box).
func TraefikScrape(url string, client *http.Client) MetricsReader {
	return traefikScrape(url, client, model.TrafficMaxMetricsBytes)
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// traefikScrape is TraefikScrape with a limit on the body: a body longer
// than limit is cut there and the read marked capped and too big.
func traefikScrape(url string, client *http.Client, limit int64) MetricsReader {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context) (TraefikRead, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return TraefikRead{}, err
		}
		req.Header.Set("Accept", "text/plain")
		resp, err := client.Do(req)
		if err != nil {
			return TraefikRead{}, errors.New("Traefik's metrics could not be reached")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return TraefikRead{}, fmt.Errorf("Traefik's metrics answered %d", resp.StatusCode)
		}
		body := &countingReader{r: io.LimitReader(resp.Body, limit+1)}
		read, err := ParseTraefikMetrics(body)
		if err != nil {
			return TraefikRead{}, err
		}
		if body.n > limit {
			read.Capped, read.TooBig = true, true
		}
		return read, nil
	}
}

// TraefikRequests is a RequestCounter that reads Traefik's metrics at url.
func TraefikRequests(url string, client *http.Client) RequestCounter {
	read := TraefikScrape(url, client)
	return func(ctx context.Context) (map[string]float64, error) {
		m, err := read(ctx)
		if err != nil {
			return nil, err
		}
		return m.Services.Visits(), nil
	}
}
