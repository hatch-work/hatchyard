package console

// A template run acts for one member: the person who started the install,
// or who last removed or retried it. Every request it makes on the
// workspace that changes what runs carries that person (acting), so the
// workspace's change queue holds it for approval by the team's rules: a
// developer's or contributor's install waits for an approver; an admin's
// goes by the admin rules.

import (
	"context"
	"errors"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// actingInstallOps queues an install request for a person.
type actingInstallOps interface {
	QueueInstallActing(ctx context.Context, in gateway.InstallInput, acting gateway.ChangeActing) (gateway.InstallRequest, error)
}

type runActingKey struct{}

// errNoRunMember is the refusal when the run's person left the team.
var errNoRunMember = errors.New("the person who started this is no longer a member of the team, so no one can ask for its change; remove or retry it as a member")

// runActing is who template run ti acts for.
func (s *Server) runActing(ti *templateInstall) (*gateway.ChangeActing, error) {
	m, err := s.store.TeamMember(ti.TeamID, ti.AccountID)
	if err != nil {
		return nil, errNoRunMember
	}
	return &gateway.ChangeActing{Member: strconv.FormatInt(m.AccountID, 10), Email: m.Email, Role: string(m.Role)}, nil
}

// withRunActing is ctx carrying the run's person.
func withRunActing(ctx context.Context, a *gateway.ChangeActing) context.Context {
	return context.WithValue(ctx, runActingKey{}, a)
}

func runActingOf(ctx context.Context) *gateway.ChangeActing {
	a, _ := ctx.Value(runActingKey{}).(*gateway.ChangeActing)
	return a
}

// queueAsMember queues an app's install request as the run's person.
// Without one it queues nothing: no request of a run goes out as the
// console itself.
func queueAsMember(ctx context.Context, ops templateOps, in gateway.InstallInput) (gateway.InstallRequest, error) {
	a := runActingOf(ctx)
	if a == nil {
		return gateway.InstallRequest{}, errNoRunMember
	}
	q, ok := ops.(actingInstallOps)
	if !ok {
		return gateway.InstallRequest{}, errors.New("this console can't ask the workspace for a change as a person; update the console")
	}
	return q.QueueInstallActing(ctx, in, *a)
}

// keyOwnerMark is in the name of a run's key made for account id: a key
// made for another person is never used.
func keyOwnerMark(id int64) string { return "-m" + strconv.FormatInt(id, 10) + "-" }
