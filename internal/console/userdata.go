package console

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/hatch-work/hatchyard/deploy"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// orderStep is one step the first-boot script reports, and how the status
// page names it.
type orderStep struct {
	name  string
	label string
}

// orderSteps are every step name the script may report, in order. An
// ordered server installs no building blocks: Deploy installs the ones a
// setup needs when that setup is deployed (templates_blocks.go). The
// adding_* steps are kept only so a server set up by an older first-boot
// script, which installed Gitea, Argo CD and Jenkins up front, can still
// report them while it finishes.
var orderSteps = []orderStep{
	{"booting", "Starting the server"},
	{"naming", "Giving the workspace its address"},
	{"installing_hatchyard", "Installing Kubernetes and the Hatchyard gateway"},
	{"adding_gitea", "Installing Gitea"},
	{"adding_argocd", "Installing Argo CD"},
	{"adding_jenkins", "Installing Jenkins"},
	{"starting_agent", "Starting the agent"},
	{"registering", "Connecting the server to your console"},
}

func stepLabel(name string) (string, bool) {
	for _, s := range orderSteps {
		if s.name == name {
			return s.label, true
		}
	}
	return "", false
}

// sshConfEnd is the heredoc delimiter the sshd drop-in sits between.
const sshConfEnd = "HATCHYARD_SSHD_END"

// installScriptEnd is the heredoc delimiter the embedded install.sh sits
// between. The script must never contain it on a line of its own.
const installScriptEnd = "HATCHYARD_INSTALL_SH_END"

// userDataInput is everything the first-boot script is made from. Every value
// is checked against a narrow pattern before it is written into the script.
type userDataInput struct {
	OrderID    string // 32 hex characters
	ConsoleURL string // the console's https address
	Token      string // the registration token, 43 base64url characters
	Email      string // the account's email, for Let's Encrypt
	Version    string // the hatchyard release to install; "" means the latest
	SentryDSN  string // HATCHYARD_SENTRY_DSN for the gateway and agent; "" means none
	Domain     string // the workspace's <slug>.<domain>; required: no server is set up without its own name
	// RetainDays is how many days the server keeps MCP tool call records
	// (the team's plan, plan.go); 0 leaves hatchyard up's own default. It
	// is passed only to a release that takes --retain-days.
	RetainDays int
	// VisibleDays is how many of those days the server shows (the team's
	// plan); 0 shows all it keeps. It must not be more than RetainDays,
	// and is passed, with RetainDays, only to a release that takes
	// --visible-days.
	VisibleDays int
	// MaxSize is the largest app size the server allows (the team's plan,
	// plan.go); "" leaves it uncapped. It is passed only to a release that
	// takes --max-size.
	MaxSize string
	// DataDisk has hatchyard up keep the apps' data on the blank block
	// storage volume the droplet was created with (datadisk.go). It is
	// passed only to a release that takes --data-disk.
	DataDisk bool
}

var (
	safeConsoleURL = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._/-]*)?$`)
	safeToken      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// safeEmail is narrower than what email allows, so the address can sit
	// in a shell script and a Let's Encrypt account without quoting worries.
	safeEmail = regexp.MustCompile(`^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,253}\.[A-Za-z]{2,63}$`)
	// releaseVersion is a tag the release pipeline makes: vX.Y.Z, or a
	// pre-release such as v1.2.3-rc.1. A local build's suffix (-dirty, a
	// commit) is not one, so such a console installs the latest release.
	releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-(rc|beta|alpha)\.?[0-9]+)?$`)
	// safeDomain backs up config.ValidateDomain: only characters that need
	// no quoting in the script.
	safeDomain = regexp.MustCompile(`^[a-z0-9.-]{1,253}$`)
)

// errUnsafeEmail is an account email the first-boot script cannot carry.
var errUnsafeEmail = errors.New("the account email has characters the server setup cannot use")

// pinnedVersion is the release an ordered server installs: the console's own
// when it is a release build, so the agent's catalog matches the console's.
func pinnedVersion(v string) string {
	if releaseVersion.MatchString(v) {
		return v
	}
	return ""
}

