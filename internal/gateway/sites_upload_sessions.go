package gateway

// Upload sessions: an MCP message holds at most MaxRequestBody, so an AI
// sends a larger site in parts. sites.upload_begin opens a session,
// sites.upload_part adds files to it, each part checked at once as
// sites.upload checks its files and the caps counted across the whole
// session, and sites.upload_finish commits it as one commit, through
// sites.upload's own code (uploadToSite). A session begun without app is
// for templates.install, which takes its upload_id instead of files.
//
// A session belongs to the key that began it: another key is told there
// is no such upload. Each key holds at most uploadSessionsPerKey open,
// the server uploadSessionsTotal. A session ends uploadSessionIdle after
// its last accepted part, uploadSessionMaxLife after it began, or when
// sites.upload_cancel ends it. Its files wait on disk in a private folder under the
// gateway's data folder (Options.UploadStagingDir, 0700), one 0600 file
// each, named by a hash of the session and the path, never by the path.
// They are deleted on finish, at expiry, and when the gateway starts.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/upload"
)

// The upload session tools.
const (
	SitesUploadBeginTool  = "sites.upload_begin"
	SitesUploadPartTool   = "sites.upload_part"
	SitesUploadFinishTool = "sites.upload_finish"
	SitesUploadCancelTool = "sites.upload_cancel"
)

// UploadSessionTools are the upload session tools: the sites tools'
// publish scope gives them, and so does any grant that gives
// templates.install (alsoAllowedWith), as an upload can be for it.
var UploadSessionTools = []string{SitesUploadBeginTool, SitesUploadPartTool, SitesUploadFinishTool, SitesUploadCancelTool}

// alsoAllowedWith gives a tool to every key that may call another
// bundle's tool (allowed), as a scope lists only its own bundle's tools.
// It is the one rule both the tool check and sessionGrants go by.
var alsoAllowedWith = map[string]string{
	SitesUploadBeginTool:  TemplatesInstallTool,
	SitesUploadPartTool:   TemplatesInstallTool,
	SitesUploadFinishTool: TemplatesInstallTool,
	SitesUploadCancelTool: TemplatesInstallTool,
}

// uploadSession is one upload sent in parts.
type uploadSession struct {
	id string
	// key is the name of the key that began it; app the site's id, or ""
	// for templates.install.
	key, app string
	dir      string
	stream   *upload.Stream
	// begun is when it began; last when it began or last took a part.
	begun, last time.Time
	// busy is set while a part or the finish runs: one at a time.
	busy bool
}

// uploadSessions are the open sessions, by id.
type uploadSessions struct {
	mu sync.Mutex
	m  map[string]*uploadSession
}

// expires is when s ends unless a part comes.
func (s *uploadSession) expires() time.Time { return s.expiresAfter(s.last) }

// expiresAfter is when s ends after a part accepted at t: idle, or at
// its life's end, whichever comes first.
func (s *uploadSession) expiresAfter(t time.Time) time.Time {
	end := s.begun.Add(uploadSessionMaxLife)
	if idle := t.Add(uploadSessionIdle); idle.Before(end) {
		return idle
	}
	return end
}

// uploadGoneMessage says why an upload id is not there.
var uploadGoneMessage = fmt.Sprintf("an upload ends %d minutes after its last part, %d hours after it began, or when cancelled",
	int(uploadSessionIdle/time.Minute), int(uploadSessionMaxLife/time.Hour))

