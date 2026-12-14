package connector

// Joining (design §10 "Names and joining"): the connector sends its join
// code and its own public key to https://<endpoint>/join and keeps the
// answer in its data directory, so later starts need no code. Its private
// key never leaves the machine. Certificates are checked as usual: there
// is no way to turn that off.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// Files in the connector's data directory.
const (
	// DefaultDataDir is where the connector keeps its key and its join
	// (a Docker volume).
	DefaultDataDir = "/data"
	// KeyFileName holds the connector's private key.
	KeyFileName = "key"
	// StateFileName holds the join's answer.
	StateFileName = "state.json"
	// JoinTimeout bounds the join request.
	JoinTimeout = 30 * time.Second
	// maxJoinAnswer caps the answer read.
	maxJoinAnswer = 64 << 10
)

// Plain words for join refusals.
const (
	JoinGoneWords    = "This join code was already used or has expired. Make a new connector in Hatchyard and use its new command, then remove the old connector there."
	JoinInvalidWords = "This join code isn't valid. Copy the whole command again from Hatchyard, or make a new connector there and use its new command."
	// NotJoinedWords is a start with no saved join and no code.
	NotJoinedWords = "This connector hasn't joined yet: its saved data (%s) is empty and no join code (HATCHYARD_JOIN) was given. If its data was lost, make a new connector in Hatchyard, run its new command, and remove the old connector there."
)

// State is the join's answer, as kept in StateFileName.
type State struct {
	ServerPublicKey string `json:"server_public_key"`
	Address         string `json:"address"`
	Endpoint        string `json:"endpoint"`
	// Names is the suffix (".team.example.com") of the team's app names:
	// the connector forwards names under it.
	Names string `json:"names"`
}

// check refuses an answer the connector could not use.
func (s State) check() error {
	if k, err := tunnel.ParsePublicKey(s.ServerPublicKey); err != nil || k == (tunnel.PublicKey{}) {
		return errors.New("the server's answer holds no usable server key")
	}
	a, err := netip.ParseAddr(s.Address)
	if err != nil || tunnel.ValidPeerAddr(a) != nil {
		return errors.New("the server's answer holds no usable address")
	}
	if _, _, err := splitEndpoint(s.Endpoint); err != nil || strings.ContainsAny(s.Endpoint, ":[") {
		return errors.New("the server's answer holds no usable endpoint")
	}
	if !validSuffix(s.Names) {
		return errors.New("the server's answer holds no usable app names")
	}
	return nil
}

// validSuffix is ".label.label…" of letters, digits and hyphens.
func validSuffix(x string) bool {
	if len(x) < 2 || x[0] != '.' || len(x) > 253 {
		return false
	}
	for _, label := range strings.Split(x[1:], ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// LoadState reads the saved join from dir; ok is false when there is none.
func LoadState(dir string) (State, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, StateFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("the saved join (%s) could not be read: %w", filepath.Join(dir, StateFileName), err)
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return State{}, false, fmt.Errorf("the saved join (%s) is damaged; make a new connector in Hatchyard and remove this one", filepath.Join(dir, StateFileName))
	}
	if err := s.check(); err != nil {
		return State{}, false, fmt.Errorf("the saved join (%s) is not usable (%v); make a new connector in Hatchyard and remove this one", filepath.Join(dir, StateFileName), err)
	}
	return s, true, nil
}

// SaveState writes s to dir, readable only by its owner (os.CreateTemp
// makes the file 0600), replacing the file in one step.
func SaveState(dir string, s State) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return fmt.Errorf("the join could not be saved in %s: %w", dir, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("the join could not be saved: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("the join could not be saved: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, StateFileName)); err != nil {
		return fmt.Errorf("the join could not be saved: %w", err)
	}
	return nil
}

// CheckWritable makes and removes a file in dir, so a volume the
// connector can't write to stops it before its join code is spent.
func CheckWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-check-*")
	if err != nil {
		return fmt.Errorf("the connector can't write to its data folder %s (%v), so it didn't use its join code. Give the connector's user write access to that volume and start it again", dir, err)
	}
	name := f.Name()
	f.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("the connector can't tidy its data folder %s (%v), so it didn't use its join code. Give the connector's user write access to that volume and start it again", dir, err)
	}
	return nil
}

// JoinRequest is what the connector sends.
type JoinRequest struct {
	Code       string `json:"code"`
	PublicKey  string `json:"public_key"`
	Version    string `json:"version"`
	LANAddress string `json:"lan_address"`
}

// Join sends the code and the public key to https://<endpoint host>/join
// and returns the checked answer. client nil means a plain client with
// JoinTimeout; its certificate checks are never relaxed here.
func Join(ctx context.Context, client *http.Client, endpoint string, in JoinRequest) (State, error) {
	host, _, err := splitEndpoint(endpoint)
	if err != nil {
		return State{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: JoinTimeout}
	}
	body, _ := json.Marshal(in)
	u := "https://" + host + "/join"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return State{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return State{}, fmt.Errorf("the server (%s) could not be reached to join: %w", host, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxJoinAnswer))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusGone:
		return State{}, errors.New(JoinGoneWords)
	case http.StatusForbidden:
		return State{}, errors.New(JoinInvalidWords)
	default:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return State{}, fmt.Errorf("the server refused the join (%d): %s", resp.StatusCode, e.Error)
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return State{}, errors.New("the server's answer to the join is not valid")
	}
	s.Endpoint = strings.ToLower(strings.TrimSpace(s.Endpoint))
	s.Names = strings.ToLower(strings.TrimSpace(s.Names))
	if err := s.check(); err != nil {
		return State{}, err
	}
	return s, nil
}

// LANAddress is this machine's office address: lanEnv
// (HATCHYARD_LAN_ADDR) when set, else the address of the interface toward
// the default route, found without sending anything. "" when neither.
func LANAddress(lanEnv string) string {
	if a, err := netip.ParseAddr(strings.TrimSpace(lanEnv)); err == nil {
		return a.Unmap().String()
	}
	// A UDP "connection" only picks a route; no packet is sent.
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer c.Close()
	if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
		if a, ok := netip.AddrFromSlice(ua.IP); ok {
			return a.Unmap().String()
		}
	}
	return ""
}
