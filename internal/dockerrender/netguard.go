package dockerrender

import (
	"fmt"
	"regexp"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

// NetguardName is the one-shot netguard container's name.
const NetguardName = "hy-netguard"

// netguardArgRe is every word netguard is given: its subcommands, flags and
// ranges. Nothing else reaches its command line.
var netguardArgRe = regexp.MustCompile(`^(apply|check|remove|routes|--range|--subnet|[0-9a-f.:]{2,39}/[0-9]{1,3})$`)

// NetguardContainer is the one-shot netguard container (spec section 4.5):
// Hatchyard's own image running "hatchyard netguard <args>" on the host's
// network, as root with NET_ADMIN only.
func NetguardContainer(image string, args []string) (Container, error) {
	if len(args) == 0 {
		return Container{}, fmt.Errorf("dockerrender: netguard needs a subcommand")
	}
	for _, a := range args {
		if !netguardArgRe.MatchString(a) {
			return Container{}, fmt.Errorf("dockerrender: %q is not a netguard argument", a)
		}
	}
	s := dockerguard.ContainerSpec{
		Name:       NetguardName,
		User:       "0:0",
		Image:      image,
		Entrypoint: []string{"hatchyard", "netguard"},
		Cmd:        append([]string(nil), args...),
		Labels:     labels(dockerguard.AppHatchyard, dockerguard.RoleNetguard, nil),
	}
	h := &s.HostConfig
	h.NetworkMode = "host"
	h.RestartPolicy = &dockerguard.RestartPolicy{Name: "no"}
	h.CapDrop = []string{"ALL"}
	h.CapAdd = []string{"NET_ADMIN"}
	h.SecurityOpt = []string{"no-new-privileges:true"}
	h.ReadonlyRootfs = true
	h.LogConfig = &dockerguard.LogConfig{Type: "json-file", Config: map[string]string{"max-size": LogMaxSize, "max-file": LogMaxFiles}}
	h.NanoCPUs, h.Memory, h.MemorySwap = prepareCPU, prepareMemory, prepareMemory
	h.PidsLimit = new(int64)
	*h.PidsLimit = preparePids
	p := dockerguard.Profile{Kind: dockerguard.KindNetguard, App: dockerguard.AppHatchyard, Images: []string{image}, User: "0:0"}
	if err := dockerguard.Check(s, p); err != nil {
		return Container{}, err
	}
	return Container{Name: s.Name, Spec: s, Profile: p}, nil
}