// clearUploadStaging empties the staging folder, as the gateway starts:
// no session outlives the process that held it.
func (g *Gateway) clearUploadStaging() error {
	dir := g.opts.UploadStagingDir
	if dir == "" {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("the upload staging folder could not be emptied: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("the upload staging folder could not be made: %w", err)
	}
	return os.Chmod(dir, 0o700)
}

// stagedName is the file a session keeps the file at p in: a hash, so no
// part of the path reaches the disk.
func stagedName(id, p string) string {
	h := sha256.Sum256([]byte(id + "\x00" + p))
	return hex.EncodeToString(h[:])
}

// sweepUploads ends every session past its end (expires). Callers
// hold u.mu.
func (g *Gateway) sweepUploads() {
	u := &g.uploadSessions
	now := g.now()
	for id, s := range u.m {
		if !s.busy && !now.Before(s.expires()) {
			delete(u.m, id)
			_ = os.RemoveAll(s.dir)
		}
	}
}

// SweepUploadSessions ends the sessions past their end and
// deletes their files; the template runner's tick calls it.
func (g *Gateway) SweepUploadSessions() {
	g.uploadSessions.mu.Lock()
	defer g.uploadSessions.mu.Unlock()
	g.sweepUploads()
}

// beginUpload opens a session for keyName: for the site app (its id), or
// for templates.install when app is "".
func (g *Gateway) beginUpload(keyName, app string) (*uploadSession, error) {
	if g.opts.UploadStagingDir == "" {
		return nil, refuse(http.StatusConflict, "this server keeps no upload parts; send the files in one call")
	}
	u := &g.uploadSessions
	u.mu.Lock()
	defer u.mu.Unlock()
	g.sweepUploads()
	mine := 0
	for _, s := range u.m {
		if s.key == keyName {
			mine++
		}
	}
	if mine >= uploadSessionsPerKey {
		return nil, refuse(http.StatusTooManyRequests, "this key has %d uploads open already; finish one, or wait until one ends %d minutes after its last part", mine, int(uploadSessionIdle/time.Minute))
	}
	if len(u.m) >= uploadSessionsTotal {
		return nil, refuse(http.StatusServiceUnavailable, "the server has %d uploads open already; try again in a few minutes", len(u.m))
	}
	b := make([]byte, uploadIDBytes)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(b)
	dir := filepath.Join(g.opts.UploadStagingDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, asServerError("the upload could not be begun", err)
	}
	now := g.now()
	s := &uploadSession{id: id, key: keyName, app: app, dir: dir, stream: upload.NewStream(), begun: now, last: now}
	if u.m == nil {
		u.m = map[string]*uploadSession{}
	}
	u.m[id] = s
	return s, nil
}

// takeUpload is keyName's session id, marked busy until release. Another
// key's session is not there for it. Sessions go by the key's name, and
// a member token's name is MemberKeyPrefix and the member's sub: every
// token of one member (each AI tool they connect) shares that member's
// sessions and their per-key limit. That is meant: the tokens act as the
// same person, with the same grants. release with
// accepted true, after a part was taken, restarts the idle clock; a
// refused part or a failed finish does not.
func (g *Gateway) takeUpload(keyName, id string) (s *uploadSession, release func(accepted bool), err error) {
	u := &g.uploadSessions
	u.mu.Lock()
	defer u.mu.Unlock()
	g.sweepUploads()
	s, ok := u.m[id]
	if !ok || s.key != keyName {
		return nil, nil, refuse(http.StatusNotFound, "there is no upload %s for this key; %s. Begin again with %s", upload.Show(id), uploadGoneMessage, SitesUploadBeginTool)
	}
	if s.busy {
		return nil, nil, refuse(http.StatusConflict, "another part of upload %s is being saved; send the parts one at a time", id)
	}
	s.busy = true
	return s, func(accepted bool) {
		u.mu.Lock()
		defer u.mu.Unlock()
		s.busy = false
		if accepted {
			s.last = g.now()
		}
	}, nil
}

// endUpload ends s and deletes its files.
func (g *Gateway) endUpload(s *uploadSession) {
	u := &g.uploadSessions
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.m, s.id)
	_ = os.RemoveAll(s.dir)
}

// addPart checks files and keeps them in s. A refused part keeps nothing:
// the stream puts every file it wrote back as it was (upload.Keeper).
func (s *uploadSession) addPart(files []upload.File) error {
	return s.stream.Add(files, s)
}

// set reads s's files back as one checked upload; refused while a file
// sent in pieces is open.
func (s *uploadSession) set() (*upload.Set, error) {
	return s.stream.Finish(s)
}

// staged is the file s keeps the file at p in.
func (s *uploadSession) staged(p string) string { return filepath.Join(s.dir, stagedName(s.id, p)) }

