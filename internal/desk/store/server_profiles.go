package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ServerProfile is one saved server definition with its startup preference.
// SpecJSON is the complete launch document owned by the caller; identity
// columns exist so SQLite enforces the unique API model name and listings
// never parse payloads. The row is independent of any run.
type ServerProfile struct {
	ID        string
	APIName   string
	Model     string
	SpecJSON  string
	Autostart bool
	Created   time.Time
	Updated   time.Time
}

// ErrProfileNameConflict reports that another saved profile already carries
// the profile's API model name. Callers translate it into a message that
// names the conflicting identity without echoing launch contents.
var ErrProfileNameConflict = errors.New("a saved server profile already uses that API model name")

// isNameConstraint recognises the api_name UNIQUE violation from the pure-Go
// driver so callers get a typed signal instead of a driver error string.
func isNameConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: server_profiles.api_name")
}

// SaveServerProfile upserts one profile by id. Writing a name another
// profile already claims returns ErrProfileNameConflict and changes nothing.
func SaveServerProfile(db *sql.DB, p ServerProfile) error {
	_, err := db.Exec(`INSERT INTO server_profiles
		(id, api_name, model, spec_json, autostart, created, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			api_name = excluded.api_name, model = excluded.model,
			spec_json = excluded.spec_json, autostart = excluded.autostart,
			updated = excluded.updated`,
		p.ID, p.APIName, p.Model, p.SpecJSON, boolInt(p.Autostart),
		encodeTime(p.Created), encodeTime(p.Updated))
	if isNameConstraint(err) {
		return ErrProfileNameConflict
	}
	return err
}

// ServerProfiles returns every saved profile in stable creation order
// (creation time, then id, so equal timestamps stay deterministic).
func ServerProfiles(db *sql.DB) ([]ServerProfile, error) {
	rows, err := db.Query(`SELECT id, api_name, model, spec_json, autostart, created, updated
		FROM server_profiles ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ServerProfile
	for rows.Next() {
		var (
			p       ServerProfile
			aut     int
			created string
			updated string
		)
		if err = rows.Scan(&p.ID, &p.APIName, &p.Model, &p.SpecJSON, &aut, &created, &updated); err != nil {
			return nil, err
		}
		p.Autostart = aut == 1
		if p.Created, err = decodeTime(created); err != nil {
			return nil, err
		}
		if p.Updated, err = decodeTime(updated); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ServerProfileByID reads one profile; ok is false when the id is unknown.
func ServerProfileByID(db *sql.DB, id string) (ServerProfile, bool, error) {
	row := db.QueryRow(`SELECT id, api_name, model, spec_json, autostart, created, updated
		FROM server_profiles WHERE id = ?`, id)
	var (
		p       ServerProfile
		aut     int
		created string
		updated string
	)
	err := row.Scan(&p.ID, &p.APIName, &p.Model, &p.SpecJSON, &aut, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return ServerProfile{}, false, nil
	}
	if err != nil {
		return ServerProfile{}, false, err
	}
	p.Autostart = aut == 1
	if p.Created, err = decodeTime(created); err != nil {
		return ServerProfile{}, false, fmt.Errorf("profile %s created: %w", id, err)
	}
	if p.Updated, err = decodeTime(updated); err != nil {
		return ServerProfile{}, false, fmt.Errorf("profile %s updated: %w", id, err)
	}
	return p, true, nil
}

// SetServerProfileAutostart flips only the startup preference of one
// profile; no process is touched and the saved launch stays intact.
// ok is false when the id is unknown.
func SetServerProfileAutostart(db *sql.DB, id string, enabled bool, when time.Time) (bool, error) {
	res, err := db.Exec(`UPDATE server_profiles SET autostart = ?, updated = ? WHERE id = ?`,
		boolInt(enabled), encodeTime(when), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
