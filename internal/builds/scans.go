package builds

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// scanReporter is the name the queue's scan results carry as their
// reporter (the console's "by"), as a pipeline's carry its key's name.
const scanReporter = "build queue"

// trivyCounts are what trivy's table output counts in an image: the
// findings of the severities the policy scans for.
type trivyCounts struct {
	critical, criticalFixed, high, secrets int
}

func (c trivyCounts) total() int { return c.critical + c.high + c.secrets }

var (
	// trivyTotal is a target's count line: "Total: 3 (HIGH: 2, CRITICAL: 1)".
	trivyTotal = regexp.MustCompile(`^Total: (\d+) \(([^)]*)\)`)
	trivySev   = regexp.MustCompile(`(CRITICAL|HIGH): (\d+)`)
	// trivyFixedCritical is a vulnerability row whose Status cell says a
	// fixed version exists: "│ CRITICAL │ fixed │".
	trivyFixedCritical = regexp.MustCompile(`│\s*CRITICAL\s*│\s*fixed\s*│`)
)

// countTrivy reads trivy's table output: each target's heading (a line
// underlined with "="), its "Total:" line, and the vulnerability rows. A
// heading that ends in "(secrets)" counts secrets. Text it does not know
// counts nothing, so a log in another format reads as no findings, and
// the verdict then rests on the scan's exit alone.
func countTrivy(log string) trivyCounts {
	var c trivyCounts
	prev, target := "", ""
	for _, line := range strings.Split(log, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		if len(s) >= 3 && strings.Trim(s, "=") == "" {
			target = prev
			continue
		}
		prev = s
		secrets := strings.HasSuffix(target, "(secrets)")
		if m := trivyTotal.FindStringSubmatch(s); m != nil {
			if secrets {
				n, _ := strconv.Atoi(m[1])
				c.secrets += n
				continue
			}
			for _, sm := range trivySev.FindAllStringSubmatch(m[2], -1) {
				n, _ := strconv.Atoi(sm[2])
				if sm[1] == "CRITICAL" {
					c.critical += n
				} else {
					c.high += n
				}
			}
			continue
		}
		if !secrets && trivyFixedCritical.MatchString(s) {
			c.criticalFixed++
		}
	}
	c.criticalFixed = min(c.criticalFixed, c.critical)
	return c
}

// scanOutcome is how a scan Job ended, in the words of a scan result.
type scanOutcome struct {
	// failed is a Job that failed; block is whether the policy blocks
	// (trivy exits 1 on a finding); cutShort is a scan that did not
	// finish (deadline, eviction).
	failed, block, cutShort bool
	counts                  trivyCounts
}

// verdict is the scan result's verdict and whether the policy stopped the
// deploy: clean or findings when the scan passed, blocked when it failed
// with findings the policy blocks, error when it failed without any (the
// scanner itself could not run) or did not finish.
func (o scanOutcome) verdict() (string, bool) {
	switch {
	case o.cutShort:
		return "error", false
	case !o.failed && o.counts.total() == 0:
		return "clean", false
	case !o.failed:
		return "findings", false
	case o.block && o.counts.total() > 0:
		return "blocked", true
	}
	return "error", false
}

// scanResult is the result the queue records for a build's scan, in the
// gateway's scan store, where scans.latest and the console's scans page
// read it, as a pipeline's POST /api/scans is.
func scanResult(repo, commit, image string, o scanOutcome) gateway.Scan {
	verdict, blocking := o.verdict()
	c := o.counts
	sc := gateway.Scan{Repo: repo, Commit: commit, Image: image, Verdict: verdict, Blocking: blocking, KeyName: scanReporter,
		// As the pipeline's summary counts them: a critical with no fixed
		// version yet counts as high.
		Summary: gateway.ScanSummary{Secrets: c.secrets, CriticalFixed: c.criticalFixed, High: c.high + c.critical - c.criticalFixed}}
	const log = "builds.log shows the scanner's report"
	if c.secrets > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "CRITICAL",
			Title: plural(c.secrets, "secret") + " in the image",
			Fix:   "Take the secret out of the code and the image, revoke it and make a new one, then push again; " + log + " with the file."})
	}
	if c.critical > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "CRITICAL",
			Title: plural(c.critical, "critical vulnerability") + " in the image's packages",
			Fix:   "Update the base image or the packages named, then push again; " + log + " with each package and its fixed version."})
	}
	if c.high > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "HIGH",
			Title: plural(c.high, "high vulnerability") + " in the image's packages",
			Fix:   "Update the base image or the packages named, then push again; " + log + " with each package and its fixed version."})
	}
	if verdict == "error" {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "ERROR",
			Title: "The scan could not finish", Fix: "Start the build again with builds.start; " + log + "."})
	}
	return sc
}

// plural is "1 secret" or "2 secrets"; "vulnerability" becomes
// "vulnerabilities".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(word, "y"))
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// recordScan stores the build's scan result. A result that cannot be
// stored is a warning: the build goes on, and its own state and log still
// say what the scan found.
func (r *runner) recordScan(ctx context.Context, image string, o scanOutcome) {
	sc := scanResult(r.b.Repo, r.b.Commit, image, o)
	if _, err := r.s.gw.RecordScan(ctx, sc); err != nil {
		r.s.log.WarnContext(ctx, "build queue: could not record a build's scan result", "build", r.b.ID, "repo", r.b.Repo, "commit", r.b.Commit, "verdict", sc.Verdict, "err", err.Error())
	}
}
