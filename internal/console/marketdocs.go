package console

// The marketplace docs: one Markdown file per catalog item, kept in the
// repository at docs/marketplace/<kind>/<name>.md. An item's page says just
// enough to get started and links here for the rest: what it can reach, how
// it is fenced in, its full setup, and every AI tool with its inputs and an
// example call. Each doc is made from the same view the page draws, so the
// two cannot disagree; TestMarketplaceDocsUpToDate fails when a committed
// doc differs, and rewrites them all with
//
//	HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// marketDocPath is an item's doc, relative to docs/marketplace.
func marketDocPath(it marketItem) string {
	return kindSlug(it.Kind()) + "/" + it.Name() + ".md"
}

// marketDoc is an item's doc in Markdown. Nothing in it depends on the
// console it runs in: no address, no asset version, no date.
func (s *Server) marketDoc(it marketItem) string {
	v := s.itemViewOf(it, "")
	s.mktItemOf(it, &v)
	m := v.Mkt
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	w("# %s\n\n", mdText(v.Title))
	w("<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:\n")
	w("     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->\n\n")
	w("%s\n\n", mdText(v.Summary))
	if m.UseWhen != "" {
		w("**Use this when** %s\n\n", mdText(lowerFirst(m.UseWhen)))
	}
	w("- Kind: %s\n", m.KindOne)
	pub := "Community"
	if v.Publisher != "" {
		pub = mdLink(v.Publisher, v.PublisherURL)
	}
	w("- Publisher: %s\n", pub)
	if v.Verified {
		w("- Verified: yes\n")
	} else {
		w("- Verified: no\n")
	}
	if v.Version != "" {
		w("- Version: %s\n", mdText(v.Version))
	}
	if v.License != "" {
		w("- Licence: %s\n", mdText(v.License))
	}
	if v.Category != "" {
		w("- Category: %s\n", mdText(categoryLabel(v.Category)))
	}
	if len(m.Tags) > 0 {
		w("- Tags: %s\n", mdText(strings.Join(m.Tags, ", ")))
	}
	w("\n")

	w("## What you get\n\n")
	row := func(g getRow) {
		w("- **%s**: %s\n", mdText(g.Title), mdText(g.Text))
	}
	for _, g := range m.Get {
		row(g)
	}
	if len(m.Parts) > 0 {
		w("Parts of this template:\n\n")
		for _, g := range m.Parts {
			row(g)
		}
		w("\n")
	}
	if len(m.Blocks) > 0 {
		w("Building blocks it uses (platform tools are installed first when the workspace does not have them yet):\n\n")
		for _, g := range m.Blocks {
			dir := "apps"
			if g.Tool != "" {
				dir = "tools"
			}
			name := path.Base(g.Href)
			w("- %s: %s\n", mdLink(g.Title, "../"+dir+"/"+name+".md"), mdText(g.Text))
		}
	}
	w("\n")

	s.docSetup(w, it, &v)
	docAccess(w, &v)
	docSecurity(w, &v)
	docTools(w, &v)

	if v.SourceURL != "" || v.DocsURL != "" || v.Homepage != "" {
		w("## Links\n\n")
		if v.SourceURL != "" {
			w("- Source code: %s\n", mdLink(v.SourceURL, v.SourceURL))
		}
		if v.DocsURL != "" {
			w("- Upstream docs: %s\n", mdLink(v.DocsURL, v.DocsURL))
		}
		if v.Homepage != "" && v.Homepage != v.SourceURL {
			w("- Website: %s\n", mdLink(v.Homepage, v.Homepage))
		}
		w("\n")
	}
	if v.IconCredit != "" {
		w("## Icon\n\n%s\n", mdLink(v.IconCredit, v.IconCreditURL))
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// docSetup is the full setup: how first-run setup happens and everything
// installing asks for.
func (s *Server) docSetup(w func(string, ...any), it marketItem, v *itemView) {
	m := v.Mkt
	w("## Setup\n\n")
	switch m.SetupMode {
	case "Automatic":
		w("Automatic: Hatchyard does the first-run setup.\n\n")
	case "Manual":
		w("Manual: you finish the first-run setup yourself.\n\n")
	default:
		w("Nothing to set up by hand.\n\n")
	}
	for _, f := range m.Setup {
		w("- **%s**: %s\n", mdText(f.Title), mdText(f.Text))
	}
	if len(m.Setup) > 0 {
		w("\n")
	}
	var asks []string
	if _, ok := it.(templateItem); ok {
		asks = append(asks, "**Name**: lower-case letters, digits and dashes, starting with a letter. It names the install and its repository, and becomes part of its address.")
	}
	for _, in := range m.Inputs {
		a := "**" + mdText(in.Name) + "**"
		if in.Describe != "" {
			a += ": " + mdText(in.Describe)
		}
		if in.Default != "" {
			a += " Default: " + mdCode(in.Default) + "."
		}
		if in.Secret {
			a += " Secret, never shown again."
		}
		asks = append(asks, a)
	}
	if ri, ok := it.(recipeItem); ok {
		asks = append(asks, "**Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.")
		var sizes []string
		for _, z := range v.Sizes {
			t := z.Name + " (" + z.CPU + ", " + z.Memory + " memory"
			if z.Storage != "" {
				t += ", " + z.Storage + " disk"
			}
			sizes = append(sizes, mdText(t+")"))
		}
		if len(sizes) > 0 {
			asks = append(asks, "**Size**: "+strings.Join(sizes, "; ")+". Hard limits: it cannot use more than the size you pick.")
		}
		for _, k := range ri.rec.ConfigOrder {
			c := ri.rec.Config[k]
			a := "**" + mdText(inputLabel(k)) + "**"
			if c.Describe != "" {
				a += ": " + mdText(c.Describe)
			}
			if c.Default != nil && !c.Secret {
				a += " Default: " + mdCode(*c.Default) + "."
			}
			if c.Secret {
				a += " Secret, sent write-only and never shown again."
			}
			asks = append(asks, a)
		}
	}
	for _, c := range v.CredNeeds {
		a := "**" + mdText(c.Title) + "** (" + mdCode(c.Type) + ")"
		if c.Optional {
			a += ", optional"
		}
		asks = append(asks, a+": you pick which of your team's credentials it uses. It goes into the secret store, never into settings.")
	}
	if m.Bundle != nil {
		for _, k := range m.Bundle.SetKeys {
			asks = append(asks, "**"+mdText(inputLabel(k))+"** ("+mdCode(k)+")")
		}
	}
	if len(asks) > 0 {
		w("Asked at install:\n\n")
		for _, a := range asks {
			w("- %s\n", a)
		}
		w("\n")
	}
}

// docAccess is "What it can access", worked out from the manifests.
func docAccess(w func(string, ...any), v *itemView) {
	m := v.Mkt
	w("## What it can access\n\n")
	src := "recipe"
	switch v.Kind {
	case kindTemplate:
		src = "template"
	case kindTool:
		src = "manifest"
	}
	w("Worked out from the %s, not taken from the publisher's word.\n\n", src)
	if bf := m.Bundle; bf != nil {
		if len(bf.Hosts) > 0 {
			w("- **Network**: internet-facing over HTTPS at %s, behind its own sign-in.\n", hostList(bf.Hosts))
		} else {
			w("- **Network**: no public address: only reachable inside the workspace.\n")
		}
		w("- **Your credentials**: none. It asks for no keys or passwords of yours.\n")
		if len(bf.Generated) > 0 || len(bf.SetupOutputs) > 0 {
			var parts []string
			if len(bf.Generated) > 0 {
				parts = append(parts, codeList(bf.Generated))
			}
			if len(bf.SetupOutputs) > 0 {
				parts = append(parts, "keys from its setup job: "+codeList(bf.SetupOutputs))
			}
			w("- **Secrets it makes**: %s. Kept in the gateway's secret store, never shown to your AI.\n", strings.Join(parts, "; "))
		} else {
			w("- **Secrets it makes**: none.\n")
		}
		if len(bf.Shares) > 0 {
			w("- **Shares**: %s, with the platform tools that need it. Each belongs to its own limited account.\n", codeList(bf.Shares))
		}
		if len(bf.ClusterAccess) > 0 {
			w("- **Outside its space**: %s: the only rights it has outside its own space.\n", codeList(bf.ClusterAccess))
		} else {
			w("- **Outside its space**: nothing.\n")
		}
		if len(bf.Requires) > 0 {
			var reqs []string
			for _, q := range bf.Requires {
				reqs = append(reqs, mdLink(q.Title, path.Base(q.Href)+".md"))
			}
			w("- **Needs**: %s, installed first.\n", strings.Join(reqs, ", "))
		}
		if len(bf.GrantOnly) > 0 {
			w("- **Extra rights**: %s: a key may be given this right without any tool; the gateway checks it itself.\n", codeList(bf.GrantOnly))
		}
		if bf.HasBackup {
			w("- **Backups**: its data is in the workspace's encrypted backups.\n")
		} else {
			w("- **Backups**: it keeps nothing that needs a backup.\n")
		}
	} else {
		var parts []string
		for _, c := range v.Components {
			p := mdText(c.Title) + " (" + mdText(c.Role) + ")"
			if c.Note != "" {
				p += ": " + mdText(strings.TrimRight(c.Note, "."))
			}
			parts = append(parts, p)
		}
		w("- **Installs**: %s.\n", strings.Join(parts, "; "))
		if len(v.CredNeeds) > 0 {
			var cs []string
			for _, c := range v.CredNeeds {
				t := mdText(c.Title) + " " + mdCode(c.Type)
				if c.Optional {
					t += " (optional)"
				}
				cs = append(cs, t)
			}
			w("- **Your credentials**: %s. You pick which of your team's credentials at install; it goes into the secret store, never into settings.\n", strings.Join(cs, "; "))
		} else {
			w("- **Your credentials**: none. It asks for no keys or passwords of yours.\n")
		}
		if len(v.SecretSettings) > 0 {
			w("- **Secrets you choose**: %s, sent write-only and never shown again.\n", codeList(v.SecretSettings))
		}
		var net []string
		if v.Kind == kindTemplate {
			net = append(net, "your code: built and deployed only into this workspace's own space, at the address the template names")
		}
		for _, c := range v.Components {
			if !c.Runs {
				continue
			}
			if c.Public {
				net = append(net, mdText(c.Title)+": yes, over HTTPS at "+hostList(c.Hosts))
			} else {
				net = append(net, mdText(c.Title)+": no, only reachable inside the workspace")
			}
		}
		w("- **Internet-facing**: %s.\n", strings.Join(net, "; "))
		w("- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.\n")
		if len(v.Sizes) > 0 {
			var zs []string
			for _, z := range v.Sizes {
				t := z.Name + ": " + z.CPU + ", " + z.Memory + " memory"
				if z.Storage != "" {
					t += ", " + z.Storage + " disk"
				}
				zs = append(zs, mdText(t))
			}
			w("- **Resources**: %s. Hard limits: it cannot use more than the size you pick.\n", strings.Join(zs, "; "))
		}
		var data []string
		if v.Kind == kindTemplate {
			data = append(data, "your code: in its own repository in your Gitea")
		}
		for _, c := range v.Components {
			if !c.Runs {
				continue
			}
			d := mdText(c.Title) + ": "
			if len(c.Volumes) > 0 {
				var vs []string
				for _, vol := range c.Volumes {
					vs = append(vs, mdCode(vol.Path)+", "+mdText(vol.Size))
				}
				d += strings.Join(vs, "; ")
			} else {
				d += "nothing between restarts"
			}
			if len(c.Generated) > 0 {
				d += " (makes its own " + mdText(strings.Join(c.Generated, ", ")) + ", kept in the secret store)"
			}
			data = append(data, d)
		}
		w("- **Data it keeps**: %s.\n", strings.Join(data, "; "))
	}
	tv := m.Tools
	switch {
	case tv.Total > 0:
		w("- **AI tools**: %d tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.\n", tv.Total)
	case len(v.Tools) > 0:
		w("- **AI tools**: %s\n", mdText(strings.Join(v.Tools, " ")))
	case tv.FromApp != "":
		w("- **AI tools**: %s\n", mdText(tv.FromApp))
	default:
		w("- **AI tools**: none. It offers your AI no tools.\n")
	}
	w("\n")
}

// docSecurity is what runs and how it is fenced in.
func docSecurity(w func(string, ...any), v *itemView) {
	m := v.Mkt
	w("## Security\n\n")
	switch {
	case v.Verified:
		t := "Verified: reviewed by " + mdText(v.Publisher) + " and shipped inside this Hatchyard release."
		if v.Kind != kindTool {
			t += " It runs the project's own image, pinned by digest, as its own non-root user."
		}
		w("%s\n\n", t)
	case v.Kind == kindTool:
		w("Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.\n\n")
	case v.AnyRoot:
		w("Not verified. Part of it runs as root, and only listings whose every part runs as its own user can be verified. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.\n\n")
	default:
		w("Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.\n\n")
	}
	if bf := m.Bundle; bf != nil {
		if bf.Chart != "" {
			w("- **Installs**: the %s Helm chart, version %s, pinned, from %s.\n", mdCode(bf.Chart), mdCode(bf.ChartVersion), mdCode(bf.ChartRepo))
		}
		t := "kept apart from your other apps, and removed with it."
		if len(bf.Hosts) > 0 {
			t += " Only the hosts above are published."
		}
		w("- **Its own space**: %s\n", t)
		if sc := m.Scan; sc != nil {
			w("- **Scan**: %s\n", scanText(sc))
		}
	}
	for _, c := range v.Components {
		if !c.Runs {
			continue
		}
		var parts []string
		if c.Build {
			parts = append(parts, "built in your workspace from a pinned commit")
		} else {
			parts = append(parts, mdCode(c.Image)+", pinned by digest "+mdCode(c.Digest))
		}
		if c.Scan != nil {
			parts = append(parts, "scan: "+scanText(c.Scan))
		} else {
			parts = append(parts, "not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result")
		}
		switch {
		case c.Root:
			parts = append(parts, "runs as root")
		case c.User != "":
			parts = append(parts, "runs as uid "+c.User)
		}
		if c.ReadOnlyRoot {
			parts = append(parts, "read-only filesystem")
		} else {
			parts = append(parts, "writable filesystem")
		}
		w("- **%s**: %s.\n", mdText(c.Title), strings.Join(parts, "; "))
	}
	if v.Kind == kindTemplate {
		w("- **Your code**: every push is built in your workspace and scanned before it deploys; a critical finding stops the deploy.\n")
	}
	if v.Kind != kindTool {
		w("- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.\n")
	}
	if v.AnyRoot {
		w("\nPart of this runs as root inside its container because the upstream image needs it. Hatchyard still applies everything above, but a flaw there is more serious than in an app that runs as its own user.\n")
	}
	w("\n")
}

// docTools is every AI tool with its inputs and an example call.
func docTools(w func(string, ...any), v *itemView) {
	tv := v.Mkt.Tools
	w("## Tools your AI gets\n\n")
	switch {
	case tv.Total == 0 && tv.FromApp != "":
		w("%s\n\n", mdText(tv.FromApp))
		return
	case tv.Total == 0 && len(v.Tools) > 0:
		for _, t := range v.Tools {
			w("- %s\n", mdText(t))
		}
		w("\n")
		return
	case tv.Total == 0:
		w("None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.\n\n")
		return
	}
	w("%d tools: %d read, %d write.\n\n", tv.Total, tv.Read, tv.Write)
	w("Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.\n\n")
	if tv.ForTemplate {
		w("Least privilege: the key Hatchyard makes to set %s up may only %s, and it stops working within 2 hours. Each group below says whether that key holds its right.\n\n", mdText(v.Title), codeList(tv.KeyGrants))
	}
	for _, g := range tv.Groups {
		rw := "read"
		if g.Write {
			rw = "write"
		}
		w("### %s %s (%s)\n\n", mdText(g.Title), mdText(g.Scope), rw)
		w("Needs the right %s. %s.", mdCode(g.Grant), plainCount(len(g.Tools), "tool", "tools"))
		if tv.ForTemplate {
			if g.KeyHas {
				w(" The template's own key holds this right.")
			} else {
				w(" The template's own key does not hold this right.")
			}
		}
		w("\n\n")
		for _, t := range g.Tools {
			w("#### %s\n\n", mdCode(t.Name))
			if t.Description != "" {
				w("%s\n\n", mdText(t.Description))
			}
			if len(t.Inputs) == 0 {
				w("No inputs.\n\n")
			} else {
				w("| Input | Type | Required | Description |\n| --- | --- | --- | --- |\n")
				for _, in := range t.Inputs {
					req := "optional"
					if in.Required {
						req = "required"
					}
					w("| %s | %s | %s | %s |\n", mdCell(mdCode(in.Name)), mdCell(mdText(in.Type)), req, mdCell(mdText(in.Description)))
				}
				w("\n")
			}
			w("Example call:\n\n```json\n%s\n```\n\n", t.Example)
		}
	}
}

func scanText(sc *imageScan) string {
	head := "no critical or high"
	if !sc.Clean {
		head = fmt.Sprintf("%d critical, %d high", sc.Critical, sc.High)
	}
	return fmt.Sprintf("%s (%s, %s: %d critical, %d high, %d medium, %d low)", head, mdText(sc.Scanner), mdText(sc.Date), sc.Critical, sc.High, sc.Medium, sc.Low)
}

// hostList is public hosts as code: `name.<your domain>`.
func hostList(hosts []string) string {
	var out []string
	for _, h := range hosts {
		out = append(out, mdCode(h+".<your domain>"))
	}
	return strings.Join(out, ", ")
}

func codeList(items []string) string {
	var out []string
	for _, s := range items {
		out = append(out, mdCode(s))
	}
	return strings.Join(out, ", ")
}

// mdText is manifest text made safe for Markdown: on one line, with no
// HTML and nothing read as emphasis or a link.
var mdEscaper = strings.NewReplacer("\\", "\\\\", "<", "&lt;", ">", "&gt;", "*", "\\*", "_", "\\_", "`", "\\`", "[", "\\[", "]", "\\]")

func mdText(s string) string {
	return mdEscaper.Replace(strings.Join(strings.Fields(s), " "))
}

// mdCode is text as an inline code span, with backticks it holds kept out.
func mdCode(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

// mdCell keeps a table cell in its column.
func mdCell(s string) string { return strings.ReplaceAll(s, "|", "\\|") }

// mdLink is a link to an https address or a sibling doc, else the text
// alone.
func mdLink(text, href string) string {
	if href == "" || strings.ContainsAny(href, " ()<>") || (strings.Contains(href, ":") && !strings.HasPrefix(href, "https://")) {
		return mdText(text)
	}
	return "[" + mdText(text) + "](" + href + ")"
}

// lowerFirst lowers a sentence's first letter, to follow words such as
// "Use this when". A word in capitals, such as an acronym, stays as it is.
func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 || !unicode.IsUpper(r) {
		return s
	}
	if r2, _ := utf8.DecodeRuneInString(s[n:]); unicode.IsUpper(r2) {
		return s
	}
	return string(unicode.ToLower(r)) + s[n:]
}
