package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Defaults modes for how host launch_defaults layer under a saved
// document. ModeInherit is the web convention (host args append below the
// saved ones on every launch); ModeAbsolute marks migrated legacy-YAML
// profiles whose documents already carry their complete specification.
const (
	ModeInherit  = "inherit"
	ModeAbsolute = "absolute"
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
	Mode      string // ModeInherit or ModeAbsolute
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
// It accepts *sql.DB or a *sql.Tx so the import transaction can reuse it.
// sqlExecutor covers both shapes.
type sqlExecutor interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func SaveServerProfile(e sqlExecutor, p ServerProfile) error {
	_, err := e.Exec(`INSERT INTO server_profiles
		(id, api_name, model, spec_json, autostart, defaults_mode, created, updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			api_name = excluded.api_name, model = excluded.model,
			spec_json = excluded.spec_json, autostart = excluded.autostart,
			defaults_mode = excluded.defaults_mode,
			updated = excluded.updated`,
		p.ID, p.APIName, p.Model, p.SpecJSON, boolInt(p.Autostart), modeOrInherit(p.Mode),
		encodeTime(p.Created), encodeTime(p.Updated))
	if isNameConstraint(err) {
		return ErrProfileNameConflict
	}
	return err
}

func modeOrInherit(mode string) string {
	if mode == "" {
		return ModeInherit
	}
	return mode
}

// ServerProfiles returns every saved profile in stable creation order
// (creation time, then id, so equal timestamps stay deterministic).
func ServerProfiles(db *sql.DB) ([]ServerProfile, error) {
	rows, err := db.Query(`SELECT id, api_name, model, spec_json, autostart, defaults_mode, created, updated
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
		if err = rows.Scan(&p.ID, &p.APIName, &p.Model, &p.SpecJSON, &aut, &p.Mode, &created, &updated); err != nil {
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
	row := db.QueryRow(`SELECT id, api_name, model, spec_json, autostart, defaults_mode, created, updated
		FROM server_profiles WHERE id = ?`, id)
	var (
		p       ServerProfile
		aut     int
		created string
		updated string
	)
	err := row.Scan(&p.ID, &p.APIName, &p.Model, &p.SpecJSON, &aut, &p.Mode, &created, &updated)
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

// DeleteServerProfile removes one saved profile. A server launched from it
// keeps running untouched: process control belongs to the run API, not the
// profile store. ok is false when the id is unknown.
func DeleteServerProfile(db *sql.DB, id string) (bool, error) {
	res, err := db.Exec(`DELETE FROM server_profiles WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	// The statement already succeeded on this connection; the affected-row
	// count of a DELETE is always reported by the driver.
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ProfilesImportMarkerKey is the meta key recording which API model names
// the one-time legacy YAML profile import has already handled. Reruns skip
// those names no matter what the table holds now, so an import can never
// restore a profile deleted since or overwrite an edit made in the panel.
const ProfilesImportMarkerKey = "server_profiles.yaml_import"

// ImportSummary reports what one import call did, by API model name.
type ImportSummary struct {
	Imported               []string
	SkippedAlreadyImported []string
	SkippedConflicts       []string
}

// ServerProfileImportMarker returns the API model names the one-time YAML
// import has already handled (nil when nothing was imported yet).
func ServerProfileImportMarker(db *sql.DB) ([]string, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = ?`, ProfilesImportMarkerKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err = json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("import marker is corrupt: %w", err)
	}
	return names, nil
}

// ImportServerProfiles inserts legacy definitions in one transaction and
// updates the durable import marker in the same transaction: either every
// accepted row and the marker persist, or nothing does. Names the marker
// already carries are skipped even if the profile was deleted afterwards
// (deletes are final); names a saved profile currently claims are skipped
// without being touched (edits and existing profiles win).
func ImportServerProfiles(db *sql.DB, rows []ServerProfile) (ImportSummary, error) {
	var summary ImportSummary
	tx, err := db.Begin()
	if err != nil {
		return summary, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	imported, err := readImportMarker(tx)
	if err != nil {
		return summary, err
	}
	claimed, err := claimedNames(tx)
	if err != nil {
		return summary, err
	}
	done := map[string]bool{}
	for _, row := range rows {
		if done[row.APIName] {
			return summary, fmt.Errorf("import batch lists the name %s twice", row.APIName)
		}
		done[row.APIName] = true
		switch {
		case imported[row.APIName]:
			summary.SkippedAlreadyImported = append(summary.SkippedAlreadyImported, row.APIName)
		case claimed[row.APIName]:
			summary.SkippedConflicts = append(summary.SkippedConflicts, row.APIName)
		default:
			if err = SaveServerProfile(tx, row); err != nil {
				return summary, err
			}
			imported[row.APIName] = true
			summary.Imported = append(summary.Imported, row.APIName)
		}
	}
	if err = writeImportMarker(tx, imported); err != nil {
		return summary, err
	}
	if err = tx.Commit(); err != nil {
		return summary, err
	}
	committed = true
	return summary, nil
}

func readImportMarker(tx *sql.Tx) (map[string]bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, ProfilesImportMarkerKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err = json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("import marker is corrupt: %w", err)
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m, nil
}

func writeImportMarker(tx *sql.Tx, imported map[string]bool) error {
	names := make([]string, 0, len(imported))
	for n := range imported {
		names = append(names, n)
	}
	sort.Strings(names)
	// Encoding a []string cannot fail, so the marshal error is
	// structurally ignored.
	encoded, _ := json.Marshal(names)
	_, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, ProfilesImportMarkerKey, string(encoded))
	return err
}

func claimedNames(tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.Query(`SELECT api_name FROM server_profiles`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	names := map[string]bool{}
	for rows.Next() {
		var n string
		if err = rows.Scan(&n); err != nil {
			return nil, err
		}
		names[n] = true
	}
	return names, rows.Err()
}