var userDataTmpl = template.Must(template.New("userdata").Parse(`#!/bin/sh
# Hatchyard server for console order {{.OrderID}}.
# Made by the Hatchyard console; cloud-init runs it once, as root, at first
# boot. Everything it prints goes to /var/log/hatchyard-order.log, readable
# only by root, because hatchyard up prints the operator key. Only the log is
# made private; the install itself runs with the usual umask.
set -u

# This server never accepts SSH passwords: root signs in with a key or with
# Hatchyard support's short-lived certificates. The cloud-config part of the
# user data wrote the same file before sshd first started; this makes sure
# of it, locks root's password, and has sshd read its settings again.
mkdir -p /etc/ssh/sshd_config.d
cat >{{.SSHPath}} <<'` + sshConfEnd + `'
{{.SSHConf}}` + sshConfEnd + `
chmod 644 {{.SSHPath}}
passwd -l root >/dev/null 2>&1 || usermod -L root >/dev/null 2>&1 || :
# DigitalOcean's password is set to expire, and an expired password has PAM
# refuse root's key and certificate sign-ins until it is changed: mark it
# changed today, and never to expire.
chage --lastday "$(date -u +%Y-%m-%d)" --maxdays -1 root >/dev/null 2>&1 || :
mkdir -p /run/sshd
if sshd -t >/dev/null 2>&1; then
  if systemctl is-active --quiet ssh.service; then
    systemctl reload ssh.service || :
  elif systemctl is-active --quiet sshd.service; then
    systemctl reload sshd.service || :
  elif systemctl is-active --quiet ssh.socket; then
    systemctl restart ssh.socket || :
  fi
fi

LOG=/var/log/hatchyard-order.log
(umask 077 && : >>"$LOG") && chmod 600 "$LOG" || exit 1
umask 022
exec >>"$LOG" 2>&1
export HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

CONSOLE='{{.ConsoleURL}}'
TOKEN='{{.Token}}'
EMAIL='{{.Email}}'
STEP=booting

# post sends a JSON body, read from stdin so it never shows in the process
# list, to the console. It prints the HTTP status. The console may take up to
# a minute and a half to check the gateway, so it gets two minutes.
post() {
  curl -sS --proto '=https' --tlsv1.2 -m 120 -o /dev/null -w '%{http_code}' \
    -X POST -H 'Content-Type: application/json' --data-binary @- "$CONSOLE$1"
}

# progress tells the console which step is running. It never stops the setup.
progress() {
  printf '{"token":"%s","step":"%s","failed":%s}' "$TOKEN" "$1" "$2" | post /api/register/progress >/dev/null 2>&1 || true
}

step() {
  STEP=$1
  echo "hatchyard order: $1"
  progress "$1" false
}

fail() {
  echo "hatchyard order: $STEP failed"
  progress "$STEP" true
  exit 1
}

step booting
IP=""
for i in 1 2 3 4 5 6 7 8 9 10; do
  IP=$(curl -fsS -m 10 http://169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address) && break
  sleep 6
done
case "$IP" in
  '' | *[!0-9.]*) fail ;;
esac
DOMAIN="{{.Domain}}"

# The console makes this workspace's DNS records. Ask until it says they are
# there (HTTP 200), every 20 seconds for up to 10 minutes; a 403 is final.
STEP=naming
echo "hatchyard order: naming"
named=""
tries=0
while [ "$tries" -lt 30 ]; do
  tries=$((tries + 1))
  code=$(printf '{"token":"%s","step":"naming","failed":false}' "$TOKEN" | post /api/register/progress) || code=000
  case "$code" in
    200) named=1; break ;;
    403) break ;;
  esac
  sleep 20
done
[ -n "$named" ] || fail

step installing_hatchyard
cat >/root/hatchyard-install.sh <<'` + installScriptEnd + `'
{{.Script}}` + installScriptEnd + `
{{if .RecoveryKeyFlag}}
# The console made this server's recovery key. It is never in this script:
# it is fetched over HTTPS with the registration token, kept only in this
# shell, and handed to hatchyard up on its standard input. It is never
# printed, written to a file or put on a command line.

# ask sends a JSON body, read from stdin, to the console and prints the
# answer's body, then its HTTP status on a line of its own.
ask() {
  curl -sS --proto '=https' --tlsv1.2 -m 60 -w '\n%{http_code}' \
    -X POST -H 'Content-Type: application/json' --data-binary @- "$CONSOLE$1"
}

# good_key is true when $1 is a recovery key: hyrk_ then 43 base64url
# characters, and nothing else.
good_key() {
  case "$1" in
    hyrk_*) ;;
    *) return 1 ;;
  esac
  case "${1#hyrk_}" in
    '' | *[!A-Za-z0-9_-]*) return 1 ;;
  esac
  [ "${#1}" -eq 48 ]
}

# Ask up to 5 times, 10 seconds apart; a 403, 404 or 409 is final.
RKEY=""
tries=0
while [ "$tries" -lt 5 ]; do
  tries=$((tries + 1))
  ans=$(printf '{"token":"%s"}' "$TOKEN" | ask /api/orders/recovery-key) || ans=""
  code=$(printf '%s\n' "$ans" | tail -n 1)
  case "$code" in
    200) RKEY=$(printf '%s\n' "$ans" | sed -n 's/^.*"recovery_key":"\([^"]*\)".*$/\1/p'); break ;;
    403 | 404 | 409) break ;;
  esac
  sleep 10
done
ans=""
good_key "$RKEY" || fail
{{end}}{{if .RecoveryKeyFlag}}printf '%s\n' "$RKEY" | {{end}}{{if .Version}}HATCHYARD_VERSION='{{.Version}}' {{end}}{{if .SentryDSN}}HATCHYARD_SENTRY_DSN='{{.SentryDSN}}' {{end}}sh /root/hatchyard-install.sh --domain "$DOMAIN" --email "$EMAIL" {{if .RetainFlag}}--retain-days {{.RetainDays}} {{end}}{{if .VisibleFlag}}--visible-days {{.VisibleDays}} {{end}}{{if .MaxSizeFlag}}--max-size {{.MaxSize}} {{end}}{{if .DataDiskFlag}}--data-disk auto {{end}}{{if .RecoveryKeyFlag}}--recovery-key-file - {{end}}|| fail
{{if .RecoveryKeyFlag}}RKEY=""
{{end}}rm -f /root/hatchyard-install.sh

step starting_agent
{{if .SentryDSN}}HATCHYARD_SENTRY_DSN='{{.SentryDSN}}' {{end}}/usr/local/bin/hatchyard agent install || fail

step registering
KEY=$(tr -d ' \t\r\n' </etc/hatchyard/operator.key) || fail
case "$KEY" in
  '' | *[!A-Za-z0-9_-]*) fail ;;
esac
for i in 1 2 3 4 5 6 7 8 9 10; do
  code=$(printf '{"token":"%s","gateway_url":"https://yard.%s","operator_key":"%s"}' "$TOKEN" "$DOMAIN" "$KEY" | post /api/register) || code=000
  case "$code" in
    200) echo "hatchyard order: registered with the console"; exit 0 ;;
    400 | 403 | 409 | 415) break ;;
  esac
  sleep 30
done
fail
`))

