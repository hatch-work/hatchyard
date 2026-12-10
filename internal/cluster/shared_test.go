package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEnsureDataNamespace(t *testing.T) {
	ctx := context.Background()
	k, typed := appKube()
	for range 2 {
		if err := k.EnsureDataNamespace(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ns, err := typed.CoreV1().Namespaces().Get(ctx, DataNamespace, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ns.Labels[podSecurityEnforce] != "baseline" || ns.Labels[ManagedByLabel] != "hatchyard" || ns.Labels[DataRoleLabel] != "data" {
		t.Errorf("labels %v", ns.Labels)
	}
	// One Hatchyard did not make is left alone.
	k2, _ := appKube(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DataNamespace}})
	if err := k2.EnsureDataNamespace(ctx); err == nil || !strings.Contains(err.Error(), "not made by Hatchyard") {
		t.Errorf("foreign namespace: %v", err)
	}
	// No building block may install into it.
	if !reservedNamespace(DataNamespace) {
		t.Error("the data namespace is not reserved")
	}
}

func TestSharedAdminMadeOnce(t *testing.T) {
	ctx := context.Background()
	k, _ := appKube()
	a, err := k.SharedAdmin(ctx, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Password) != 32 || len(a.Key) != 64 {
		t.Fatalf("admin %d %d", len(a.Password), len(a.Key))
	}
	b, err := k.SharedAdmin(ctx, "postgres")
	if err != nil || b != a {
		t.Fatalf("second read changed the values: %v", err)
	}
	m, _ := k.SharedAdmin(ctx, "mysql")
	if m.Password == a.Password {
		t.Error("two instances share a password")
	}
	if _, err := k.SharedAdmin(ctx, "oracle"); err == nil {
		t.Error("an unknown instance")
	}
}

func TestExecSharedNoInstance(t *testing.T) {
	k, _ := appKube()
	err := k.ExecShared(context.Background(), "postgres", []string{"psql"}, strings.NewReader(""))
	if !errors.Is(err, ErrNoSharedInstance) {
		t.Errorf("%v", err)
	}
}

func TestQuerySharedNoInstance(t *testing.T) {
	k, _ := appKube()
	if _, err := k.QueryShared(context.Background(), "mysql", []string{"mysql"}); !errors.Is(err, ErrNoSharedInstance) {
		t.Errorf("%v", err)
	}
	if _, err := k.QueryShared(context.Background(), "oracle", []string{"x"}); err == nil || errors.Is(err, ErrNoSharedInstance) {
		t.Errorf("an unknown instance: %v", err)
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{max: 5}
	for _, s := range []string{"abc", "defg", "hij"} {
		if n, err := b.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("write %q: %d %v", s, n, err)
		}
	}
	if b.b.String() != "abcde" {
		t.Errorf("%q", b.b.String())
	}
}

func TestRemoveSharedAccess(t *testing.T) {
	const id, other = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	np := func(name, app string) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DataNamespace, Labels: map[string]string{AppIDLabel: app, ManagedByLabel: "hatchyard"}}}
	}
	ctx := context.Background()
	k, typed := appKube(np("postgres-app-"+id, id), np("mysql-app-"+id, id), np("postgres-app-"+other, other))
	if err := k.RemoveSharedAccess(ctx, id); err != nil {
		t.Fatal(err)
	}
	left, _ := typed.NetworkingV1().NetworkPolicies(DataNamespace).List(ctx, metav1.ListOptions{})
	if len(left.Items) != 1 || left.Items[0].Name != "postgres-app-"+other {
		t.Errorf("left %v", left.Items)
	}
	if err := k.RemoveSharedAccess(ctx, "x"); err == nil {
		t.Error("a bad id")
	}
}
