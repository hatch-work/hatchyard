package builds

import (
	"context"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// scanReporter is the name the queue's scan results carry as their
// reporter (the console's "by"), as a pipeline's carry its key's name.
const scanReporter = "build queue"

// scanOutcome is how a scan Job ended, in the words of a scan result.
type scanOutcome struct {
	// failed is a Job that failed (the scanner could not run); cutShort is
	// a scan that did not finish (deadline, eviction); read is whether the
	// counts the scan writes as its termination message were there.
	failed, cutShort, read bool
	// blockOn is the install's policy, scans.block_on.
	blockOn string
	counts  build.ScanCounts
	// vulns is the vulnerability list read from the log, nil when the log
	// had none; vulnsCut says it was cut short.
	vulns    []build.ScanVuln
	vulnsCut bool
}

// findings is what makes a verdict "findings" rather than "clean": a
// secret, or a CRITICAL or HIGH vulnerability. MEDIUM, LOW and UNKNOWN
// ones are listed and counted but leave a scan clean.
func (o scanOutcome) findings() int {
	return o.counts.Critical + o.counts.High + o.counts.Secrets()
}

// verdict is the scan result's verdict and whether the policy stopped the
// deploy: error when the scan failed, did not finish or left no counts;
// blocked when the policy blocks what it found; findings or clean
// otherwise.
func (o scanOutcome) verdict() (string, bool) {
	switch {
	case o.cutShort || o.failed || !o.read:
		return "error", false
	case o.counts.Blocks(o.blockOn):
		return "blocked", true
	case o.findings() > 0:
		return "findings", false
	}
	return "clean", false
}

// scanResult is the result the queue records for a build's scan, in the
// gateway's scan store, where scans.latest and the console's scans page
// read it, as a pipeline's POST /api/scans is.
func scanResult(repo, commit, image string, o scanOutcome) gateway.Scan {
	verdict, blocking := o.verdict()
	c := o.counts
	secrets := c.Secrets()
	sc := gateway.Scan{Repo: repo, Commit: commit, Image: image, Verdict: verdict, Blocking: blocking, KeyName: scanReporter,
		// As the pipeline's summary counts them: a critical with no fixed
		// version yet counts as high.
		Summary: gateway.ScanSummary{Secrets: secrets, CriticalFixed: c.CriticalFixed, High: c.High + c.Critical - c.CriticalFixed,
			Critical: c.Critical, HighOnly: c.High, Medium: c.Medium, Low: c.Low, Unknown: c.Unknown, Vulnerabilities: c.Vulnerabilities()}}
	if o.vulns != nil {
		sc.Vulnerabilities = make([]gateway.Vulnerability, 0, len(o.vulns))
		for _, v := range o.vulns {
			sc.Vulnerabilities = append(sc.Vulnerabilities, gateway.Vulnerability{ID: v.ID, Package: v.Package, Installed: v.Installed,
				Fixed: v.Fixed, Severity: v.Severity, URL: v.URL, Target: v.Target})
		}
		sc.VulnerabilitiesTruncated = o.vulnsCut
	}
	const log = "builds.log shows the scanner's report"
	if secrets > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "CRITICAL",
			Title: plural(secrets, "secret") + " in the image",
			Fix:   "Take the secret out of the code and the image, revoke it and make a new one, then push again; " + log + " with the file."})
	}
	if c.Critical > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "CRITICAL",
			Title: plural(c.Critical, "critical vulnerability") + " in the image's packages",
			Fix:   "Update the base image or the packages named, then push again; " + log + " with each package and its fixed version."})
	}
	if c.High > 0 {
		sc.Findings = append(sc.Findings, gateway.Finding{Scanner: "trivy", Severity: "HIGH",
			Title: plural(c.High, "high vulnerability") + " in the image's packages",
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
