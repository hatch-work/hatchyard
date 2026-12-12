package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestVolumePrepareRefuses(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--uid", "1000", "--gid", "1000"},
		{"--uid", "0", "--gid", "0", "/v/hy-x"},
		{"--uid", "1000", "--gid", "1000", "/etc"},
		{"--uid", "1000", "--gid", "1000", "/v"},
		{"--uid", "1000", "--gid", "1000", "/v/../etc"},
		{"--uid", "1000", "--gid", "1000", "/v/a/b"},
		{"--uid", "1000", "--gid", "1000", "v/hy-x"},
	} {
		var out, errb bytes.Buffer
		if code := Run(append([]string{"volume-prepare"}, args...), &out, &errb); code == 0 {
			t.Errorf("%q: exit 0", args)
		}
	}
}

func TestNetguardCommand(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"netguard"}, 2},
		{[]string{"netguard", "flush"}, 1},
		{[]string{"netguard", "apply", "--range", "nonsense"}, 1},
		{[]string{"netguard", "apply", "--range", "10.200.0.0/16", "--subnet", "x"}, 1},
		{[]string{"netguard", "apply", "--range", "203.0.113.0/24"}, 1},
	} {
		var out, errb bytes.Buffer
		if code := Run(c.args, &out, &errb); code != c.code {
			t.Errorf("%q: exit %d, want %d (%s)", c.args, code, c.code, errb.String())
		}
	}
	if _, err := runProgram(context.Background(), nil, "sh", "-c", "id"); err == nil || !strings.Contains(err.Error(), "only iptables") {
		t.Errorf("runProgram ran a shell: %v", err)
	}
}
