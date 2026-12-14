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
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The families read.
const (
	traefikRequestsFamily = "traefik_service_requests_total"
	traefikDurationFamily = "traefik_service_request_duration_seconds_bucket"
	traefikBytesInFamily  = "traefik_service_requests_bytes_total"
	traefikBytesOutFamily = "traefik_service_responses_bytes_total"
)

// traefikFamilies are the families read; every other line is skipped.
var traefikFamilies = map[string]bool{
	traefikRequestsFamily: true, traefikDurationFamily: true,
	traefikBytesInFamily: true, traefikBytesOutFamily: true,
}

// seriesCapWarned makes the warning of a read cut at
// model.TrafficMaxSeries come once.
var seriesCapWarned atomic.Bool

// maxMetricsBody bounds one read of Traefik's metrics.
const maxMetricsBody = 16 << 20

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
}

// TraefikMetrics are the counters of every Traefik service, by service
// name without the "@kubernetes" provider suffix.
type TraefikMetrics map[string]*ServiceMetrics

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
// summed over its series (codes, methods, entry points). It reads at most
// model.TrafficMaxSeries series lines. Other families, comments
// and lines it cannot read are skipped. A body with no request counter
// that names a service is an error: Traefik's per-service labels are off,
// so traffic cannot be seen, and no app may be put to sleep. (On a box
// the agent's own calls to the gateway pass Traefik every minute, so the
// family is never empty there.)
func ParseTraefikMetrics(r io.Reader) (TraefikMetrics, error) {
	out := TraefikMetrics{}
	get := func(svc string) *ServiceMetrics {
		s := out[svc]
		if s == nil {
			s = &ServiceMetrics{}
			out[svc] = s
		}
		return s
	}
	seen := false
	series := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		family, rest, ok := strings.Cut(line, "{")
		if !ok || !traefikFamilies[family] {
			continue
		}
		if series++; series > model.TrafficMaxSeries {
			if !seriesCapWarned.Swap(true) {
				slog.Warn(fmt.Sprintf("Traefik's metrics hold more than %d series; the rest of each read is skipped", model.TrafficMaxSeries), "kind", "traffic")
			}
			break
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
		if family == traefikDurationFamily {
			le, err := strconv.ParseFloat(labels["le"], 64)
			if err != nil || math.IsNaN(le) || le < 0 {
				continue
			}
			s := get(svc)
			if s.Buckets == nil {
				s.Buckets = map[float64]float64{}
			}
			s.Buckets[le] += v
			continue
		}
		if family == traefikBytesInFamily || family == traefikBytesOutFamily {
			s := get(svc)
			s.Bytes = true
			if family == traefikBytesInFamily {
				s.BytesIn += v
			} else {
				s.BytesOut += v
			}
			continue
		}
		seen = true
		s := get(svc)
		s.Requests += v
		if strings.HasPrefix(labels["code"], "5") {
			s.Errors += v
		}
		if !notVisits[strings.ToUpper(labels["method"])] {
			s.Visits += v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("Traefik's metrics could not be read: %v", err)
	}
	if !seen {
		return nil, errors.New("Traefik's metrics count no requests per service; its service labels may be off (hatchyard upgrade turns them on)")
	}
	return out, nil
}

// ParseServiceRequests sums traefik_service_requests_total per service,
// leaving out HEAD and OPTIONS (ParseTraefikMetrics, Visits). A service
// with no such request is listed at 0.
func ParseServiceRequests(r io.Reader) (map[string]float64, error) {
	m, err := ParseTraefikMetrics(r)
	if err != nil {
		return nil, err
	}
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
type MetricsReader func(ctx context.Context) (TraefikMetrics, error)

// TraefikScrape is a MetricsReader over Traefik's metrics at url
// (http://traefik-metrics.kube-system.svc:9100/metrics on the box).
func TraefikScrape(url string, client *http.Client) MetricsReader {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context) (TraefikMetrics, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "text/plain")
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("Traefik's metrics could not be reached")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("Traefik's metrics answered %d", resp.StatusCode)
		}
		return ParseTraefikMetrics(io.LimitReader(resp.Body, maxMetricsBody))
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
		return m.Visits(), nil
	}
}
