// Package snapshot holds the host-state model, its on-disk store and the diff between two states.
package snapshot

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// FormatVersion is bumped when the snapshot JSON changes incompatibly.
const FormatVersion = 1

// Item is one thing a collector found (a unit, a container, a file), as flat string fields.
type Item map[string]string

// Snapshot is the recorded state of a host at one moment.
type Snapshot struct {
	Version   int                        `json:"version"`
	ID        string                     `json:"id"`
	Label     string                     `json:"label,omitempty"`
	Host      string                     `json:"host"`
	Created   time.Time                  `json:"created"`
	FileRoots []string                   `json:"file_roots"`
	Sections  map[string]map[string]Item `json:"sections"`
	Warnings  []string                   `json:"warnings,omitempty"`
	// Checksum is the SHA-256 of the snapshot's JSON with this field empty. Snapshots saved before
	// it existed have none and are not checked.
	Checksum string `json:"checksum,omitempty"`
}

// SecretPrefix marks fields whose values must never be printed (container environment variables).
const SecretPrefix = "env."

// IsSecret reports whether a field's value must be hidden in every output.
func IsSecret(field string) bool { return strings.HasPrefix(field, SecretPrefix) }

var (
	labelRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)
	idRE    = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}\.[0-9]{3}Z(-[A-Za-z0-9._-]{1,40})?$`)
)

const idTime = "20060102T150405.000Z"

// NewID builds a sortable snapshot ID from a time and an optional label.
func NewID(t time.Time, label string) (string, error) {
	id := t.UTC().Format(idTime)
	if label == "" {
		return id, nil
	}
	if !labelRE.MatchString(label) {
		return "", fmt.Errorf("label %q: use 1-40 letters, digits, '.', '_' or '-'", label)
	}
	return id + "-" + label, nil
}

// AutoPrefix starts the label of snapshots hostundo takes by itself (before a restore). Users
// cannot pick such a label, and "the newest snapshot" never means one of these.
const AutoPrefix = "auto-"

// IsAuto reports whether id names a snapshot hostundo took by itself.
func IsAuto(id string) bool {
	_, label, ok := strings.Cut(id, "Z-")
	return ok && strings.HasPrefix(label, AutoPrefix)
}

// ValidID reports whether id is a well-formed snapshot ID. IDs become file names, so this is what
// keeps "../" and friends out of the store.
func ValidID(id string) bool { return idRE.MatchString(id) }
