// Package sightings records which agent client reached memorAI
// (connected, the first message that identifies the client to the
// MCP server) and which session received a repo's rules (receiving,
// a session start).
// Sightings are an observation log, not memory: a row is overwritten
// in place on the next sighting, they are unaudited writes
// (db.WriteSighting, alongside the tool call counts, db.WriteToolCall),
// and they never enter recall, brief or rules.
package sightings

import (
	"context"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/secrets"
)

// The sighting kinds.
const (
	Connected = "connected"
	Receiving = "receiving"
)

// Sighting is one row of the observation log.
type Sighting struct {
	Client string
	Kind   string
	Repo   string
	At     time.Time
}

// stampFormat is RFC 3339 in UTC with a fixed nine-digit fraction:
// the store keeps the latest sighting by comparing stamps as text,
// and RFC3339Nano trims trailing zeros ("…:01Z" would sort after
// "…:01.5Z"). time.RFC3339Nano still parses it.
const stampFormat = "2006-01-02T15:04:05.000000000Z07:00"

// Record stores (client, kind, repo) at now, overwriting an earlier
// row for the same triple (never a later one). A client that fails Valid is not stored
// and Record returns nil: a sighting must never fail the session
// that triggered it, and a name that looks like a secret, or cannot
// be trusted, is simply not observed.
func Record(d *db.DB, client, kind, repo string, now time.Time) error {
	if !Valid(client) {
		return nil
	}
	return d.WriteSighting(context.Background(), client, kind, repo, now.UTC().Format(stampFormat))
}

// Valid reports whether client may be stored: 1..64 bytes, printable
// ASCII without spaces at the ends, and no secret pattern.
func Valid(client string) bool {
	if len(client) < 1 || len(client) > 64 {
		return false
	}
	if client[0] == ' ' || client[len(client)-1] == ' ' {
		return false
	}
	for i := 0; i < len(client); i++ {
		if client[i] < 0x20 || client[i] > 0x7e {
			return false
		}
	}
	return !secrets.Contains(client)
}

// List returns every sighting ordered by client, kind, repo.
func List(d *db.DB) ([]Sighting, error) {
	rows, err := d.SQL().Query(
		`SELECT client, kind, repo, at FROM sightings ORDER BY client, kind, repo`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sighting
	for rows.Next() {
		var s Sighting
		var at string
		if err := rows.Scan(&s.Client, &s.Kind, &s.Repo, &at); err != nil {
			return nil, err
		}
		if s.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
