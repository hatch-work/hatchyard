package gateway

// Reading Traefik's request counters, the idle signal of sleeping apps
// (sleep.go). Traefik serves Prometheus text on its metrics port; the
// installer turns on its per-service labels and a Service in front of it
// (internal/cluster, TraefikACME). Only one family is read:
//
//	traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 42
//
// summed per service over everything but HEAD and OPTIONS, which uptime
// checks and browsers' pre-flight requests use and no person does.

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
)

// traefikRequestsFamily is the counter read.
const traefikRequestsFamily = "traefik_service_requests_total"

// maxMetricsBody bounds one read of Traefik's metrics.
const maxMetricsBody = 16 << 20

// notVisits are the methods that never count as a visit.
var notVisits = map[string]bool{"HEAD": true, "OPTIONS": true}

// ParseServiceRequests sums traefik_service_requests_total per service
// from Prometheus text, leaving out HEAD and OPTIONS. Services are named
// as Traefik's Ingress provider names them, without the "@kubernetes"
// provider suffix. Other families, comments and lines it cannot read are
// skipped. A body with no line of the family that names a service is an
// error: Traefik's per-service labels are off, so traffic cannot be seen,
// and no app may be put to sleep. (On a box the agent's own calls to the
// gateway pass Traefik every minute, so the family is never empty there.)
func ParseServiceRequests(r io.Reader) (map[string]float64, error) {
	out := map[string]float64{}
	seen := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		rest, ok := strings.CutPrefix(line, traefikRequestsFamily)
		if !ok || !strings.HasPrefix(rest, "{") {
			continue
		}
		end := strings.LastIndex(rest, "}")
		if end < 0 {
			continue
		}
		labels, ok := parseLabels(rest[1:end])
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
		seen = true
		if notVisits[strings.ToUpper(labels["method"])] {
			continue
		}
		out[svc] += v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("Traefik's metrics could not be read: %v", err)
	}
	if !seen {
		return nil, errors.New("Traefik's metrics count no requests per service; its service labels may be off (hatchyard upgrade turns them on)")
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

// TraefikRequests is a RequestCounter that reads Traefik's metrics at url
// (http://traefik-metrics.kube-system.svc:9100/metrics on the box).
func TraefikRequests(url string, client *http.Client) RequestCounter {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context) (map[string]float64, error) {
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
		body := io.LimitReader(resp.Body, maxMetricsBody)
		return ParseServiceRequests(body)
	}
}
