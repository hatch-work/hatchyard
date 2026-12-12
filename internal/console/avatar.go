package console

import (
	"net/http"
	"strconv"
)

// Avatars: each person picks a style and a colour on their account page, or
// uploads a photo (avatar_photo.go). The console draws styles as inline SVG
// (the "avatar" template in base.html, no style attributes, colours from
// CSS classes) and shows a photo as its own re-drawn PNG.

// Avatar is what the "avatar" template draws for one person.
type Avatar struct {
	Style    string // one of avatarStyles
	Colour   string // one of avatarPalette
	Initials string // shown by the initials style; escaped by the template
	Photo    string // address of the person's photo when Style is "photo"
}

type avatarStyle struct{ Name, Label string }

// avatarStyles are the styles a person may choose: their initials, or one
// of a few plain geometric patterns.
var avatarStyles = []avatarStyle{
	{"initials", "Initials"},
	{"dots", "Dots"},
	{"stripes", "Stripes"},
	{"rings", "Rings"},
	{"blocks", "Blocks"},
}

// avatarTone is one theme's background and the colour drawn on it.
type avatarTone struct{ BG, FG string }

type avatarColour struct {
	Name, Label string
	Light, Dark avatarTone
}

// avatarPalette are the colours a person may choose: muted tones that sit
// with the near-monochrome console, none of them a status colour. Each
// has a light-theme and a dark-theme pair; app.css holds the same values
// (TestAvatarPaletteContrast checks both, and their contrast).
var avatarPalette = []avatarColour{
	{"neutral", "Neutral", avatarTone{"#f5f5f5", "#171717"}, avatarTone{"#333333", "#fafafa"}},
	{"graphite", "Graphite", avatarTone{"#3f3f46", "#ffffff"}, avatarTone{"#d4d4d8", "#18181b"}},
	{"slate", "Slate", avatarTone{"#475569", "#ffffff"}, avatarTone{"#cbd5e1", "#18181b"}},
	{"navy", "Navy", avatarTone{"#334e68", "#ffffff"}, avatarTone{"#bccbdc", "#18181b"}},
	{"teal", "Teal", avatarTone{"#2f5d62", "#ffffff"}, avatarTone{"#b5d3d4", "#18181b"}},
	{"olive", "Olive", avatarTone{"#55603f", "#ffffff"}, avatarTone{"#c9d0b4", "#18181b"}},
	{"plum", "Plum", avatarTone{"#5d4a6e", "#ffffff"}, avatarTone{"#d5c8de", "#18181b"}},
	{"clay", "Clay", avatarTone{"#7a4b3a", "#ffffff"}, avatarTone{"#e2c6ba", "#18181b"}},
}

// The avatar every account has until its person chooses one; the store's
// migration gives existing accounts the same.
const (
	defaultAvatarStyle  = "initials"
	defaultAvatarColour = "neutral"
)

func validAvatarStyle(s string) bool {
	for _, st := range avatarStyles {
		if st.Name == s {
			return true
		}
	}
	return false
}

func validAvatarColour(c string) bool {
	for _, p := range avatarPalette {
		if p.Name == c {
			return true
		}
	}
	return false
}

// photoStyle is the style of an avatar that shows the person's photo. It is
// not in avatarStyles: it is offered only once a photo is uploaded.
const photoStyle = "photo"

// avatarOf is the avatar for an account, from its email address and stored
// choice. A stored value the console does not know (from a newer release,
// say) falls back to the default, so a page never draws an unknown class;
// so does the photo style with no photo.
func avatarOf(id int64, email, style, colour, photo string) Avatar {
	if style == photoStyle && photo != "" {
		if !validAvatarColour(colour) {
			colour = defaultAvatarColour
		}
		return Avatar{Style: photoStyle, Colour: colour, Initials: initials(email), Photo: avatarPhotoURL(id, photo)}
	}
	if !validAvatarStyle(style) {
		style = defaultAvatarStyle
	}
	if !validAvatarColour(colour) {
		colour = defaultAvatarColour
	}
	return Avatar{Style: style, Colour: colour, Initials: initials(email)}
}

// accountAvatar is the signed-in account's own avatar.
func accountAvatar(a *Account) Avatar {
	return avatarOf(a.ID, a.Email, a.AvatarStyle, a.AvatarColour, a.AvatarPhoto)
}

// avatarPhotoURL is where a person's photo is served. The version changes
// with every upload, so the address does too and a cached copy is never
// shown in place of a new photo.
func avatarPhotoURL(id int64, version string) string {
	return "/avatars/" + strconv.FormatInt(id, 10) + ".jpg?v=" + version
}

// aiAvatar stands for a call an AI key made.
var aiAvatar = Avatar{Style: defaultAvatarStyle, Colour: defaultAvatarColour, Initials: "AI"}

// supportAvatar marks what Hatchyard support did in a team's activity.
var supportAvatar = Avatar{Style: defaultAvatarStyle, Colour: defaultAvatarColour, Initials: "HY"}

// avatarChoice is one option on the account page's avatar form.
type avatarChoice struct {
	Value, Label string
	Checked      bool
	Preview      Avatar
}

// avatarChoices are the account page's options: each style drawn in the
// person's colour, and each colour drawn in their style.
func avatarChoices(a *Account) (styles, colours []avatarChoice) {
	cur := accountAvatar(a)
	if a.AvatarPhoto != "" {
		pv := avatarOf(a.ID, a.Email, photoStyle, a.AvatarColour, a.AvatarPhoto)
		styles = append(styles, avatarChoice{Value: photoStyle, Label: "Photo", Checked: cur.Style == photoStyle, Preview: pv})
	}
	for _, st := range avatarStyles {
		pv := cur
		pv.Style = st.Name
		styles = append(styles, avatarChoice{Value: st.Name, Label: st.Label, Checked: st.Name == cur.Style, Preview: pv})
	}
	for _, c := range avatarPalette {
		pv := cur
		pv.Colour = c.Name
		colours = append(colours, avatarChoice{Value: c.Name, Label: c.Label, Checked: c.Name == cur.Colour, Preview: pv})
	}
	return styles, colours
}

// setAvatar saves the signed-in person's avatar. Only a style and a colour
// from the lists above are taken; anything else changes nothing.
func (s *Server) setAvatar(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	style, colour := r.PostForm.Get("style"), r.PostForm.Get("colour")
	okStyle := validAvatarStyle(style) || (style == photoStyle && st.account.AvatarPhoto != "")
	if !okStyle || !validAvatarColour(colour) {
		s.renderAccount(w, r, http.StatusBadRequest, "Choose one of the styles and one of the colours shown. Nothing was changed.", "")
		return
	}
	if err := s.store.SetAvatar(st.account.ID, style, colour); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "avatar_changed", style+" "+colour)
	acct := *st.account
	acct.AvatarStyle, acct.AvatarColour = style, colour
	st.account = &acct
	s.renderAccount(w, r, http.StatusOK, "", "Your avatar is saved.")
}
