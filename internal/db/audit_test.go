package db

import (
	"testing"
	"time"
)

func openAuditTestDB(t *testing.T) *DB {
	t.Helper()
	database, err := Open(t.TempDir() + "/audit.db")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func TestAuditTableCreatedAndAppendOnly(t *testing.T) {
	database := openAuditTestDB(t)
	entries, total, err := database.ListAudit(AuditFilter{})
	if err != nil {
		t.Fatalf("list audit on fresh db: %v", err)
	}
	if total != 0 || len(entries) != 0 {
		t.Fatalf("expected empty audit log, got total=%d len=%d", total, len(entries))
	}

	base := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		_, err := database.RecordAudit(&AuditEntry{
			CreatedAt:     FormatAuditTime(base.Add(time.Duration(i) * time.Hour)),
			ActorType:     "admin",
			ActorID:       "1",
			ActorUsername: "admin",
			ActorRole:     "admin",
			AuthMethod:    "session",
			IP:            "203.0.113.1",
			UserAgent:     "test-agent",
			Action:        "settings.update",
			EntityType:    "settings",
			EntityID:      "global",
			Summary:       "admin updated settings",
			Metadata:      `{"changed_fields":["otel_enabled"]}`,
			Outcome:       "success",
			HTTPStatus:    200,
		})
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}

	entries, total, err = database.ListAudit(AuditFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 3 || len(entries) != 3 {
		t.Fatalf("expected 3 rows, got total=%d len=%d", total, len(entries))
	}
	// Newest first.
	if entries[0].CreatedAt != FormatAuditTime(base.Add(2*time.Hour)) {
		t.Fatalf("expected newest first, got %q", entries[0].CreatedAt)
	}
	if entries[2].CreatedAt != FormatAuditTime(base) {
		t.Fatalf("expected oldest last, got %q", entries[2].CreatedAt)
	}
	// IDs are assigned and rows are immutable from the API surface.
	if entries[0].ID == 0 || entries[0].ID == entries[1].ID {
		t.Fatalf("expected distinct ids, got %d and %d", entries[0].ID, entries[1].ID)
	}
}

func TestAuditRecordNormalizesInvalidFields(t *testing.T) {
	database := openAuditTestDB(t)
	id, err := database.RecordAudit(&AuditEntry{Action: "test.event", Metadata: "not-json"})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if id == 0 {
		t.Fatal("expected id")
	}
	entries, _, err := database.ListAudit(AuditFilter{Action: "test.event"})
	if err != nil || len(entries) != 1 {
		t.Fatalf("list: %v len=%d", err, len(entries))
	}
	e := entries[0]
	if e.Metadata != "{}" {
		t.Errorf("invalid metadata should normalize to {}, got %q", e.Metadata)
	}
	if e.ActorType != "anonymous" || e.AuthMethod != "none" || e.Outcome != "success" {
		t.Errorf("unexpected defaults: %+v", e)
	}
	if e.CreatedAt == "" {
		t.Error("created_at should default to now")
	}
}

func TestAuditListFiltersAndPagination(t *testing.T) {
	database := openAuditTestDB(t)
	base := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	seed := []AuditEntry{
		{CreatedAt: FormatAuditTime(base), ActorType: "admin", ActorID: "1", ActorUsername: "alice", Action: "auth.login.success", EntityType: "user", EntityID: "1", IP: "10.0.0.1", Outcome: "success", HTTPStatus: 200, Metadata: "{}"},
		{CreatedAt: FormatAuditTime(base.Add(24 * time.Hour)), ActorType: "user", ActorID: "2", ActorUsername: "bob", Action: "order.create", EntityType: "order", EntityID: "42", IP: "10.0.0.2", Outcome: "failure", HTTPStatus: 500, Metadata: "{}"},
		{CreatedAt: FormatAuditTime(base.Add(48 * time.Hour)), ActorType: "system", ActorID: "0", ActorUsername: "system", Action: "sync.docker.start", EntityType: "sync", EntityID: "docker", IP: "10.0.0.3", Outcome: "success", HTTPStatus: 202, Metadata: "{}"},
	}
	for i := range seed {
		if _, err := database.RecordAudit(&seed[i]); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	cases := []struct {
		name string
		f    AuditFilter
		want int
	}{
		{"actor username substring", AuditFilter{Actor: "ali"}, 1},
		{"actor type", AuditFilter{Actor: "system"}, 1},
		{"actor id", AuditFilter{Actor: "2"}, 1},
		{"action exact", AuditFilter{Action: "order.create"}, 1},
		{"action prefix", AuditFilter{Action: "auth.login.*"}, 1},
		{"entity type+id", AuditFilter{EntityType: "order", EntityID: "42"}, 1},
		{"entity type only", AuditFilter{EntityType: "user"}, 1},
		{"ip", AuditFilter{IP: "10.0.0.3"}, 1},
		{"outcome", AuditFilter{Outcome: "failure"}, 1},
		{"from inclusive", AuditFilter{From: timePtr(base.Add(24 * time.Hour))}, 2},
		{"to inclusive", AuditFilter{To: timePtr(base.Add(24 * time.Hour))}, 2},
		{"range", AuditFilter{From: timePtr(base.Add(24 * time.Hour)), To: timePtr(base.Add(24 * time.Hour))}, 1},
		{"no match", AuditFilter{Actor: "nobody"}, 0},
	}
	for _, tc := range cases {
		entries, total, err := database.ListAudit(tc.f)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if total != tc.want || len(entries) != tc.want {
			t.Errorf("%s: want %d, got total=%d len=%d", tc.name, tc.want, total, len(entries))
		}
	}

	// Pagination keeps total across pages and preserves newest-first order.
	page1, total, err := database.ListAudit(AuditFilter{Limit: 1, Offset: 0})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if total != 3 || len(page1) != 1 || page1[0].Action != "sync.docker.start" {
		t.Fatalf("unexpected page1: total=%d entries=%+v", total, page1)
	}
	page2, _, err := database.ListAudit(AuditFilter{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(page2) != 1 || page2[0].Action != "order.create" {
		t.Fatalf("unexpected page2: %+v", page2)
	}
}

func timePtr(t time.Time) *time.Time { return &t }
