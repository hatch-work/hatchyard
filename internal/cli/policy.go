package cli

import (
	"fmt"
	"strings"
)

func init() {
	Register(Command{Name: "policy", Summary: "Apply a changed policy.yaml to the tools that use it: policy apply", Run: runPolicy})
}

func runPolicy(args []string, io IO) int {
	if len(args) == 0 || args[0] != "apply" {
		return fail2(io, "policy needs a verb. After editing policy.yaml, run: hatchyard policy apply")
	}
	fs := newFlagSet("policy apply", io)
	var f installFlags
	f.bind(fs)
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return 2
	}
	if len(pos) != 0 {
		return fail2(io, "policy apply takes no arguments: it applies policy.yaml to every installed tool that uses it")
	}
	return exitCode(io, applyPolicy(installContext, io, f.dir))
}

// applyPolicy re-applies every installed bundle whose templates read the
// policy, restarts its pods and waits until it answers. openInstall has
// already read and checked policy.yaml, so a bad file stops here with
// nothing changed.
func applyPolicy(start ctxFunc, io IO, dir string) error {
	env, err := openInstall(dir)
	if err != nil {
		return err
	}
	unlock, err := env.hold()
	if err != nil {
		return err
	}
	defer unlock()
	// Another command may have saved the install while the lock was taken.
	if err := env.reload(); err != nil {
		return err
	}
	var users []string
	for _, n := range env.installed() {
		uses, err := env.catalog.UsesPolicy(n)
		if err != nil {
			return err
		}
		if uses {
			users = append(users, n)
		}
	}
	if len(users) == 0 {
		fmt.Fprintln(io.Stdout, "No installed tool uses the policy.")
		return nil
	}
	ops, err := env.installer(io, true)
	if err != nil {
		return fmt.Errorf("%s Check the kubeconfig at %s, then run again: hatchyard policy apply", sentence(err), env.cfg.Kubeconfig)
	}
	ctx, stop := start()
	defer stop()
	var done []string
	for i, n := range users {
		if err := refreshConsumer(ctx, env, ops, n); err != nil {
			msg := fmt.Sprintf("applying the policy to %s failed: %s", n, sentence(err))
			if len(done) > 0 {
				msg += " Applied to: " + strings.Join(done, ", ") + "."
			}
			return fmt.Errorf("%s Still on the old policy: %s. Fix this, then run again: hatchyard policy apply", msg, strings.Join(users[i:], ", "))
		}
		done = append(done, n)
	}
	fmt.Fprintf(io.Stdout, "Applied the policy to: %s\n", strings.Join(done, ", "))
	return nil
}
