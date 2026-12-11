package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func profileRow(id, name, model string, autostart bool, created time.Time) ServerProfile {
	return ServerProfile{
		ID: id, APIName: name, Model: model,
		SpecJSON:  `{"name":"` + name + `","model":"` + model + `","context":8192,"gpu_layers":99,"port":8080,"args":[],"env":{}}`,
		Autostart: autostart, Created: created, Updated: created,
	}
}

func TestServerProfilesRoundTripAndUpsert(t *testing.T) {
	_, db := openTestStore(t)
	created := time.Now().UTC().Truncate(time.Millisecond)
	if err := SaveServerProfile(db, profileRow("p1", "alpha", "a.gguf", true, created)); err != nil {
		t.Fatal(err)
	}
	// Upsert by id replaces the launch document and preference, keeps created.
	updated := profileRow("p1", "alpha", "a.gguf", false, created.Add(time.Hour))
	updated.SpecJSON = strings.Replace(updated.SpecJSON, `"port":8080`, `"port":8123`, 1)
	if err := SaveServerProfile(db, updated); err != nil {
		t.Fatal(err)
	}
	got, err := ServerProfiles(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Autostart || !got[0].Created.Equal(created) || !got[0].Updated.Equal(created.Add(time.Hour)) {
		t.Fatalf("profiles = %+v", got)
	}
	if !strings.Contains(got[0].SpecJSON, `"port":8123`) {
		t.Fatalf("spec not replaced: %s", got[0].SpecJSON)
	}
	one, ok, err := ServerProfileByID(db, "p1")
	if err != nil || !ok || one.ID != "p1" || one.APIName != "alpha" {
		t.Fatalf("by id = %+v %v %v", one, ok, err)
	}
	if _, ok, err := ServerProfileByID(db, "missing"); err != nil || ok {
		t.Fatalf("missing id reported as existing: %v %v", ok, err)
	}
}

func TestServerProfilesStableCreationOrder(t *testing.T) {
	_, db := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	// Equal timestamps must still order deterministically (by id).
	if err := SaveServerProfile(db, profileRow("bbb", "b", "b.gguf", true, now)); err != nil {
		t.Fatal(err)
	}
	if err := SaveServerProfile(db, profileRow("aaa", "a", "a.gguf", true, now)); err != nil {
		t.Fatal(err)
	}
	if err := SaveServerProfile(db, profileRow("zzz", "z", "z.gguf", true, now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	got, err := ServerProfiles(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "aaa" || got[1].ID != "bbb" || got[2].ID != "zzz" {
		t.Fatalf("order = %+v", got)
	}
}

func TestServerProfileNameUniqueness(t *testing.T) {
	_, db := openTestStore(t)
	now := time.Now().UTC()
	if err := SaveServerProfile(db, profileRow("p1", "alpha", "a.gguf", true, now)); err != nil {
		t.Fatal(err)
	}
	err := SaveServerProfile(db, profileRow("p2", "alpha", "b.gguf", true, now))
	if !errors.Is(err, ErrProfileNameConflict) {
		t.Fatalf("duplicate name = %v, want ErrProfileNameConflict", err)
	}
	// The rejected write changed nothing.
	got, err := ServerProfiles(db)
	if err != nil || len(got) != 1 || got[0].ID != "p1" {
		t.Fatalf("state after conflict = %+v %v", got, err)
	}
	// Renaming a profile onto its own name is an ordinary update.
	keep := profileRow("p1", "alpha", "a2.gguf", false, now)
	if err := SaveServerProfile(db, keep); err != nil {
		t.Fatalf("self-rename: %v", err)
	}
	// Renaming onto another profile's name conflicts too.
	rename := profileRow("p1", "gamma", "a2.gguf", false, now)
	other := profileRow("p2", "gamma", "b.gguf", false, now)
	if err := SaveServerProfile(db, other); err != nil {
		t.Fatal(err)
	}
	if err := SaveServerProfile(db, rename); !errors.Is(err, ErrProfileNameConflict) {
		t.Fatalf("rename collision = %v, want ErrProfileNameConflict", err)
	}
}

func TestSetServerProfileAutostart(t *testing.T) {
	_, db := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := SaveServerProfile(db, profileRow("p1", "alpha", "a.gguf", true, now)); err != nil {
		t.Fatal(err)
	}
	ok, err := SetServerProfileAutostart(db, "p1", false, now.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("off = %v %v", ok, err)
	}
	one, _, err := ServerProfileByID(db, "p1")
	if err != nil || one.Autostart || !one.Updated.Equal(now.Add(time.Minute)) {
		t.Fatalf("after off = %+v %v", one, err)
	}
	if one.SpecJSON == "" {
		t.Fatal("clearing the preference must keep the saved launch document")
	}
	if ok, err = SetServerProfileAutostart(db, "p1", true, now); err != nil || !ok {
		t.Fatalf("back on = %v %v", ok, err)
	}
	if p, _, err := ServerProfileByID(db, "p1"); err != nil || !p.Autostart {
		t.Fatalf("autostart not restored: %+v %v", p, err)
	}
	if ok, err := SetServerProfileAutostart(db, "missing", true, now); err != nil || ok {
		t.Fatalf("missing id = %v %v, want not applied", ok, err)
	}
}

func TestMigrateV2AddsServerProfilesToV1Database(t *testing.T) {
	// A database created at schema v1 upgrades in place and keeps its data.
	path, db := openTestStore(t)
	// Roll the fresh database back to exactly schema v1: drop the v2 table
	// and reset the recorded version, as a pre-upgrade install would have it.
	if _, err := db.Exec(`DROP TABLE server_profiles`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := SaveProfile(db, Profile{Name: "legacy", Model: "m.gguf", Port: 8090, Context: 1, GPULayers: 0}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()
	if err := Migrate(db2); err != nil {
		t.Fatalf("upgrade migration: %v", err)
	}
	if err := SaveServerProfile(db2, profileRow("p1", "alpha", "a.gguf", true, time.Now().UTC())); err != nil {
		t.Fatalf("write after upgrade: %v", err)
	}
	if profiles, err := Profiles(db2); err != nil || len(profiles) != 1 || profiles[0].Name != "legacy" {
		t.Fatalf("legacy data lost: %+v %v", profiles, err)
	}
}
