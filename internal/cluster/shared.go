package cluster

// What the engine needs for the shared database instances (lean servers,
// internal/shareddb): their namespace, the administrator values each
// keeps, running SQL inside one, and taking away an app's way to them.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// DataNamespace is where the shared instances run (shareddb.Namespace).
const DataNamespace = shareddb.Namespace

// DataRoleLabel marks the data namespace as Hatchyard's own.
const DataRoleLabel = "hatchyard.dev/role"

// ErrNoSharedInstance is a shared instance that is not on the server: no
// app ever needed it, so it holds no database.
var ErrNoSharedInstance = errors.New("the shared database instance is not on this server")

// EnsureDataNamespace creates the data namespace, or checks the one there
// is Hatchyard's. It enforces the baseline pod security level, like an
// app's namespace. A namespace of that name that Hatchyard did not make is
// refused and left alone.
func (k *Kube) EnsureDataNamespace(ctx context.Context) error {
	nss := k.typed.CoreV1().Namespaces()
	got, err := nss.Get(ctx, DataNamespace, metav1.GetOptions{})
	if err == nil {
		if got.Labels[ManagedByLabel] != "hatchyard" || got.Labels[DataRoleLabel] != "data" {
			return fmt.Errorf("namespace %s was not made by Hatchyard, so Hatchyard leaves it alone and cannot run the shared databases there", DataNamespace)
		}
		if got.Status.Phase == corev1.NamespaceTerminating {
			return fmt.Errorf("namespace %s is being deleted. Wait a minute and try again", DataNamespace)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not look up namespace %s: %w", DataNamespace, err)
	}
	_, err = nss.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DataNamespace, Labels: map[string]string{
		podSecurityEnforce:          "baseline",
		podSecurityPrefix + "warn":  "restricted",
		podSecurityPrefix + "audit": "restricted",
		ManagedByLabel:              "hatchyard",
		DataRoleLabel:               "data",
	}}}, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		return k.EnsureDataNamespace(ctx)
	}
	if err != nil {
		return fmt.Errorf("could not create namespace %s: %w", DataNamespace, err)
	}
	return nil
}

// sharedAdminSecret is the Secret that keeps an instance's administrator
// values.
func sharedAdminSecret(instance string) string { return instance + "-admin" }

// SharedAdmin reads the instance's administrator password and config hash
// key from the data namespace, making them the first time. They are made
// once and never changed: the instance sets its administrator's password
// only when it first starts.
func (k *Kube) SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error) {
	if _, ok := shareddb.ByName(instance); !ok {
		return shareddb.Admin{}, fmt.Errorf("there is no shared instance %q", instance)
	}
	secrets := k.typed.CoreV1().Secrets(DataNamespace)
	name := sharedAdminSecret(instance)
	for range 2 {
		s, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			a := shareddb.Admin{Password: string(s.Data["password"]), Key: string(s.Data["key"])}
			if a.Password == "" || a.Key == "" {
				return a, fmt.Errorf("the Secret %s/%s lacks the shared %s's administrator values", DataNamespace, name, instance)
			}
			return a, nil
		}
		if !apierrors.IsNotFound(err) {
			return shareddb.Admin{}, fmt.Errorf("could not read the shared %s's administrator values: %w", instance, err)
		}
		pw, err := randomLetters(shareddb.PasswordLength)
		if err != nil {
			return shareddb.Admin{}, err
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return shareddb.Admin{}, err
		}
		_, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: DataNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"password": []byte(pw), "key": []byte(hex.EncodeToString(key))},
		}, metav1.CreateOptions{FieldManager: fieldManager})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return shareddb.Admin{}, fmt.Errorf("could not keep the shared %s's administrator values: %w", instance, err)
		}
		// Made now, or by someone else at the same moment: read it back.
	}
	return shareddb.Admin{}, fmt.Errorf("could not read the shared %s's administrator values", instance)
}

// randomLetters is n random letters and digits.
func randomLetters(n int) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	for i := range b {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", fmt.Errorf("could not make a random password: %w", err)
		}
		b[i] = alphabet[j.Int64()]
	}
	return string(b), nil
}

// ExecShared runs cmd, an argument list with no shell, in a ready pod of
// the shared instance, with stdin. It is ErrNoSharedInstance when the
// instance was never made.
func (k *Kube) ExecShared(ctx context.Context, instance string, cmd []string, stdin io.Reader) error {
	if _, ok := shareddb.ByName(instance); !ok {
		return fmt.Errorf("there is no shared instance %q", instance)
	}
	_, err := k.typed.AppsV1().Deployments(DataNamespace).Get(ctx, instance, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNoSharedInstance
	}
	if err != nil {
		return fmt.Errorf("could not look up the shared %s: %w", instance, err)
	}
	pod, err := k.PodFor(ctx, DataNamespace, AppLabel+"="+instance)
	if err != nil {
		return fmt.Errorf("the shared %s is not running: %w", instance, err)
	}
	return k.Exec(ctx, DataNamespace, pod, "app", cmd, stdin, io.Discard)
}

// maxSharedQueryOut is the most QueryShared reads of a command's output.
const maxSharedQueryOut = 256 << 10

// QueryShared runs cmd as ExecShared does, with no stdin, and returns its
// output (at most 256 KiB). It is ErrNoSharedInstance when the instance
// was never made.
func (k *Kube) QueryShared(ctx context.Context, instance string, cmd []string) (string, error) {
	if _, ok := shareddb.ByName(instance); !ok {
		return "", fmt.Errorf("there is no shared instance %q", instance)
	}
	_, err := k.typed.AppsV1().Deployments(DataNamespace).Get(ctx, instance, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", ErrNoSharedInstance
	}
	if err != nil {
		return "", fmt.Errorf("could not look up the shared %s: %w", instance, err)
	}
	pod, err := k.PodFor(ctx, DataNamespace, AppLabel+"="+instance)
	if err != nil {
		return "", fmt.Errorf("the shared %s is not running: %w", instance, err)
	}
	out := &limitedBuffer{max: maxSharedQueryOut}
	if err := k.Exec(ctx, DataNamespace, pod, "app", cmd, nil, out); err != nil {
		return "", err
	}
	return out.b.String(), nil
}

// limitedBuffer keeps the first max bytes written to it and drops the rest.
type limitedBuffer struct {
	b   strings.Builder
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

// RemoveSharedAccess deletes every way the app with id appID had to a
// shared instance: the NetworkPolicies in the data namespace that carry
// its id.
func (k *Kube) RemoveSharedAccess(ctx context.Context, appID string) error {
	if !appIDRe.MatchString(appID) {
		return fmt.Errorf("%q is not an app id", appID)
	}
	nps := k.typed.NetworkingV1().NetworkPolicies(DataNamespace)
	list, err := nps.List(ctx, metav1.ListOptions{LabelSelector: appSelector(appID)})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("could not list the app's ways to the shared databases: %w", err)
	}
	for _, np := range list.Items {
		if err := nps.Delete(ctx, np.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("could not take away the app's way to the shared databases (%s): %w", np.Name, err)
		}
	}
	return nil
}
