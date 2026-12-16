package model

import (
	"regexp"
	"strings"
	"testing"
)

// Secret by default: a whole part of the name is a secret word, split on
// _ - and ., case aside.
func TestIsSecretName(t *testing.T) {
	for name, want := range map[string]bool{
		"STRIPE_SECRET_KEY": true,
		"DATABASE_URL":      false,
		"SENTRY_DSN":        true,
		"PUBLIC_KEYBOARD":   false,
		"OPENAI_API_KEY":    true,
		"github.token":      true,
		"my-password":       true,
		"PRIVATE_KEY_PEM":   true,
		"SITE_TITLE":        false,
		"AUTHOR":            false,
		"":                  false,
	} {
		if got := IsSecretName(name); got != want {
			t.Errorf("IsSecretName(%q) = %v, want %v", name, got, want)
		}
	}
}

// EnvNameProblem refuses with a sentence naming the variable, and takes
// good names.
func TestEnvNameProblem(t *testing.T) {
	reserved := []string{"DATABASE_URL"}
	long := strings.Repeat("A", EnvMaxNameLen+1)
	longest := strings.Repeat("B", EnvMaxNameLen)
	for name, want := range map[string]string{
		"":                  "Give each variable a name",
		"stripe_key":        "",
		"http_proxy":        "",
		"Mixed_Case1":       "",
		"database_url":      "database_url is set by Hatchyard for this app",
		"path":              "path is set by Hatchyard",
		"hatchyard_x":       "hatchyard_x starts with HATCHYARD_",
		"Kubernetes_Port":   "starts with KUBERNETES_",
		"9lives":            "9lives can't be a name. Names use letters, digits and _",
		long:                "is too long: a name has at most 128 characters",
		"9LIVES":            "9LIVES can't be a name",
		"MY-NAME":           "MY-NAME can't be a name",
		"DATABASE_URL":      "DATABASE_URL is set by Hatchyard for this app",
		"PATH":              "PATH is set by Hatchyard",
		"HATCHYARD_X":       "HATCHYARD_X starts with HATCHYARD_",
		"KUBERNETES_PORT":   "starts with KUBERNETES_",
		"STRIPE_SECRET_KEY": "",
		"_UNDER":            "",
		longest:             "",
	} {
		got := EnvNameProblem(name, reserved)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("EnvNameProblem(%.20q) = %q, want %q", name, got, want)
		}
	}
	if got := EnvNameProblem(long, nil); strings.Contains(got, long) {
		t.Errorf("a long name is shown whole: %q", got)
	}
}

// EnvMaxNameLen is the length EnvNamePattern takes.
func TestEnvMaxNameLenMatchesPattern(t *testing.T) {
	re := regexp.MustCompile(EnvNamePattern)
	if !re.MatchString(strings.Repeat("A", EnvMaxNameLen)) || re.MatchString(strings.Repeat("A", EnvMaxNameLen+1)) {
		t.Fatal("EnvMaxNameLen does not match EnvNamePattern")
	}
}

// Every team setting has a default, and the default denies.
func TestTeamSettingDefaults(t *testing.T) {
	if v, ok := TeamSettingDefaults[TeamSettingAISecretValues]; !ok || v {
		t.Fatalf("ai_secret_values default: %v %v", v, ok)
	}
}
