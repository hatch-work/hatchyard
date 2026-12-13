package model

// Environment on the box: how a component's variables live in the
// cluster, and what the gateway and the agent send each other about them
// (agent-key routes only). env.go holds the rules both the console and
// the gateway check; this file holds the names and shapes the gateway,
// the agent and the engine share.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"time"
)

const (
	// EnvSecretSuffix ends the name of a component's own Secret,
	// <component>-vars: the customer's variables, apart from the
	// template's <component>-env.
	EnvSecretSuffix = "-vars"
	// EnvOwnerLabel, with the value EnvOwnerValue, marks that Secret: a
	// template run never writes it and PruneApp never deletes it.
	EnvOwnerLabel = "hatchyard.dev/owner"
	EnvOwnerValue = "env"
	// EnvVersionAnnotation and EnvMACAnnotation say which saved version
	// the Secret holds, and its EnvMAC.
	EnvVersionAnnotation = "hatchyard.dev/env-version"
	EnvMACAnnotation     = "hatchyard.dev/env-mac"
	// EnvMACInfo is the HKDF info that derives the EnvMAC key from the
	// gateway's master key.
	EnvMACInfo = "app-env-mac"
	// EnvAgentWait is the longest the agent's wait for environment work
	// (GET /api/env/work) holds.
	EnvAgentWait = 50 * time.Second
	// EnvWireGrace is how long after its deploy file was given the line
	// that loads it a component is not yet called "not read": the commit
	// takes a build and a deploy to reach the cluster.
	EnvWireGrace = 15 * time.Minute
	// EnvFirstWriteWait is how long the save that adds a component's first
	// variable waits for the agent to write its Secret before the deploy
	// file is given the line that loads it: a pod must never wait for it.
	EnvFirstWriteWait = 20 * time.Second
	// EnvProblemAfter is how many failed writes in a row make a
	// component's environment a problem (Needs your input).
	EnvProblemAfter = 2
	// EnvMaxPatchBody is the most a request that saves a component's
	// variables (PATCH /api/apps/{id}/env) may hold: a whole set of
	// EnvMaxSetBytes, every byte written as JSON's longest escape (\u00XX,
	// six bytes), and room for the names, flags and note around it.
	EnvMaxPatchBody = 6*EnvMaxSetBytes + 256<<10
)

// EnvSecretName is the name of component's own Secret.
func EnvSecretName(component string) string { return component + EnvSecretSuffix }

// EnvMAC is the HMAC-SHA-256, under key, of the variables as their Secret
// holds them (name to value), in hex: the same for the same set whatever
// order it comes in. A plain hash would let anyone who sees it guess a
// short value; the key is derived from the master key (EnvMACInfo).
func EnvMAC(key []byte, vars map[string]string) string {
	names := make([]string, 0, len(vars))
	for n := range vars {
		names = append(names, n)
	}
	slices.Sort(names)
	m := hmac.New(sha256.New, key)
	var n [binary.MaxVarintLen64]byte
	for _, name := range names {
		for _, part := range []string{name, vars[name]} {
			m.Write(n[:binary.PutUvarint(n[:], uint64(len(part)))])
			m.Write([]byte(part))
		}
	}
	return hex.EncodeToString(m.Sum(nil))
}

// EnvWorkItem is one component with variables, as the agent checks it:
// the version saved last, the version written to its Secret and that
// version's EnvMAC.
type EnvWorkItem struct {
	App            string `json:"app"`
	Namespace      string `json:"namespace"`
	Component      string `json:"component"`
	SavedVersion   int    `json:"saved_version"`
	WrittenVersion int    `json:"written_version"`
	WrittenMAC     string `json:"written_mac,omitempty"`
}

// EnvWork is what GET /api/env/work answers the agent: the key to check
// each Secret's EnvMAC with (hex), and every component with variables.
// Pending says a save waits to be written.
type EnvWork struct {
	MACKey  string        `json:"mac_key"`
	Items   []EnvWorkItem `json:"items"`
	Pending bool          `json:"pending"`
}

// EnvValues is one saved version as the agent writes it: every variable
// that has a value, and their EnvMAC.
type EnvValues struct {
	Version int               `json:"version"`
	Vars    map[string]string `json:"vars"`
	MAC     string            `json:"mac"`
}

// EnvReport is what the agent saw and did for one component: the version
// in its Secret (with its EnvMAC) after a write or a check, whether the
// deploy file's pod template reads the Secret, and why a write failed.
type EnvReport struct {
	Component      string `json:"component"`
	WrittenVersion int    `json:"written_version"`
	MAC            string `json:"mac,omitempty"`
	ReadOK         bool   `json:"read_ok"`
	// Rewrote says the agent found the Secret missing or changed and
	// wrote it again.
	Rewrote bool   `json:"rewrote,omitempty"`
	Problem string `json:"problem,omitempty"`
}
