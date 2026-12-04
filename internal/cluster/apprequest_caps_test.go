package cluster

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// rawApp answers with raw bytes, as many as the reader takes, and counts them.
func rawApp(k *Kube, head string, endless bool) *atomic.Int64 {
	var sent atomic.Int64
	k.podStream = func(ctx context.Context, ns, pod string, port int) (io.ReadWriteCloser, error) {
		near, far := net.Pipe()
		go func() {
			defer far.Close()
			// Take the request in the background; the answer may come first.
			go io.Copy(io.Discard, far)
			n, _ := io.WriteString(far, head)
			sent.Add(int64(n))
			for endless {
				n, err := io.WriteString(far, "X-Pad: "+strings.Repeat("a", 1000)+"\r\n")
				sent.Add(int64(n))
				if err != nil {
					return
				}
			}
		}()
		return near, nil
	}
	return &sent
}

func TestAppRequestCapsTheHeaders(t *testing.T) {
	ctx := context.Background()
	call := HTTPCall{Method: "GET", Path: "/"}
	// Header lines without end: the read stops at the cap.
	k, _ := appKube(chatNS(), appPod("chat-ready", true))
	sent := rawApp(k, "HTTP/1.1 200 OK\r\n", true)
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, call, 1<<20); err == nil || !strings.Contains(err.Error(), "bytes of headers") {
		t.Fatalf("endless headers: %v", err)
	}
	if n := sent.Load(); n > 2*maxAnswerHead {
		t.Fatalf("read %d bytes of headers", n)
	}
	// Too many header lines.
	var b strings.Builder
	b.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n")
	for i := range maxAnswerHeaders + 1 {
		b.WriteString("X-H" + strconv.Itoa(i) + ": 1\r\n")
	}
	b.WriteString("\r\n")
	k, _ = appKube(chatNS(), appPod("chat-ready", true))
	rawApp(k, b.String(), false)
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, call, 1<<20); err == nil || !strings.Contains(err.Error(), "headers, more than") {
		t.Fatalf("many headers: %v", err)
	}
	// A method outside the list is refused before anything is sent.
	if _, err := k.AppRequest(ctx, "app-chat", reqAppID, "chat", 8080, HTTPCall{Method: "CONNECT", Path: "/"}, 10); err == nil || !strings.Contains(err.Error(), "method") {
		t.Fatalf("CONNECT: %v", err)
	}
}
