package cluster

// The checks that keep the cookie filter on only when Traefik really built
// it, and the record of what Traefik showed when it did not.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/cluster/cookieguard"
)

// cookieGuardBuildWait is how long a restarted Traefik gets to load the
// plugin and build the filter once it routes requests again.
const cookieGuardBuildWait = 2 * time.Minute

// traefikPodSelector picks the Traefik pods of k3s's chart.
const traefikPodSelector = "app.kubernetes.io/name=traefik"

// podLogLimit caps how much of one pod's log is read.
const podLogLimit = 8 << 20

// ansiCode matches the colour codes in Traefik's default log format.
var ansiCode = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// guardLog is what one Traefik pod's log says about the cookie filter.
type guardLog struct {
	// loaded: Traefik loaded its plugins ("Plugins loaded.").
	loaded bool
	// built: the plugin wrote that Traefik built the filter for the zone.
	built bool
	// failure is a line that means the filter cannot work: the plugins
	// failed to load, building the middleware failed, or an error about
	// the middleware came after it was built.
	failure string
	// early is the last error about the middleware from before the filter
	// was built. Traefik logs these while it starts: it builds the entry
	// points' routers before its Kubernetes provider has read the
	// Middleware, so they are not a failure by themselves.
	early string
}

// readGuardLog reads a Traefik log for the cookie filter for zone.
func readGuardLog(log, zone string) guardLog {
	var g guardLog
	on := cookieguard.OnLine(strings.ToLower(strings.Trim(strings.TrimSpace(zone), ".")))
	ref := strings.ToLower(cookieGuardRef)
	for _, raw := range strings.Split(ansiCode.ReplaceAllString(log, ""), "\n") {
		line := strings.TrimSpace(raw)
		l := strings.ToLower(line)
		switch {
		case line == "":
		case strings.Contains(l, "plugins are disabled") || strings.Contains(l, "failed to create plugin builder"):
			if g.failure == "" {
				g.failure = line
			}
		case strings.HasPrefix(line, "cookieguard ") && strings.Contains(line, on):
			g.built = true
		case strings.Contains(l, "plugins loaded"):
			g.loaded = true
		case (strings.Contains(l, ref) || strings.Contains(l, cookieGuardName)) && (strings.Contains(l, "error") || strings.Contains(l, " err ")):
			switch {
			case g.failure != "":
			case strings.Contains(l, "plugin:") || strings.Contains(l, "invalid middleware") || g.built:
				g.failure = line
			default:
				g.early = line
			}
		}
	}
	return g
}

// shortLine is line cut to a length that fits in a sentence.
func shortLine(line string) string {
	if len(line) > 300 {
		return line[:300] + "…"
	}
	return line
}

// waitCookieGuardBuilt waits up to k.guardWait for the log of every running
// Traefik pod to show the plugins loaded and the cookie filter built for
// zone. It stops at once on a line that means the filter cannot work.
// Errors about the middleware from before it was built are the startup
// race readGuardLog describes; they count only if the filter never gets
// built, to explain why.
func (k *Kube) waitCookieGuardBuilt(ctx context.Context, zone string) error {
	deadline := time.NewTimer(k.guardWait)
	defer deadline.Stop()
	t := time.NewTicker(k.poll)
	defer t.Stop()
	for {
		done, err := k.cookieGuardBuilt(ctx, zone)
		if done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return err
		case <-t.C:
		}
	}
}

// cookieGuardBuilt checks the running Traefik pods once. done with a nil
// error: every pod built the filter. done with an error: a pod's log shows
// it cannot work. Not done: the error says what is still missing.
func (k *Kube) cookieGuardBuilt(ctx context.Context, zone string) (bool, error) {
	pods, err := k.typed.CoreV1().Pods(traefikNamespace).List(ctx, metav1.ListOptions{LabelSelector: traefikPodSelector})
	if err != nil {
		return false, fmt.Errorf("could not list Traefik's pods to read their log: %s", apiReason(err))
	}
	read := 0
	var missing error
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		limit := int64(podLogLimit)
		log, err := k.readTraefikLog(ctx, p.Name, &corev1.PodLogOptions{LimitBytes: &limit})
		if err != nil {
			missing = fmt.Errorf("could not read the log of Traefik's pod %s: %s", p.Name, apiReason(err))
			continue
		}
		read++
		g := readGuardLog(log, zone)
		switch {
		case g.failure != "":
			return true, fmt.Errorf("the log of Traefik's pod %s reports: %s", p.Name, shortLine(g.failure))
		case !g.loaded && !g.built:
			missing = fmt.Errorf("the log of Traefik's pod %s does not say it loaded its plugins (no \"Plugins loaded.\" line) within %s", p.Name, k.guardWait)
		case !g.built && g.early != "":
			missing = fmt.Errorf("Traefik's pod %s loaded the plugin but did not build the filter within %s; its last error about it: %s", p.Name, k.guardWait, shortLine(g.early))
		case !g.built:
			missing = fmt.Errorf("Traefik's pod %s loaded the plugin but did not build the filter within %s (no \"cookieguard …%s\" line in its log)", p.Name, k.guardWait, cookieguard.OnLine(zone))
		}
	}
	if missing != nil {
		return false, missing
	}
	if read == 0 {
		return false, fmt.Errorf("no running Traefik pod was found to read its log within %s", k.guardWait)
	}
	return true, nil
}

