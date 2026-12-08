package console

import (
	"net/url"
	"strings"
	"testing"
)

// A social network's app keys: the form names the network (owner,
// 2026-12-09: the one place another company's name is shown) and its note
// says where to make the app and which address to give it, on the add
// form and the change form. Only the secret is a password field.
func TestSocialKeysFormShowsTheNote(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("boss@example.test", "a long test password", false)
	b := e.browser("192.0.2.100")
	b.mustSignIn("boss@example.test", "a long test password")
	const note = "https://social.&lt;your domain&gt;/integrations/social/linkedin"
	body := b.do("GET", "/credentials/new?type=social.linkedin", nil).Body.String()
	for _, want := range []string{"LinkedIn app keys", note, `id="f_client_id" name="f_client_id" type="text"`, `id="f_client_secret" name="f_client_secret" type="password"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the add form does not show %q", want)
		}
	}
	id := b.mustAddCredential("social.linkedin", "Company page app", "me", url.Values{"f_client_id": {"86abcdefgh1234"}, "f_client_secret": {"WPL_AP1.example"}})
	if body := b.do("GET", "/credentials/"+id+"/edit", nil).Body.String(); !strings.Contains(body, note) {
		t.Error("the change form does not show the note")
	}
}