// renderFirstBootScript makes the first-boot shell script for one order.
func renderFirstBootScript(in userDataInput) (string, error) {
	switch {
	case !isInstallID(in.OrderID):
		return "", errors.New("the order id is not 32 hex characters")
	case !safeConsoleURL.MatchString(in.ConsoleURL):
		return "", errors.New("the console address cannot be written into the server setup")
	case !safeToken.MatchString(in.Token):
		return "", errors.New("the registration token is not 43 base64url characters")
	case !safeEmail.MatchString(in.Email):
		return "", errUnsafeEmail
	case obs.CheckDSN(in.SentryDSN) != nil:
		return "", errors.New("the Sentry address cannot be written into the server setup")
	case in.Version != "" && !releaseVersion.MatchString(in.Version):
		return "", errors.New("the hatchyard version is not a release version")
	case in.Domain == "":
		return "", errors.New("the server has no workspace address, and no server is set up without one")
	case config.ValidateDomain(in.Domain) != nil || !safeDomain.MatchString(in.Domain):
		return "", errors.New("the workspace address cannot be written into the server setup")
	case in.RetainDays != 0 && config.ValidateRetainDays(in.RetainDays) != nil:
		return "", errors.New("the days to keep tool call records are out of range")
	case in.VisibleDays < 0 || in.VisibleDays > 0 && (in.RetainDays == 0 || in.VisibleDays > in.RetainDays):
		return "", errors.New("the days to show tool call records are not within the days they are kept")
	case in.MaxSize != "" && !slices.Contains(recipes.SizeNames, in.MaxSize):
		return "", errors.New("the largest app size is not a size")
	}
	script := deploy.InstallScript
	for _, line := range strings.Split(script, "\n") {
		if strings.TrimSpace(line) == installScriptEnd {
			return "", errors.New("install.sh contains the line that ends it in the server setup")
		}
	}
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	var b bytes.Buffer
	// --retain-days reaches hatchyard up through install.sh, which passes
	// its arguments on. Releases before it was added would refuse the flag
	// and fail the setup. "" (a console that is not a release build) pins
	// nothing, and the latest release may still be older, so it gets no
	// flag: the server then keeps hatchyard up's default, 90 days.
	retainFlag := in.RetainDays > 0 && versionAtLeast(in.Version, retainDaysSince)
	// --max-size the same way: only a pinned release that takes it. With
	// no flag the server allows every size, and the console still installs
	// small for a team whose plan does not show sizes.
	maxSizeFlag := in.MaxSize != "" && versionAtLeast(in.Version, maxSizeSince)
	// --visible-days the same way, and always with --retain-days, since
	// the days shown must fit in the days kept.
	visibleFlag := retainFlag && in.VisibleDays > 0 && versionAtLeast(in.Version, visibleDaysSince)
	// --data-disk auto takes the one blank extra disk: the volume the
	// console attached at create. Only a pinned release that takes it.
	dataDiskFlag := in.DataDisk && dataDiskOn(in.Version)
	// --recovery-key-file - hands hatchyard up the recovery key the console
	// made for a server with a data disk (recoverykey.go). The same answer
	// made the key, so the script asks for one only when there is one.
	recoveryKeyFlag := dataDiskFlag && recoveryKeyOn(in.DataDisk, in.Version)
	err := userDataTmpl.Execute(&b, struct {
		userDataInput
		Script          string
		SSHPath         string
		SSHConf         string
		RetainFlag      bool
		VisibleFlag     bool
		MaxSizeFlag     bool
		DataDiskFlag    bool
		RecoveryKeyFlag bool
	}{in, script, deploy.SSHNoPasswordsPath, deploy.SSHNoPasswords, retainFlag, visibleFlag, maxSizeFlag, dataDiskFlag, recoveryKeyFlag})
	return b.String(), err
}

