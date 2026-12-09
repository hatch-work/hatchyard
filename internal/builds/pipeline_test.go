package builds

import (
	"strings"
	"testing"
)

func TestPlanPush(t *testing.T) {
	cases := map[string]struct {
		text string
		want []Target
	}{
		"no file":    {"", []Target{{Dockerfile: "Dockerfile", Context: "."}}},
		"audit only": {"on_push: audit-only\n", nil},
		"one image":  {"# hi\non_push: build+scan+deploy\ndockerfile: docker/Dockerfile # x\ncontext: 'app'\n", []Target{{Dockerfile: "docker/Dockerfile", Context: "app"}}},
		"components": {"components:\n  - name: web\n    dockerfile: web/Dockerfile\n    context: web\n  - name: api\n", []Target{
			{Component: "web", Dockerfile: "web/Dockerfile", Context: "web"}, {Component: "api", Dockerfile: "Dockerfile", Context: "."}}},
		"one component is no component": {"components:\n  - name: web\n    context: web\n", []Target{{Dockerfile: "Dockerfile", Context: "web"}}},
	}
	for name, c := range cases {
		got, err := PlanPush(c.text)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: %+v", name, got)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: %+v, want %+v", name, got[i], c.want[i])
			}
		}
	}
}

func TestPlanPushRefuses(t *testing.T) {
	for name, text := range map[string]string{
		"app key":        "app: other\n",
		"unknown key":    "image: x\n",
		"tab":            "dockerfile:\tx\n",
		"twice":          "context: a\ncontext: b\n",
		"dot dot":        "dockerfile: ../Dockerfile\n",
		"absolute":       "context: /etc\n",
		"flow":           "dockerfile: {a: b}\n",
		"open quote":     "dockerfile: 'x\n",
		"bad on_push":    "on_push: always\n",
		"both":           "dockerfile: x\ncomponents:\n  - name: a\n",
		"empty list":     "components:\n",
		"bad name":       "components:\n  - name: Web\n",
		"dup component":  "components:\n  - name: a\n  - name: a\n",
		"six":            "components:\n" + strings.Repeat("  - name: a\n", 0) + "  - name: a\n  - name: b\n  - name: c\n  - name: d\n  - name: e\n  - name: f\n",
		"indented":       "  dockerfile: x\n",
		"list inline":    "components: [a]\n",
		"no dash":        "components:\n    name: a\n",
		"huge":           strings.Repeat("#", maxPipelineFile+1),
		"anchor":         "dockerfile: &a x\n",
		"component path": "components:\n  - name: a\n    context: ../x\n",
	} {
		if _, err := PlanPush(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPlanManual(t *testing.T) {
	file := "components:\n  - name: web\n    dockerfile: web/Dockerfile\n    context: web\n  - name: api\n    context: api\n"
	got, err := PlanManual(file, "api", "", "")
	if err != nil || len(got) != 1 || got[0].Component != "api" || got[0].Context != "api" {
		t.Fatalf("%+v %v", got, err)
	}
	// What is passed wins over the file; on_push is not read.
	got, err = PlanManual("on_push: audit-only\ndockerfile: a/Dockerfile\n", "", "", "b")
	if err != nil || len(got) != 1 || got[0].Dockerfile != "a/Dockerfile" || got[0].Context != "b" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := PlanManual(file, "db", "", ""); err == nil {
		t.Fatal("an unknown component was planned")
	}
	if _, err := PlanManual("", "", "../x", ""); err == nil {
		t.Fatal("a path out of the repository was planned")
	}
}
