package store_test

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return store.New(db)
}

func TestSeedHousehold(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	h := config.Household{Members: []config.Member{
		{Name: "Arnar", Role: "adult", ChatID: "+3541"},
		{Name: "Leo", Role: "child", Birthdate: "2022-03-01", Allergies: []string{"peanuts", "sesame"}},
	}}
	if err := s.SeedHousehold(ctx, h); err != nil {
		t.Fatal(err)
	}
	// Re-seeding updates members from config.
	h.Members[1].Allergies = []string{"peanut"}
	if err := s.SeedHousehold(ctx, h); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Persons(ctx)
	if err != nil || len(ps) != 2 {
		t.Fatalf("persons = %v, %v", ps, err)
	}
	leo := ps[1]
	if leo.Role != domain.RoleChild || leo.Birthdate == nil || len(leo.Allergies) != 1 || leo.Allergies[0] != domain.AllergenPeanut {
		t.Fatalf("leo = %+v", leo)
	}
	p, ok, err := s.PersonByChatID(ctx, "+3541")
	if err != nil || !ok || p.Name != "Arnar" {
		t.Fatalf("by chat id: %+v %v %v", p, ok, err)
	}
	if _, ok, _ := s.PersonByChatID(ctx, "+999"); ok {
		t.Fatal("unknown chat id matched")
	}
}

func TestRecordMessageDedups(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	m := store.MessageRecord{Transport: "signal", ConversationID: "g1", AuthorID: "u1", SentTS: 42, Kind: "text", Body: "hi"}
	if _, ok, err := s.RecordMessage(ctx, m); !ok || err != nil {
		t.Fatalf("first insert: %v %v", ok, err)
	}
	if _, ok, err := s.RecordMessage(ctx, m); ok || err != nil {
		t.Fatalf("duplicate: %v %v", ok, err)
	}
}

func TestSettingsSeedOnce(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.SeedSetting(ctx, "meals.diet", "vegetarian", "config"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting(ctx, "meals.diet", "vegan", "person:1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedSetting(ctx, "meals.diet", "meat", "config"); err != nil {
		t.Fatal(err)
	}
	var v string
	if ok, err := s.Setting(ctx, "meals.diet", &v); !ok || err != nil || v != "vegan" {
		t.Fatalf("setting = %q %v %v (a chat change must survive re-seeding)", v, ok, err)
	}
	if ok, _ := s.Setting(ctx, "nope", &v); ok {
		t.Fatal("unset key reported as set")
	}
}

func TestRecentMessagesOldestFirst(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for i, body := range []string{"one", "two", "three"} {
		if _, _, err := s.RecordMessage(ctx, store.MessageRecord{Transport: "console", ConversationID: "group:g", AuthorID: "a",
			AuthorName: "A", SentTS: int64(i + 1), Kind: "text", Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.RecordMessage(ctx, store.MessageRecord{Transport: "console", ConversationID: "group:other", AuthorID: "a", SentTS: 9, Kind: "text", Body: "elsewhere"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.RecentMessages(ctx, "console", "group:g", math.MaxInt64, 2)
	if err != nil || len(got) != 2 || got[0].Body != "two" || got[1].Body != "three" || got[1].AuthorName != "A" {
		t.Fatalf("recent = %+v %v", got, err)
	}
	upTo, _ := s.RecentMessages(ctx, "console", "group:g", got[0].ID, 10)
	if len(upTo) != 2 || upTo[1].Body != "two" {
		t.Fatalf("bounded by id = %+v", upTo)
	}
	m, ok, err := s.MessageByRef(ctx, "console", "group:g", "a", 1)
	if err != nil || !ok || m.Body != "one" {
		t.Fatalf("by ref = %+v %v %v", m, ok, err)
	}
}
