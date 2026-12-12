package deploy

// SSHNoPasswordsPath is the sshd drop-in that keeps SSH passwords off on a
// Hatchyard server. sshd keeps the first value it reads for a setting, and
// it reads sshd_config.d's files in name order, so 00- wins over the
// 50-cloud-init.conf that cloud-init writes.
const SSHNoPasswordsPath = "/etc/ssh/sshd_config.d/00-hatchyard.conf"

// sshNoPasswordsHead is the drop-in up to its last line.
const sshNoPasswordsHead = "# Written by Hatchyard: this server never accepts SSH passwords. Sign in\n" +
	"# with a key, or with Hatchyard support's short-lived certificates. Do not\n" +
	"# edit; it is rewritten.\n" +
	"PasswordAuthentication no\n" +
	"KbdInteractiveAuthentication no\n"

// SSHNoPasswordsRootLine is the drop-in's last line: root signs in with a
// key or a certificate, never a password.
const SSHNoPasswordsRootLine = "PermitRootLogin prohibit-password\n"

// SSHNoPasswords is the drop-in a server the console orders gets at first
// boot. The agent and hatchyard up write the same file on every start
// (internal/cli/ssh_nopassword.go); on a server whose sshd already allows
// root less than this (PermitRootLogin no), they leave the last line out,
// so they never let root in where it was kept out.
const SSHNoPasswords = sshNoPasswordsHead + SSHNoPasswordsRootLine

// SSHNoPasswordsWithoutRoot is SSHNoPasswords without its PermitRootLogin
// line.
const SSHNoPasswordsWithoutRoot = sshNoPasswordsHead
