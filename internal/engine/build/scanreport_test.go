package build

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"text/template"
)

// The parts of trivy's JSON report the templates read, shaped as trivy's
// own types are (the severity and URL come from an embedded struct), so a
// template that names a field trivy does not have fails here.
type (
	trivyReport struct {
		Results []trivyResult
	}
	trivyResult struct {
		Target          string
		Vulnerabilities []trivyDetected
		Secrets         []trivySecret
	}
	trivyVulnerability struct {
		Title    string
		Severity string
	}
	trivyDetected struct {
		VulnerabilityID  string
		PkgName          string
		InstalledVersion string
		FixedVersion     string
		PrimaryURL       string
		trivyVulnerability
	}
	trivySecret struct {
		RuleID   string
		Severity string
		Title    string
		Match    string
	}
)

// renderScanTemplates runs both templates over testdata/trivy-image.json
// as trivy convert would.
func renderScanTemplates(t *testing.T) (letters, vulns string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "trivy-image.json"))
	if err != nil {
		t.Fatal(err)
	}
	// trivy unmarshals the embedded fields from the same JSON object.
	var raw struct {
		Results []struct {
			Target          string
			Vulnerabilities []json.RawMessage
			Secrets         []trivySecret
		}
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	var rep trivyReport
	for _, r := range raw.Results {
		res := trivyResult{Target: r.Target, Secrets: r.Secrets}
		for _, v := range r.Vulnerabilities {
			var d trivyDetected
			if err := json.Unmarshal(v, &d); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(v, &d.trivyVulnerability); err != nil {
				t.Fatal(err)
			}
			res.Vulnerabilities = append(res.Vulnerabilities, d)
		}
		rep.Results = append(rep.Results, res)
	}
	run := func(text string) string {
		tm, err := template.New("t").Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := tm.Execute(&out, rep); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	return run(scanLettersTemplate), run(scanVulnsTemplate)
}

func TestScanTemplatesNeverPrintSecrets(t *testing.T) {
	letters, vulns := renderScanTemplates(t)
	if letters != "CFHMLUHch" {
		t.Errorf("letters %q", letters)
	}
	for _, s := range []string{"made-up-secret-text", "EXAMPLE_TOKEN", "example-rule", ".env.example"} {
		if strings.Contains(letters+vulns, s) {
			t.Errorf("a secret finding's text %q is in the output", s)
		}
	}
}

func TestParseScanVulns(t *testing.T) {
	_, line := renderScanTemplates(t)
	log := "INFO some trivy line\nTABLE\n" + line
	vulns, found, cut := ParseScanVulns(log)
	if !found || cut || len(vulns) != 7 {
		t.Fatalf("found %v cut %v, %d vulns: %+v", found, cut, len(vulns), vulns)
	}
	want := ScanVuln{Target: "registry.example.test/yard/site (alpine 3.20.3)", ID: "CVE-2026-0001", Package: "libcrypto3", Installed: "3.3.2-r0",
		Fixed: "3.3.2-r1", Severity: "CRITICAL", URL: "https://avd.aquasec.com/nvd/cve-2026-0001"}
	if vulns[1] != want {
		t.Errorf("vulns[1] = %+v", vulns[1])
	}
	if vulns[4].Package != `zlib "quoted" name` || vulns[4].Fixed != "" || vulns[6].Target != "app/package-lock.json" {
		t.Errorf("vulns = %+v", vulns)
	}

	// A list the log's size limit cut reads as cut, with what came whole.
	half := line[:strings.Index(line, "CVE-2026-0003")]
	vulns, found, cut = ParseScanVulns(half)
	if !found || !cut || len(vulns) != 2 {
		t.Errorf("cut list: found %v cut %v, %d vulns", found, cut, len(vulns))
	}
	// A log without a list (an older scan Job, fake logs) has none.
	if v, found, _ := ParseScanVulns("fake logs"); found || v != nil {
		t.Errorf("no list: %v %v", v, found)
	}
	// An empty list is found and empty.
	if v, found, cut := ParseScanVulns(scanVulnsPrefix + " " + scanVulnsEnd + "\n"); !found || cut || v == nil || len(v) != 0 {
		t.Errorf("empty list: %v %v %v", v, found, cut)
	}
}

func TestParseScanSummary(t *testing.T) {
	c, ok := ParseScanSummary("hatchyard-scan v1 C=1 F=1 H=2 M=1 L=1 U=1 sC=1 sH=1 sO=2\n")
	want := ScanCounts{Critical: 2, CriticalFixed: 1, High: 2, Medium: 1, Low: 1, Unknown: 1, SecretsCritical: 1, SecretsHigh: 1, SecretsOther: 2}
	if !ok || c != want {
		t.Fatalf("%+v %v", c, ok)
	}
	if c.Vulnerabilities() != 7 || c.Secrets() != 4 {
		t.Errorf("totals %d %d", c.Vulnerabilities(), c.Secrets())
	}
	for _, bad := range []string{"", "fake logs", "sha256:0f0f", "hatchyard-scan v1 C=1", "hatchyard-scan v1 C=x F=0 H=0 M=0 L=0 U=0 sC=0 sH=0 sO=0",
		"hatchyard-scan v1 C=-1 F=0 H=0 M=0 L=0 U=0 sC=0 sH=0 sO=0", "hatchyard-scan v1 C=0 F=0 H=0 M=0 L=0 U=0 sC=0 sH=0 sO=0 X=1"} {
		if _, ok := ParseScanSummary(bad); ok {
			t.Errorf("%q read as counts", bad)
		}
	}
}

func TestScanCountsBlocks(t *testing.T) {
	for _, c := range []struct {
		counts  ScanCounts
		blockOn string
		want    bool
	}{
		{ScanCounts{Critical: 1}, "", false}, // the default: nothing blocks
		{ScanCounts{Critical: 1, SecretsCritical: 1}, "none", false},
		{ScanCounts{Critical: 1}, "critical", true},
		{ScanCounts{SecretsCritical: 1}, "critical", true},
		{ScanCounts{High: 3, SecretsHigh: 1, Medium: 9}, "critical", false},
		{ScanCounts{High: 1}, "high", true},
		{ScanCounts{SecretsHigh: 1}, "high", true},
		{ScanCounts{Medium: 5, Low: 5, Unknown: 5, SecretsOther: 1}, "high", false},
	} {
		if got := c.counts.Blocks(c.blockOn); got != c.want {
			t.Errorf("%+v under %q: %v", c.counts, c.blockOn, got)
		}
	}
}

// The scan script itself, with a fake trivy that answers each step as the
// real one would for testdata/trivy-image.json: the counts reach the
// termination message and the list ends the log.
func TestScanScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	letters, vulns := renderScanTemplates(t)
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(p)
	}
	lettersFile, vulnsFile := write("letters", letters, 0o600), write("vulns", vulns, 0o600)
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	write("bin/trivy", `#!/bin/sh
t=""; img=""; tbl=""
for a; do case $a in --template=*) t=${a#--template=};; --format=table) tbl=1;; image) img=1;; esac; done
for last; do :; done
[ -n "$img" ] && { [ "$1" = image ] && [ "$last" = "$FAKE_REF" ] || exit 9; echo '{}' > "$FAKE_REPORT"; exit 0; }
[ -n "$tbl" ] && { echo TABLE; exit 0; }
[ "$t" = "$HATCHYARD_LETTERS" ] && { cat "$FAKE_LETTERS"; exit 0; }
[ "$t" = "$HATCHYARD_VULNS" ] && { cat "$FAKE_VULNS"; exit 0; }
exit 8
`, 0o700)
	term, report := filepath.ToSlash(filepath.Join(dir, "termination")), filepath.ToSlash(filepath.Join(dir, "report.json"))
	script := strings.ReplaceAll(strings.ReplaceAll(scanScript, terminationLog, term), scanReportFile, report)
	ref := "registry.example.test/yard/site@sha256:0f0f; echo injected"
	cmd := exec.Command(sh, "-c", script, "scan", ref)
	pathSep := ":"
	if runtime.GOOS == "windows" {
		pathSep = ";"
	}
	cmd.Env = append(os.Environ(), "PATH="+bin+pathSep+os.Getenv("PATH"), "HATCHYARD_LETTERS="+scanLettersTemplate, "HATCHYARD_VULNS="+scanVulnsTemplate,
		"FAKE_LETTERS="+lettersFile, "FAKE_VULNS="+vulnsFile, "FAKE_REPORT="+report, "FAKE_REF="+ref)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "injected") {
		t.Fatal("the image reference ran as a command")
	}
	msg, err := os.ReadFile(term)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := ParseScanSummary(string(msg))
	want := ScanCounts{Critical: 2, CriticalFixed: 1, High: 2, Medium: 1, Low: 1, Unknown: 1, SecretsCritical: 1, SecretsHigh: 1}
	if !ok || c != want {
		t.Fatalf("termination message %q: %+v", msg, c)
	}
	list, found, cut := ParseScanVulns(string(out))
	if !found || cut || len(list) != 7 || !strings.HasPrefix(string(out), "TABLE\n") {
		t.Fatalf("log %q", out)
	}
}