// readTraefikLog reads a Traefik pod's log.
func (k *Kube) readTraefikLog(ctx context.Context, pod string, opts *corev1.PodLogOptions) (string, error) {
	if k.podLog != nil {
		b, err := k.podLog(ctx, traefikNamespace, pod, opts)
		return string(b), err
	}
	b, err := k.typed.CoreV1().Pods(traefikNamespace).GetLogs(pod, opts).DoRaw(ctx)
	return string(b), err
}

// evidenceLogLines caps the log lines kept for each pod in the evidence.
const evidenceLogLines = 1500

// cookieGuardEvidence is what the cluster shows about Traefik with the
// cookie filter on, for the error when turning it on fails: the Traefik
// Deployment's state; each Traefik pod's image, working directory,
// arguments, mounts, events and full log (and its previous container's log
// after a restart); the Middleware and its events; and the plugin
// ConfigMap's files. It is read before the rollback replaces those pods.
// What cannot be read is named in place, so it never fails.
func (k *Kube) cookieGuardEvidence(ctx context.Context) string {
	var b strings.Builder
	b.WriteString("What the cluster showed with the cookie filter on, before Traefik was put back:\n")
	events := k.kubeSystemEvents(ctx)

	if d, err := k.typed.AppsV1().Deployments(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{}); err != nil {
		fmt.Fprintf(&b, "\nDeployment %s/%s: could not read it: %s\n", traefikNamespace, traefikName, apiReason(err))
	} else {
		fmt.Fprintf(&b, "\nDeployment %s/%s: generation %d (seen %d), %d replicas, %d updated, %d ready, %d available\n",
			traefikNamespace, traefikName, d.Generation, d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas)
		for _, c := range d.Status.Conditions {
			fmt.Fprintf(&b, "  condition %s=%s: %s %s\n", c.Type, c.Status, c.Reason, c.Message)
		}
	}

	pods, err := k.typed.CoreV1().Pods(traefikNamespace).List(ctx, metav1.ListOptions{LabelSelector: traefikPodSelector})
	switch {
	case err != nil:
		fmt.Fprintf(&b, "\nTraefik's pods: could not list them: %s\n", apiReason(err))
	case len(pods.Items) == 0:
		b.WriteString("\nTraefik's pods: none found\n")
	default:
		for _, p := range pods.Items {
			k.podEvidence(ctx, &b, p, events)
		}
	}

	if mapping, err := k.mapper.RESTMapping(schema.GroupKind{Group: middlewareGV.Group, Kind: "Middleware"}, middlewareGV.Version); err != nil {
		b.WriteString("\nMiddleware: this cluster has no Middleware kind\n")
	} else if mw, err := k.dyn.Resource(mapping.Resource).Namespace(traefikNamespace).Get(ctx, cookieGuardName, metav1.GetOptions{}); err != nil {
		fmt.Fprintf(&b, "\nMiddleware %s/%s: could not read it: %s\n", traefikNamespace, cookieGuardName, apiReason(err))
	} else {
		mw = mw.DeepCopy()
		unstructured.RemoveNestedField(mw.Object, "metadata", "managedFields")
		y, _ := sigsyaml.Marshal(mw.Object)
		fmt.Fprintf(&b, "\nMiddleware %s/%s:\n%s", traefikNamespace, cookieGuardName, indent(string(y), "  "))
	}
	writeEvents(&b, "  ", events, "Middleware", cookieGuardName)

	if cm, err := k.typed.CoreV1().ConfigMaps(traefikNamespace).Get(ctx, cookieGuardConfigMap, metav1.GetOptions{}); err != nil {
		fmt.Fprintf(&b, "\nConfigMap %s/%s: could not read it: %s\n", traefikNamespace, cookieGuardConfigMap, apiReason(err))
	} else {
		names := make([]string, 0, len(cm.Data))
		for n := range cm.Data {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintf(&b, "\nConfigMap %s/%s (the plugin's files; Traefik reads them from /plugins-local/src/%s/):\n", traefikNamespace, cookieGuardConfigMap, cookieguard.ModuleName)
		for _, n := range names {
			fmt.Fprintf(&b, "  %s: %d bytes\n", n, len(cm.Data[n]))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// podEvidence writes what one Traefik pod shows to b.
func (k *Kube) podEvidence(ctx context.Context, b *strings.Builder, p corev1.Pod, events []corev1.Event) {
	ready := "not ready"
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			ready = "ready"
		}
	}
	gone := ""
	if p.DeletionTimestamp != nil {
		gone = ", being removed"
	}
	started := "not started"
	if p.Status.StartTime != nil {
		started = "started " + p.Status.StartTime.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(b, "\nTraefik pod %s: %s, %s, %s%s\n", p.Name, p.Status.Phase, ready, started, gone)
	if v := p.Annotations[cookieGuardAnnotation]; v != "" {
		fmt.Fprintf(b, "  %s: %s (this build's plugin: %s)\n", cookieGuardAnnotation, v, cookieguard.Hash())
	}
	restarts := map[string]int32{}
	for _, cs := range p.Status.ContainerStatuses {
		restarts[cs.Name] = cs.RestartCount
		state := "waiting"
		switch {
		case cs.State.Running != nil:
			state = "running"
		case cs.State.Terminated != nil:
			state = fmt.Sprintf("ended (%s, exit %d)", cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
		case cs.State.Waiting != nil:
			state = "waiting (" + cs.State.Waiting.Reason + ": " + cs.State.Waiting.Message + ")"
		}
		fmt.Fprintf(b, "  container %s: %s, %d restarts\n", cs.Name, state, cs.RestartCount)
	}
	volumes := map[string]string{}
	for _, v := range p.Spec.Volumes {
		switch {
		case v.ConfigMap != nil:
			volumes[v.Name] = "ConfigMap " + v.ConfigMap.Name
		case v.EmptyDir != nil:
			volumes[v.Name] = "empty dir"
		case v.PersistentVolumeClaim != nil:
			volumes[v.Name] = "claim " + v.PersistentVolumeClaim.ClaimName
		case v.Secret != nil:
			volumes[v.Name] = "Secret " + v.Secret.SecretName
		}
	}
	for _, c := range p.Spec.Containers {
		dir := c.WorkingDir
		if dir == "" {
			dir = "the image's (/ for Traefik's image)"
		}
		fmt.Fprintf(b, "  container %s: image %s, working directory %s\n", c.Name, c.Image, dir)
		if len(c.Command) > 0 {
			fmt.Fprintf(b, "    command: %s\n", strings.Join(c.Command, " "))
		}
		b.WriteString("    args:\n")
		for _, a := range c.Args {
			fmt.Fprintf(b, "      %s\n", a)
		}
		b.WriteString("    mounts:\n")
		for _, m := range c.VolumeMounts {
			src := volumes[m.Name]
			if src == "" {
				src = "volume " + m.Name
			}
			ro := ""
			if m.ReadOnly {
				ro = ", read-only"
			}
			fmt.Fprintf(b, "      %s from %s%s\n", m.MountPath, src, ro)
		}
	}
	writeEvents(b, "  ", events, "Pod", p.Name)
	for _, c := range p.Spec.Containers {
		limit := int64(podLogLimit)
		log, err := k.readTraefikLog(ctx, p.Name, &corev1.PodLogOptions{Container: c.Name, LimitBytes: &limit})
		writeLog(b, "log of container "+c.Name, log, err)
		if restarts[c.Name] > 0 {
			log, err := k.readTraefikLog(ctx, p.Name, &corev1.PodLogOptions{Container: c.Name, Previous: true, LimitBytes: &limit})
			writeLog(b, "log of container "+c.Name+" before its last restart", log, err)
		}
	}
}

// writeLog writes a pod log, without colour codes, cut to its last
// evidenceLogLines lines.
func writeLog(b *strings.Builder, title, log string, err error) {
	if err != nil {
		fmt.Fprintf(b, "  %s: could not read it: %s\n", title, apiReason(err))
		return
	}
	lines := strings.Split(strings.TrimRight(ansiCode.ReplaceAllString(log, ""), "\n"), "\n")
	cut := ""
	if len(lines) > evidenceLogLines {
		cut = fmt.Sprintf(", the first %d left out", len(lines)-evidenceLogLines)
		lines = lines[len(lines)-evidenceLogLines:]
	}
	fmt.Fprintf(b, "  %s (%d lines%s):\n", title, len(lines), cut)
	for _, l := range lines {
		fmt.Fprintf(b, "    %s\n", l)
	}
}

// kubeSystemEvents are the events in Traefik's namespace, oldest first; nil
// when they cannot be read.
func (k *Kube) kubeSystemEvents(ctx context.Context) []corev1.Event {
	list, err := k.typed.CoreV1().Events(traefikNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	ev := list.Items
	sort.SliceStable(ev, func(i, j int) bool { return eventTime(ev[i]).Before(eventTime(ev[j])) })
	return ev
}

// eventTime is when an event last happened.
func eventTime(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

// writeEvents writes the events about the object kind/name.
func writeEvents(b *strings.Builder, prefix string, events []corev1.Event, kind, name string) {
	n := 0
	for _, e := range events {
		if e.InvolvedObject.Kind != kind || e.InvolvedObject.Name != name {
			continue
		}
		if n == 0 {
			fmt.Fprintf(b, "%sevents:\n", prefix)
		}
		n++
		fmt.Fprintf(b, "%s  %s %s %s (x%d): %s\n", prefix, eventTime(e).UTC().Format(time.RFC3339), e.Type, e.Reason, max(e.Count, 1), strings.TrimSpace(e.Message))
	}
	if n == 0 {
		fmt.Fprintf(b, "%sevents: none\n", prefix)
	}
}

// indent puts prefix before every line of s.
func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n") + "\n"
}