// userDataBoundary separates the parts of the user data. Neither part may
// hold it.
const userDataBoundary = "HATCHYARD-USER-DATA-7c1e5a90"

// cloudConfigNoPasswords is the user data's cloud-config part. cloud-init
// reads it before the shell script runs, and user data wins over the
// cloud's vendor data, so a DigitalOcean server created without SSH keys,
// which would get a root password and SSH password login, gets neither:
//
//   - ssh_pwauth: false has cloud-init write PasswordAuthentication no in
//     sshd_config.d/50-cloud-init.conf, where the vendor data would have
//     it write yes;
//   - write_files puts the drop-in that turns passwords off in place at
//     cloud-init's first stage, before sshd first starts;
//   - chpasswd expire: false asks cloud-init not to expire a password it
//     sets, and runcmd locks root's password once cloud-init's password
//     module has run. On DigitalOcean's Ubuntu 24.04 the vendor's password
//     still comes expired, which would have PAM refuse even root's key
//     sign-in, so the shell script locks it again and turns its aging off;
//   - disable_root: false keeps root's key sign-in, which support's
//     certificates use.
//
// Seen on a live DigitalOcean server: write_files wrote the drop-in at
// cloud-init's first stage, five seconds before ssh.socket started, and
// 50-cloud-init.conf said PasswordAuthentication no although the vendor
// data says ssh_pwauth: true.
//
// The drop-in's lines go in at {{SSHCONF}}, indented.
const cloudConfigNoPasswords = `#cloud-config
# Hatchyard: this server never accepts SSH passwords.
ssh_pwauth: false
disable_root: false
chpasswd:
  expire: false
write_files:
  - path: {{SSHPATH}}
    owner: root:root
    permissions: '0644'
    content: |
{{SSHCONF}}runcmd:
  - [passwd, -l, root]
`

// renderUserData makes the user data for one order: a MIME multipart that
// cloud-init reads, with the cloud-config that keeps SSH passwords off
// first and the first-boot shell script, byte for byte, second.
func renderUserData(in userDataInput) (string, error) {
	script, err := renderFirstBootScript(in)
	if err != nil {
		return "", err
	}
	return wrapUserData(script)
}

// wrapUserData puts the cloud-config and a first-boot shell script in one
// MIME multipart. Both parts must be 7-bit text, which every cloud-init
// release reads the same way.
func wrapUserData(script string) (string, error) {
	var conf strings.Builder
	for _, line := range strings.SplitAfter(deploy.SSHNoPasswords, "\n") {
		if line != "" {
			conf.WriteString("      " + line)
		}
	}
	cfg := strings.NewReplacer("{{SSHPATH}}", deploy.SSHNoPasswordsPath, "{{SSHCONF}}", conf.String()).Replace(cloudConfigNoPasswords)
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	for _, part := range []string{cfg, script} {
		if strings.Contains(part, userDataBoundary) {
			return "", errors.New("the server setup contains the line that separates its parts")
		}
		for i := 0; i < len(part); i++ {
			if c := part[i]; c > 0x7e || c < 0x20 && c != '\n' && c != '\t' {
				return "", errors.New("the server setup has a character that is not plain ASCII text")
			}
		}
	}
	var b strings.Builder
	b.WriteString("Content-Type: multipart/mixed; boundary=\"" + userDataBoundary + "\"\n" +
		"MIME-Version: 1.0\n\n")
	part := func(typ, name, body string) {
		// The line break before a boundary belongs to the boundary, so
		// each part gets one more to keep its own last one.
		b.WriteString("--" + userDataBoundary + "\n" +
			"Content-Type: " + typ + "; charset=\"us-ascii\"\n" +
			"MIME-Version: 1.0\n" +
			"Content-Transfer-Encoding: 7bit\n" +
			"Content-Disposition: attachment; filename=\"" + name + "\"\n\n" +
			body + "\n")
	}
	part("text/cloud-config", "hatchyard-ssh.cfg", cfg)
	part("text/x-shellscript", "hatchyard-order.sh", script)
	b.WriteString("--" + userDataBoundary + "--\n")
	return b.String(), nil
}
