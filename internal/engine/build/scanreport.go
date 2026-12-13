package build

import (
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// The scan Job runs trivy once, to JSON, and then has trivy itself turn
// that JSON into three things (trivy convert, no second scan):
//
//   - the table, for people reading the build log;
//   - the counts, as the container's termination message: one line
//     "hatchyard-scan v1 C=2 F=1 H=3 M=0 L=0 U=0 sC=1 sH=0 sO=0"
//     (vulnerabilities by severity, C those CRITICAL ones without a fixed
//     version and F those with one; sC, sH and sO the CRITICAL, HIGH and
//     other secrets). It is small and complete
//     whatever the size of the report, so what blocks never rests on a
//     log that may be cut;
//   - the vulnerability list, as the log's last line: "hatchyard-vulns"
//     then seven Go-quoted strings per finding (target, id, package,
//     installed, fixed, severity, advisory URL), then "end". A list cut
//     by the log's size limit has no "end" and reads as truncated.
//
// Secrets are only ever counted: no text of a secret finding is printed
// by either template.
const (
	scanSummaryPrefix = "hatchyard-scan v1"
	scanVulnsPrefix   = "hatchyard-vulns"
	scanVulnsEnd      = "end"
	// scanReportFile is trivy's JSON report inside the scan pod.
	scanReportFile = "/tmp/hatchyard-scan.json"
)

// scanLettersTemplate prints one letter per finding: C/F (CRITICAL without
// or with a fixed version), H, M, L, U for vulnerabilities (the first
// letter of the severity; an empty one reads as U), and c, h or o for a
// CRITICAL, HIGH or other secret.
const scanLettersTemplate = `{{range .Results}}` +
	`{{range .Vulnerabilities}}{{if eq .Severity "CRITICAL"}}{{if .FixedVersion}}F{{else}}C{{end}}{{else}}{{printf "%.1s" (print .Severity "U")}}{{end}}{{end}}` +
	`{{range .Secrets}}{{if eq .Severity "CRITICAL"}}c{{else if eq .Severity "HIGH"}}h{{else}}o{{end}}{{end}}` +
	`{{end}}`

// scanVulnsTemplate prints the vulnerability list as one line.
const scanVulnsTemplate = scanVulnsPrefix + `{{range .Results}}{{$t := .Target}}{{range .Vulnerabilities}}` +
	`{{printf " %q %q %q %q %q %q %q" $t .VulnerabilityID .PkgName .InstalledVersion .FixedVersion .Severity .PrimaryURL}}` +
	`{{end}}{{end}} ` + scanVulnsEnd + "\n"

// scanScript is the scan container's program. The image reference is its
// first argument, never part of the script; the templates come from the
// environment. trivy exits 0 on findings: what blocks is decided from the
// counts, under the install's policy, by whoever reads them. A scan that
// cannot run fails the Job.
const scanScript = `set -eu
trivy image --image-src=remote --insecure --no-progress --scanners=vuln,secret --exit-code=0 \
  --cache-dir=/tmp/trivy --timeout=10m --format=json --output=` + scanReportFile + ` "$1"
trivy convert --quiet --format=table ` + scanReportFile + `
letters=$(trivy convert --quiet --format=template --template="$HATCHYARD_LETTERS" ` + scanReportFile + `)
n() { printf '%s' "$letters" | tr -cd "$1" | wc -c | tr -d ' '; }
printf '` + scanSummaryPrefix + ` C=%s F=%s H=%s M=%s L=%s U=%s sC=%s sH=%s sO=%s\n' \
  "$(n C)" "$(n F)" "$(n H)" "$(n M)" "$(n L)" "$(n U)" "$(n c)" "$(n h)" "$(n o)" > ` + terminationLog + `
trivy convert --quiet --format=template --template="$HATCHYARD_VULNS" ` + scanReportFile + `
`

// ScanCounts are a scan's findings by severity. Critical counts every
// CRITICAL vulnerability, CriticalFixed those with a fixed version.
type ScanCounts struct {
	Critical, CriticalFixed, High, Medium, Low, Unknown int
	// Secrets by severity: CRITICAL, HIGH, and the rest.
	SecretsCritical, SecretsHigh, SecretsOther int
}

// Vulnerabilities is every vulnerability counted.
func (c ScanCounts) Vulnerabilities() int {
	return c.Critical + c.High + c.Medium + c.Low + c.Unknown
}

// Secrets is every secret counted.
func (c ScanCounts) Secrets() int { return c.SecretsCritical + c.SecretsHigh + c.SecretsOther }

// Blocks reports whether the install's policy (scans.block_on) stops the
// deploy for these findings: critical, a CRITICAL vulnerability or secret;
// high, also a HIGH one; none (and an empty policy, the default), never.
func (c ScanCounts) Blocks(blockOn string) bool {
	switch blockOn {
	case "critical":
		return c.Critical > 0 || c.SecretsCritical > 0
	case "high":
		return c.Critical > 0 || c.SecretsCritical > 0 || c.High > 0 || c.SecretsHigh > 0
	}
	return false
}

// ParseScanSummary reads the counts line the scan container writes as its
// termination message; ok is false when there is none or it is not whole.
func ParseScanSummary(msg string) (c ScanCounts, ok bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	rest, found := strings.CutPrefix(line, scanSummaryPrefix+" ")
	if !found {
		return ScanCounts{}, false
	}
	fields := map[string]*int{"C": &c.Critical, "F": &c.CriticalFixed, "H": &c.High, "M": &c.Medium, "L": &c.Low, "U": &c.Unknown,
		"sC": &c.SecretsCritical, "sH": &c.SecretsHigh, "sO": &c.SecretsOther}
	seen := 0
	for _, f := range strings.Fields(rest) {
		k, v, _ := strings.Cut(f, "=")
		p, known := fields[k]
		n, err := strconv.Atoi(v)
		if !known || err != nil || n < 0 {
			return ScanCounts{}, false
		}
		*p = n
		seen++
	}
	if seen != len(fields) {
		return ScanCounts{}, false
	}
	// The letters count C and F apart; Critical is all of them.
	c.Critical += c.CriticalFixed
	return c, true
}

// PodScanSummary reads the counts from a scan pod's trivy container.
func PodScanSummary(pod *corev1.Pod) (ScanCounts, bool) {
	if pod == nil {
		return ScanCounts{}, false
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == "trivy" && s.State.Terminated != nil {
			return ParseScanSummary(s.State.Terminated.Message)
		}
	}
	return ScanCounts{}, false
}

// ScanVuln is one vulnerability as the scan prints it, unchecked: the
// gateway checks and caps it when the scan result is stored.
type ScanVuln struct {
	Target, ID, Package, Installed, Fixed, Severity, URL string
}

// maxParsedVulns bounds what one log yields, whatever it holds.
const maxParsedVulns = 5000

// ParseScanVulns reads the vulnerability list from a scan's log: the last
// line that starts with the list's marker. found is false when the log
// has no list (an older scan Job, or a log cut before it); cut is true when
// the list did not end whole (the log's size limit) or was longer than
// this reads.
func ParseScanVulns(log string) (vulns []ScanVuln, found, cut bool) {
	line := ""
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), scanVulnsPrefix) {
			line = strings.TrimSpace(l)
			found = true
		}
	}
	if !found {
		return nil, false, false
	}
	rest := strings.TrimPrefix(line, scanVulnsPrefix)
	vulns = []ScanVuln{}
	for {
		rest = strings.TrimLeft(rest, " ")
		if rest == scanVulnsEnd {
			return vulns, true, false
		}
		var f [7]string
		for i := range f {
			rest = strings.TrimLeft(rest, " ")
			q, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return vulns, true, true
			}
			f[i], _ = strconv.Unquote(q)
			rest = rest[len(q):]
		}
		if len(vulns) == maxParsedVulns {
			return vulns, true, true
		}
		vulns = append(vulns, ScanVuln{Target: f[0], ID: f[1], Package: f[2], Installed: f[3], Fixed: f[4], Severity: f[5], URL: f[6]})
	}
}
