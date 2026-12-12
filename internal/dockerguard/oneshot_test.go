package dockerguard

import (
	"strings"
	"testing"
)

func netguardProfile() Profile {
	return Profile{Kind: KindNetguard, App: AppHatchyard, Images: []string{ownImage}, User: "0:0"}
}

func goodNetguard() ContainerSpec {
	s := goodPrepare()
	s.Name = "hy-netguard"
	s.Labels = map[string]string{LabelManaged: ManagedValue, LabelApp: AppHatchyard, LabelRole: RoleNetguard}
	s.HostConfig.NetworkMode = "host"
	s.HostConfig.Mounts = nil
	s.HostConfig.CapAdd = []string{"NET_ADMIN"}
	s.Entrypoint = []string{"hatchyard", "netguard"}
	s.Cmd = []string{"apply", "--range", "10.200.0.0/16", "--subnet", "10.200.0.32/27"}
	return s
}

const backupVolume = "hy-" + testApp + "-backup"

func backupProfile() Profile {
	return Profile{Kind: KindBackup, App: testApp, Volumes: []string{"hy-" + testApp + "-v-data", backupVolume},
		Writable: []string{backupVolume}, Images: []string{ownImage}, User: "0:0"}
}

func goodBackup() ContainerSpec {
	s := goodPrepare()
	s.Name = "hy-" + testApp + "-backup"
	s.Labels[LabelRole] = RoleBackup
	s.HostConfig.Mounts = []Mount{
		{Type: "volume", Source: "hy-" + testApp + "-v-data", Target: "/v/data", ReadOnly: true},
		{Type: "volume", Source: backupVolume, Target: "/backup"},
	}
	s.HostConfig.CapAdd = []string{"DAC_READ_SEARCH"}
	return s
}

func TestOneShotShapes(t *testing.T) {
	if err := Check(goodNetguard(), netguardProfile()); err != nil {
		t.Errorf("netguard: %v", err)
	}
	if err := Check(goodBackup(), backupProfile()); err != nil {
		t.Errorf("backup: %v", err)
	}
}

func TestNetguardRefusals(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ContainerSpec, *Profile)
		want string
	}{
		{"bridge", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "bridge" }, "host's network, not"},
		{"net raw", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"NET_ADMIN", "NET_RAW"} }, "NET_RAW"},
		{"sys admin", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"SYS_ADMIN"} }, "SYS_ADMIN"},
		{"volume", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = []Mount{{Type: "volume", Source: "hy-" + testApp + "-v-data", Target: "/v"}}
		}, "not one of its own"},
		{"writable root", func(s *ContainerSpec, _ *Profile) { s.HostConfig.ReadonlyRootfs = false }, "read-only root"},
		{"restarted", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.RestartPolicy = &RestartPolicy{Name: "unless-stopped"}
		}, "never restarted"},
		{"an app's label", func(s *ContainerSpec, p *Profile) { s.Labels[LabelApp], p.App = testApp, testApp }, "netguard container's"},
		{"role", func(s *ContainerSpec, _ *Profile) { s.Labels[LabelRole] = RolePrepare }, "netguard container's"},
		{"recipe image", func(s *ContainerSpec, _ *Profile) { s.Image = testImage }, "verified with"},
		{"not root", func(_ *ContainerSpec, p *Profile) { p.User = "1000:1000" }, "0:0 only"},
		{"privileged", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Privileged = true }, "privileged"},
		{"pid host", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PidMode = "host" }, "share processes"},
		{"another program", func(s *ContainerSpec, _ *Profile) { s.Entrypoint = []string{"/bin/sh", "-c"} }, "not hatchyard netguard"},
		{"no entrypoint", func(s *ContainerSpec, _ *Profile) { s.Entrypoint = nil }, "not hatchyard netguard"},
		{"another subcommand", func(s *ContainerSpec, _ *Profile) { s.Entrypoint = []string{"hatchyard", "volume-prepare"} }, "not hatchyard netguard"},
		{"shell in args", func(s *ContainerSpec, _ *Profile) { s.Cmd = []string{"apply", "--range", "10.0.0.0/8;sh"} }, "not one of its subcommands"},
		{"unknown flag", func(s *ContainerSpec, _ *Profile) { s.Cmd = []string{"apply", "--iptables-bin", "/tmp/x"} }, "not one of its subcommands"},
		{"no subcommand", func(s *ContainerSpec, _ *Profile) { s.Cmd = nil }, "no subcommand"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, p := goodNetguard(), netguardProfile()
			c.mut(&s, &p)
			err := Check(s, p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal mentioning %q", err, c.want)
			}
		})
	}
	// Only netguard may have the host's network.
	for _, mk := range []func() (ContainerSpec, Profile){
		func() (ContainerSpec, Profile) { return goodApp(), appProfile() },
		func() (ContainerSpec, Profile) { return goodPrepare(), prepareProfile() },
		func() (ContainerSpec, Profile) { return goodBackup(), backupProfile() },
	} {
		s, p := mk()
		s.HostConfig.NetworkMode = "host"
		if err := Check(s, p); err == nil || !strings.Contains(err.Error(), "host's network") {
			t.Errorf("%s on the host's network: %v", p.Kind, err)
		}
	}
}

func TestBackupRefusals(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ContainerSpec, *Profile)
		want string
	}{
		{"app volume writable", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Mounts[0].ReadOnly = false }, "read-write"},
		{"another app's volume", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts[0].Source = "hy-ffffffffffffffffffffffffffffffff-v-data"
		}, "not one of its own"},
		{"network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "hy-front" }, "not its own (none)"},
		{"dac override", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"DAC_OVERRIDE"} }, "DAC_OVERRIDE"},
		{"chown", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"CHOWN"} }, "CHOWN"},
		{"writable root", func(s *ContainerSpec, _ *Profile) { s.HostConfig.ReadonlyRootfs = false }, "read-only root"},
		{"bind", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "bind", Source: "/", Target: "/host"})
		}, "from the host"},
		{"role", func(s *ContainerSpec, _ *Profile) { s.Labels[LabelRole] = RoleApp }, "backup helper's"},
		{"recipe image", func(s *ContainerSpec, _ *Profile) { s.Image = testImage }, "verified with"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, p := goodBackup(), backupProfile()
			c.mut(&s, &p)
			err := Check(s, p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal mentioning %q", err, c.want)
			}
		})
	}
}
