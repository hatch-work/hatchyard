package kube

// The building blocks' sign-in Secrets (gateway.SigninSecrets): the
// gateway writes a block's sign-in client into the Secret
// gateway.BundleSigninSecret in the block's namespace. The block's own
// manifests make that Secret, empty, and a Role that lets the gateway's
// service account get and patch it and nothing else, so the gateway needs
// no wider grant. The values are sent in the body only, never in a URL or
// an error.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// SigninSecrets is gateway.SigninSecrets over the Kubernetes API.
type SigninSecrets struct {
	E *Executor
}

var _ gateway.SigninSecrets = SigninSecrets{}

// signinNamespaces are the namespaces whose sign-in Secret the gateway
// writes: the building blocks that can sign people in.
var signinNamespaces = []string{"gitea", "jenkins"}

func (s SigninSecrets) path(namespace string) (string, error) {
	if !slices.Contains(signinNamespaces, namespace) {
		return "", fmt.Errorf("%s has no sign-in Secret", namespace)
	}
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/secrets/" + gateway.BundleSigninSecret, nil
}

// PutSigninSecret sets the Secret's key and secret.
func (s SigninSecrets) PutSigninSecret(ctx context.Context, namespace, clientID, secret string) error {
	p, err := s.path(namespace)
	if err != nil {
		return err
	}
	if clientID == "" || secret == "" {
		return errors.New("the sign-in client is empty")
	}
	body, err := json.Marshal(map[string]any{"data": map[string]string{
		"key":    base64.StdEncoding.EncodeToString([]byte(clientID)),
		"secret": base64.StdEncoding.EncodeToString([]byte(secret)),
	}})
	if err != nil {
		return err
	}
	_, err = s.E.do(ctx, "PATCH", p, "", body, "application/merge-patch+json")
	return signinErr(err)
}

// ClearSigninSecret takes the key and secret out of the Secret. A Secret
// that is gone (the block was removed) is cleared already.
func (s SigninSecrets) ClearSigninSecret(ctx context.Context, namespace string) error {
	p, err := s.path(namespace)
	if err != nil {
		return err
	}
	_, err = s.E.do(ctx, "PATCH", p, "", []byte(`{"data":{"key":null,"secret":null}}`), "application/merge-patch+json")
	var ue *gateway.UpstreamError
	if errors.As(err, &ue) && ue.Status == 404 {
		return nil
	}
	return signinErr(err)
}

// signinErr is err in words that never hold the body that was sent: the
// cluster's own message may quote it, so only its status is kept.
func signinErr(err error) error {
	var ue *gateway.UpstreamError
	if errors.As(err, &ue) {
		switch ue.Status {
		case 403:
			return errors.New("the gateway's service account may not change the sign-in Secret; apply the building block again")
		case 404:
			return errors.New("the sign-in Secret is missing; apply the building block again")
		}
		return fmt.Errorf("the cluster answered %d to the change of the sign-in Secret", ue.Status)
	}
	return err
}
