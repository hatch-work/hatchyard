package builds

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/tools/jenkins"
)

// Where the jenkins building block is installed, a push is built by
// Jenkins (its org webhook starts the audit job, which starts the build
// job), not by this queue. builds.list, builds.get and builds.log read
// those runs from Jenkins, so an AI with only the builds tools still sees
// what a push did. They are not copied into the store: Jenkins keeps them.

const (
	// jenkinsJob is the Jenkins job that builds, scans and deploys.
	jenkinsJob = "build"
	// jenkinsScan is how many of the job's newest runs are read to find a
	// repository's.
	jenkinsScan = 100
	// jenkinsLogWindow is how much of a run's console text builds.log
	// returns: its end, as for a queue build.
	jenkinsLogWindow = 256 << 10
)

// JenkinsBuild is one run of Jenkins' build job.
type JenkinsBuild struct {
	// ID is minus the number, so builds.get and builds.log tell it from a
	// build of the queue, whose ids are positive.
	ID        int64  `json:"id"`
	Number    int    `json:"jenkins_build"`
	Repo      string `json:"repo"`
	Commit    string `json:"commit"`
	Ref       string `json:"ref,omitempty"`
	Component string `json:"component,omitempty"`
	// Trigger is push for a build the push's audit started, manual for
	// one started by hand (jenkins.build_start).
	Trigger string `json:"trigger"`
	// State is running, succeeded, failed or cancelled, as a queue build's.
	State      string    `json:"state"`
	Result     string    `json:"result,omitempty"` // Jenkins' own word
	StartedAt  time.Time `json:"started_at"`
	DurationMS int64     `json:"duration_ms,omitempty"`
	URL        string    `json:"url,omitempty"`
}

// jenkinsRunDoc is the part of a run Jenkins' JSON API gives.
type jenkinsRunDoc struct {
	Number    int     `json:"number"`
	Result    *string `json:"result"`
	Building  bool    `json:"building"`
	Timestamp int64   `json:"timestamp"`
	Duration  int64   `json:"duration"`
	URL       string  `json:"url"`
	Actions   []struct {
		Parameters []struct {
			Name  string `json:"name"`
			Value any    `json:"value"`
		} `json:"parameters"`
	} `json:"actions"`
}

const jenkinsRunTree = "number,result,building,timestamp,duration,url,actions[parameters[name,value]]"

func (d jenkinsRunDoc) build() JenkinsBuild {
	p := map[string]string{}
	for _, a := range d.Actions {
		for _, kv := range a.Parameters {
			if v, ok := kv.Value.(string); ok {
				p[kv.Name] = v
			}
		}
	}
	b := JenkinsBuild{ID: -int64(d.Number), Number: d.Number, Repo: p["REPO_FULL_NAME"], Commit: p["SHA"], Ref: p["REF"], Component: p["COMPONENT"],
		Trigger: model.TriggerManual, StartedAt: time.UnixMilli(d.Timestamp).UTC(), DurationMS: d.Duration, URL: d.URL}
	if p["AUTO"] == "true" {
		b.Trigger = model.TriggerPush
	}
	switch {
	case d.Building || d.Result == nil:
		b.State = model.BuildRunning
		b.DurationMS = 0
	case *d.Result == "SUCCESS":
		b.State = model.BuildSucceeded
	case *d.Result == "ABORTED" || *d.Result == "NOT_BUILT":
		b.State = model.BuildCancelled
	default:
		b.State = model.BuildFailed
	}
	if d.Result != nil {
		b.Result = *d.Result
	}
	return b
}

// jenkinsAuth is the Basic header of the Jenkins building block's admin
// token, which its setup job handed the gateway.
func (s *Service) jenkinsAuth(ctx context.Context) (string, error) {
	v, err := s.secret(ctx, "jenkins", "admin-basic")
	if err != nil {
		return "", err
	}
	return "Basic " + v, nil
}

func (s *Service) jenkinsGet(ctx context.Context, path string, q url.Values, out any) error {
	auth, err := s.jenkinsAuth(ctx)
	if err != nil {
		return err
	}
	u := s.cfg.JenkinsURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return call(ctx, s.cfg.HTTP, "Jenkins", "GET", u, auth, nil, out)
}

// jenkinsBuilds is the newest runs of the build job, of one repository or
// of all, at most limit.
func (s *Service) jenkinsBuilds(ctx context.Context, repo string, limit int) ([]JenkinsBuild, error) {
	var doc struct {
		Builds []jenkinsRunDoc `json:"builds"`
	}
	q := url.Values{"tree": {"builds[" + jenkinsRunTree + "]{0," + strconv.Itoa(jenkinsScan) + "}"}}
	if err := s.jenkinsGet(ctx, "/job/"+jenkinsJob+"/api/json", q, &doc); err != nil {
		return nil, err
	}
	out := []JenkinsBuild{}
	for _, d := range doc.Builds {
		b := d.build()
		if repo != "" && !strings.EqualFold(b.Repo, repo) {
			continue
		}
		out = append(out, b)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// jenkinsBuild is one run of the build job.
func (s *Service) jenkinsBuild(ctx context.Context, number int) (JenkinsBuild, error) {
	var d jenkinsRunDoc
	err := s.jenkinsGet(ctx, "/job/"+jenkinsJob+"/"+strconv.Itoa(number)+"/api/json", url.Values{"tree": {jenkinsRunTree}}, &d)
	if statusOf(err) == 404 {
		return JenkinsBuild{}, fmt.Errorf("Jenkins has no build %d; builds.list gives the numbers", number)
	}
	if err != nil {
		return JenkinsBuild{}, err
	}
	return d.build(), nil
}

// jenkinsLog is the end of a run's console text, without Jenkins' console
// annotations.
func (s *Service) jenkinsLog(ctx context.Context, number int) (string, error) {
	var data []byte
	if err := s.jenkinsGet(ctx, "/job/"+jenkinsJob+"/"+strconv.Itoa(number)+"/consoleText", nil, &data); err != nil {
		return "", err
	}
	text := jenkins.StripNotes(string(data))
	if v, err := s.secret(ctx, "jenkins", "admin-basic"); err == nil {
		text = strings.ReplaceAll(text, v, "[redacted]")
	}
	if len(text) > jenkinsLogWindow {
		text = text[len(text)-jenkinsLogWindow:]
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	return text, nil
}