// Write puts data at offset at of the file kept for p (upload.Keeper):
// a new 0600 file at 0, else one that holds exactly at bytes.
func (s *uploadSession) Write(p string, at int, data []byte) error {
	flags := os.O_WRONLY
	if at == 0 {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(s.staged(p), flags, 0o600)
	if err != nil {
		return err
	}
	if info, err := f.Stat(); err != nil || info.Size() != int64(at) {
		f.Close()
		return errors.New("the file kept so far is not the size its pieces add up to")
	}
	if _, err := f.WriteAt(data, int64(at)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Truncate cuts the file kept for p to size bytes, or removes it at 0.
func (s *uploadSession) Truncate(p string, size int) error {
	if size == 0 {
		return os.Remove(s.staged(p))
	}
	return os.Truncate(s.staged(p), int64(size))
}

// Read is the file kept for p.
func (s *uploadSession) Read(p string) ([]byte, error) { return os.ReadFile(s.staged(p)) }

// sessionGrants refuses keyName's key a session for app (a site's name or
// id; "" for templates.install) unless it may call the tool the session
// ends in: sites.upload with its grants, or templates.install. It answers
// the site.
func (g *Gateway) sessionGrants(ctx context.Context, key Key, app string) (App, error) {
	if app == "" {
		if !g.Allowed(key, TemplatesInstallTool) {
			return App{}, refuse(http.StatusForbidden, "an upload for templates.install needs what %s needs: the grant templates:deploy", TemplatesInstallTool)
		}
		return App{}, nil
	}
	if !g.Allowed(key, SitesUploadTool) {
		return App{}, refuse(http.StatusForbidden, "an upload to a site needs sites:publish, as %s does", SitesUploadTool)
	}
	if err := checkSiteGrants(key); err != nil {
		return App{}, err
	}
	return g.siteApp(ctx, app)
}

// uploadSessionTools are the session tools.
func uploadSessionTools(g *Gateway) []Tool {
	limits := fmt.Sprintf("Each part must fit in one MCP message of %d MB: keep a part's files under about %d KB as sent (base64 counts as sent). "+
		"The caps (%d files, %d MB a file, %d MB in all) count across the whole upload; a path sent twice, in any part, is refused. "+
		"An upload belongs to the key that began it; %s (%s).",
		MaxRequestBody>>20, uploadPartBytes>>10, upload.MaxFiles, upload.MaxFileBytes>>20, upload.MaxTotalBytes>>20, uploadGoneMessage, SitesUploadCancelTool)
	idSchema := `"upload_id":{"type":"string","description":"The id ` + SitesUploadBeginTool + ` answered"}`
	return []Tool{
		{
			Name: SitesUploadBeginTool,
			Description: "Begin an upload of a website's files in parts, for a site too big for one call: under about " + strconv.Itoa(uploadPartBytes>>10) + " KB, send the files directly with " +
				SitesUploadTool + " or templates.install instead. With app (a site's name or id), the upload replaces that site's files when finished with " + SitesUploadFinishTool +
				", and needs what " + SitesUploadTool + " needs. Without app, it is for a new site: give its upload_id to templates.install (it needs templates:deploy). " +
				"Then send the files with " + SitesUploadPartTool + ". Answers upload_id, expires_at and max_part_bytes. " + limits,
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"app":{"type":"string","description":"The site's name, from apps.list or hatchyard.where, or its id; leave out for templates.install"}` +
				`},"additionalProperties":false}`),
			Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					App string `json:"app"`
				}
				if err := strictJSON(args, &in); err != nil {
					return nil, errors.New("the only argument is app, a site's name or id, or nothing for templates.install")
				}
				c := ctxOf(ctx)
				key, _ := keyFrom(c)
				a, err := g.sessionGrants(c, key, in.App)
				if err != nil {
					return nil, err
				}
				if a.ID != "" {
					// Refused now, not after every part: a site this
					// upload could not replace.
					if _, err := g.siteOf(c, key.Name, a, uploadTools); err != nil {
						return nil, err
					}
				}
				s, err := g.beginUpload(key.Name, a.ID)
				if err != nil {
					return nil, err
				}
				return json.Marshal(UploadSessionBegun{UploadID: s.id, ExpiresAt: s.expires().UTC(), MaxPartBytes: uploadPartBytes})
			},
		},
		{
			Name: SitesUploadPartTool,
			Description: "Add files to an upload begun with " + SitesUploadBeginTool + ". " + uploadFilesHelp + " " + limits +
				" A file too big for one part goes in pieces, in this or later parts: each piece has the file's path, offset (the bytes of the file sent before it, so 0 first) and more (true on every piece but the last). " +
				"A piece must come at the offset the file has reached, or the part is refused; several files may be open at once. The caps count the whole file; whether it is a secret file or an archive is checked once its last piece is in. " +
				"Each part is checked at once: a refused part adds nothing, and the upload stays as it was. Answers files_received, bytes_received, skipped and open_files (each file whose last piece has not come, with bytes_received, the next piece's offset), for the whole upload so far. " +
				"An upload with open files cannot be finished.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` + idSchema + `,"files":` + uploadPartFilesSchema +
				`},"required":["upload_id","files"],"additionalProperties":false}`),
			Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					UploadID string        `json:"upload_id"`
					Files    []upload.File `json:"files"`
				}
				if err := strictJSON(args, &in); err != nil {
					return nil, errors.New("the arguments must be upload_id and files (a list of {path, content, encoding}, with offset and more for a piece of a file)")
				}
				key, _ := keyFrom(ctxOf(ctx))
				s, release, err := g.takeUpload(key.Name, in.UploadID)
				if err != nil {
					return nil, err
				}
				if err := s.addPart(in.Files); err != nil {
					release(false)
					var qe *queueError
					if errors.As(err, &qe) {
						return nil, err
					}
					return nil, refuse(http.StatusBadRequest, "%s; nothing of this part was added", err.Error())
				}
				ans := UploadPartReceived{FilesReceived: s.stream.Files(), BytesReceived: s.stream.Bytes(), Skipped: s.stream.Skipped(), OpenFiles: s.stream.Open(), ExpiresAt: s.expiresAfter(g.now()).UTC()}
				release(true)
				return json.Marshal(ans)
			},
		},
		{
			Name: SitesUploadFinishTool,
			Description: "Finish an upload begun with " + SitesUploadBeginTool + " for a site: its files replace the site's files in one commit, exactly as " + SitesUploadTool +
				" does, with the same answer. An upload begun without app is finished by templates.install instead (its upload_id). message is the commit message; Uploaded by <you> when left out.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` + idSchema + `,` +
				`"message":{"type":"string","description":"The commit message; Uploaded by <you> when left out"}` +
				`},"required":["upload_id"],"additionalProperties":false}`),
			Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					UploadID string `json:"upload_id"`
					Message  string `json:"message"`
				}
				if err := strictJSON(args, &in); err != nil {
					return nil, errors.New("the arguments must be upload_id and message")
				}
				c := ctxOf(ctx)
				key, _ := keyFrom(c)
				s, release, err := g.takeUpload(key.Name, in.UploadID)
				if err != nil {
					return nil, err
				}
				defer release(false)
				if s.app == "" {
					return nil, refuse(http.StatusConflict, "upload %s is for a new site: give its upload_id to templates.install", s.id)
				}
				// The grants are checked again: they may have changed
				// since the upload began.
				if _, err := g.sessionGrants(c, key, s.app); err != nil {
					return nil, err
				}
				done, err := g.uploads.take(c)
				if err != nil {
					return nil, err
				}
				defer done()
				set, err := s.set()
				if err != nil {
					return nil, refuse(http.StatusBadRequest, "%s", err.Error())
				}
				res, err := g.uploadToSite(c, key, s.app, set, in.Message)
				if err != nil {
					return nil, err
				}
				g.endUpload(s)
				return json.Marshal(res)
			},
		},
		{
			Name: SitesUploadCancelTool,
			Description: "Cancel an upload begun with " + SitesUploadBeginTool + ": it ends at once and the files sent so far are deleted; nothing is committed. " +
				"Use it to start over, or to free one of this key's " + strconv.Itoa(uploadSessionsPerKey) + " open uploads.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` + idSchema + `},"required":["upload_id"],"additionalProperties":false}`),
			Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				var in struct {
					UploadID string `json:"upload_id"`
				}
				if err := strictJSON(args, &in); err != nil {
					return nil, errors.New("the only argument is upload_id")
				}
				key, _ := keyFrom(ctxOf(ctx))
				s, release, err := g.takeUpload(key.Name, in.UploadID)
				if err != nil {
					return nil, err
				}
				g.endUpload(s)
				release(false)
				return json.Marshal(UploadCancelled{UploadID: s.id, Cancelled: true})
			},
		},
	}
}

// installUploadSet is the set of keyName's upload session id for
// templates.install, with done to call once the install has it: it ends
// the session. release gives the session back either way.
func (g *Gateway) installUploadSet(ctx context.Context, keyName, id string) (set *upload.Set, done, release func(), err error) {
	s, take, err := g.takeUpload(keyName, id)
	if err != nil {
		return nil, nil, nil, err
	}
	rel := func() { take(false) }
	if s.app != "" {
		rel()
		return nil, nil, nil, refuse(http.StatusConflict, "upload %s is for an existing site: finish it with %s", s.id, SitesUploadFinishTool)
	}
	gate, err := g.uploads.take(ctx)
	if err != nil {
		rel()
		return nil, nil, nil, err
	}
	set, err = s.set()
	if err != nil {
		gate()
		rel()
		return nil, nil, nil, refuse(http.StatusBadRequest, "%s", err.Error())
	}
	return set, func() { g.endUpload(s) }, func() { gate(); rel() }, nil
}
