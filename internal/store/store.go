// Package store is core persistence: persons, household settings, the
// message log, agent runs and key/value state. Modules keep their own
// tables and stores (internal/modules/*/), but may use this one for the
// shared parts.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/store/queries"
)

// Store wraps the database.
type Store struct {
	db  *sql.DB
	q   *queries.Queries
	now func() time.Time
}

// New wraps an open, migrated database.
func New(db *sql.DB) *Store {
	return &Store{db: db, q: queries.New(db), now: time.Now}
}

// DB is the underlying database (modules open their own query sets on it).
func (s *Store) DB() *sql.DB { return s.db }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// TS formats the current time the way every table stores it.
func (s *Store) TS() string { return s.now().UTC().Format(time.RFC3339) }

func (s *Store) tx(ctx context.Context, fn func(q *queries.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(s.q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---- sync_state -----------------------------------------------------------

// SyncState returns the value for key, or "" if unset.
func (s *Store) SyncState(ctx context.Context, key string) (string, error) {
	v, err := s.q.GetSyncState(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSyncState stores value under key.
func (s *Store) SetSyncState(ctx context.Context, key, value string) error {
	return s.q.SetSyncState(ctx, queries.SetSyncStateParams{Key: key, Value: value, UpdatedAt: s.TS()})
}

// ---- household settings ----------------------------------------------------

// Setting decodes the JSON setting under key into out; false if unset.
func (s *Store) Setting(ctx context.Context, key string, out any) (bool, error) {
	row, err := s.q.GetSetting(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(row.ValueJson), out)
}

// SetSetting stores v as JSON under key.
func (s *Store) SetSetting(ctx context.Context, key string, v any, by string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.q.SetSetting(ctx, queries.SetSettingParams{Key: key, ValueJson: string(b), UpdatedBy: by, UpdatedAt: s.TS()})
}

// SeedSetting stores v under key only if the key is unset, so values
// changed later (from chat) survive restarts.
func (s *Store) SeedSetting(ctx context.Context, key string, v any, by string) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.q.InsertSettingIfMissing(ctx, queries.InsertSettingIfMissingParams{Key: key, ValueJson: string(b), UpdatedBy: by, UpdatedAt: s.TS()})
}

// ---- persons --------------------------------------------------------------

// SeedHousehold upserts configured members by name. Member fields set in
// config win over the database.
func (s *Store) SeedHousehold(ctx context.Context, h config.Household) error {
	return s.tx(ctx, func(q *queries.Queries) error {
		for _, m := range h.Members {
			allergies := make([]domain.Allergen, 0, len(m.Allergies))
			for _, a := range m.Allergies {
				al, _ := domain.ParseAllergen(a) // validated by config.Load
				if !slices.Contains(allergies, al) {
					allergies = append(allergies, al)
				}
			}
			aj, _ := json.Marshal(allergies)
			var dietOverride *string
			if m.Diet != "" {
				d := strings.ToLower(m.Diet)
				dietOverride = &d
			}
			existing, err := q.GetPersonByName(ctx, m.Name)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				_, err = q.InsertPerson(ctx, queries.InsertPersonParams{
					Name: m.Name, Role: m.Role, Birthdate: nonEmpty(m.Birthdate), ChatID: nonEmpty(m.ChatID),
					NorishUserID: nonEmpty(m.NorishID), NotesText: m.Notes, AllergiesJson: string(aj),
					DietOverride: dietOverride, Source: "config", CreatedAt: s.TS(), UpdatedAt: s.TS(),
				})
			case err == nil:
				err = q.UpdatePersonFromConfig(ctx, queries.UpdatePersonFromConfigParams{
					Role: m.Role, Birthdate: nonEmpty(m.Birthdate), ChatID: nonEmpty(m.ChatID),
					NorishUserID: nonEmpty(m.NorishID), NotesText: m.Notes, AllergiesJson: string(aj),
					DietOverride: dietOverride, UpdatedAt: s.TS(), ID: existing.ID,
				})
			}
			if err != nil {
				return fmt.Errorf("seed member %s: %w", m.Name, err)
			}
		}
		return nil
	})
}

// Persons lists all household members.
func (s *Store) Persons(ctx context.Context) ([]domain.Person, error) {
	rows, err := s.q.ListPersons(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Person, 0, len(rows))
	for _, r := range rows {
		out = append(out, toPerson(r))
	}
	return out, nil
}

// PersonByID returns the member with the id, or (zero, false).
func (s *Store) PersonByID(ctx context.Context, id int64) (domain.Person, bool, error) {
	persons, err := s.Persons(ctx)
	if err != nil {
		return domain.Person{}, false, err
	}
	for _, p := range persons {
		if p.ID == id {
			return p, true, nil
		}
	}
	return domain.Person{}, false, nil
}

// PersonSpokeIn reports whether the person has written in a conversation.
func (s *Store) PersonSpokeIn(ctx context.Context, transport, conversationID string, personID int64) (bool, error) {
	return s.q.PersonSpokeIn(ctx, queries.PersonSpokeInParams{Transport: transport, ConversationID: conversationID, PersonID: &personID})
}

// PersonByChatID returns the member with the transport identity, or
// (zero, false) if none matches.
func (s *Store) PersonByChatID(ctx context.Context, chatID string) (domain.Person, bool, error) {
	return one(s.q.GetPersonByChatID(ctx, &chatID))
}

// PersonByName returns the member with the name (case-insensitive).
func (s *Store) PersonByName(ctx context.Context, name string) (domain.Person, bool, error) {
	return one(s.q.GetPersonByName(ctx, name))
}

func one(r queries.Person, err error) (domain.Person, bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Person{}, false, nil
	}
	if err != nil {
		return domain.Person{}, false, err
	}
	return toPerson(r), true, nil
}

func toPerson(r queries.Person) domain.Person {
	p := domain.Person{
		ID: r.ID, Name: r.Name, Role: domain.Role(r.Role), Notes: r.NotesText,
		ChatID: deref(r.ChatID), NorishUserID: deref(r.NorishUserID),
	}
	if r.Birthdate != nil {
		if t, err := time.Parse(time.DateOnly, *r.Birthdate); err == nil {
			p.Birthdate = &t
		}
	}
	_ = json.Unmarshal([]byte(r.AllergiesJson), &p.Allergies)
	if r.DietOverride != nil {
		p.DietOverride, _ = domain.ParseDietLabel(*r.DietOverride)
	}
	return p
}

// ---- messages -------------------------------------------------------------

// MessageRecord is one row of the conversation log.
type MessageRecord struct {
	Transport            string
	ConversationID       string
	AuthorID             string
	AuthorName           string
	SentTS               int64
	Outgoing             bool
	PersonID             *int64
	Kind                 string // text | reaction | attachment
	Body                 string
	ReplyToAuthor        string
	ReplyToTS            int64
	ReactionEmoji        string
	ReactionTargetAuthor string
	ReactionTargetTS     int64
	ReactionRemoved      bool
	Attachments          any // JSON-encoded as-is
	MentionsBot          bool
	Profile              string
}

// RecordMessage appends to the conversation log and returns the row id.
// fresh is false when the message was already recorded (a redelivery).
func (s *Store) RecordMessage(ctx context.Context, m MessageRecord) (id int64, fresh bool, err error) {
	att := "[]"
	if m.Attachments != nil {
		b, err := json.Marshal(m.Attachments)
		if err != nil {
			return 0, false, err
		}
		att = string(b)
	}
	dir := "in"
	if m.Outgoing {
		dir = "out"
	}
	id, err = s.q.InsertMessage(ctx, queries.InsertMessageParams{
		Transport: m.Transport, ConversationID: m.ConversationID, AuthorID: m.AuthorID, SentTs: m.SentTS,
		Direction: dir, PersonID: m.PersonID, AuthorName: m.AuthorName, Kind: m.Kind, Body: m.Body,
		ReplyToAuthor: nonEmpty(m.ReplyToAuthor), ReplyToTs: nonZero(m.ReplyToTS),
		ReactionEmoji: nonEmpty(m.ReactionEmoji), ReactionTargetAuthor: nonEmpty(m.ReactionTargetAuthor),
		ReactionTargetTs: nonZero(m.ReactionTargetTS), ReactionRemoved: b2i(m.ReactionRemoved),
		AttachmentsJson: att, MentionsBot: b2i(m.MentionsBot), Profile: m.Profile, CreatedAt: s.TS(),
	})
	if errors.Is(err, sql.ErrNoRows) { // ON CONFLICT DO NOTHING returns no row
		return 0, false, nil
	}
	return id, err == nil, err
}

// SetAttachments replaces a logged message's attachments (to keep a
// voice message's transcript).
func (s *Store) SetAttachments(ctx context.Context, id int64, atts []chat.Attachment) error {
	b, err := json.Marshal(atts)
	if err != nil {
		return err
	}
	return s.q.SetMessageAttachments(ctx, queries.SetMessageAttachmentsParams{AttachmentsJson: string(b), ID: id})
}

// LoggedMessage is a message read back from the log.
type LoggedMessage struct {
	ID          int64
	AuthorID    string
	AuthorName  string
	PersonID    int64 // 0 for the bot and strangers
	SentTS      int64
	Outgoing    bool
	Kind        string
	Body        string
	ReplyToTS   int64
	ReplyToAuth string
	Reaction    string
	TargetTS    int64
	TargetAuth  string
	Removed     bool
	Attachments []chat.Attachment
}

// RecentMessages returns up to limit of the newest messages in a
// conversation, oldest first (log order). Incoming messages are bounded by
// maxID so a run sees the conversation up to the messages it is
// answering, not ones still queued for the next run; the bot's own
// messages are always included.
func (s *Store) RecentMessages(ctx context.Context, transport, conversationID string, maxID int64, limit int) ([]LoggedMessage, error) {
	rows, err := s.q.RecentMessages(ctx, queries.RecentMessagesParams{Transport: transport, ConversationID: conversationID, MaxID: maxID, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]LoggedMessage, len(rows))
	for i, r := range rows {
		out[len(rows)-1-i] = toLogged(r)
	}
	return out, nil
}

// LoggedConversation is one conversation in the message log.
type LoggedConversation struct {
	Transport      string
	ConversationID string
	MaxID          int64  // newest message id
	Profile        string // profile the newest message was logged under
}

// Conversations lists every conversation in the message log.
func (s *Store) Conversations(ctx context.Context) ([]LoggedConversation, error) {
	rows, err := s.q.LoggedConversations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LoggedConversation, len(rows))
	for i, r := range rows {
		out[i] = LoggedConversation{Transport: r.Transport, ConversationID: r.ConversationID, MaxID: r.MaxID, Profile: r.Profile}
	}
	return out, nil
}

// MessagesAfter returns up to limit messages of a conversation with ids
// above afterID, oldest first.
func (s *Store) MessagesAfter(ctx context.Context, transport, conversationID string, afterID int64, limit int) ([]LoggedMessage, error) {
	rows, err := s.q.MessagesAfter(ctx, queries.MessagesAfterParams{Transport: transport, ConversationID: conversationID, ID: afterID, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]LoggedMessage, len(rows))
	for i, r := range rows {
		out[i] = toLogged(r)
	}
	return out, nil
}

// MessageByRef finds a logged message by its transport reference.
func (s *Store) MessageByRef(ctx context.Context, transport, conversationID, authorID string, ts int64) (LoggedMessage, bool, error) {
	r, err := s.q.GetMessageByRef(ctx, queries.GetMessageByRefParams{Transport: transport, ConversationID: conversationID, AuthorID: authorID, SentTs: ts})
	if errors.Is(err, sql.ErrNoRows) {
		return LoggedMessage{}, false, nil
	}
	if err != nil {
		return LoggedMessage{}, false, err
	}
	return toLogged(r), true, nil
}

// ---- notices --------------------------------------------------------------

// Notice is a message a module sent to one person through module.Notifier.
type Notice struct {
	ID             int64
	ConversationID string
	SentTS         int64
	Module         string
	PersonID       int64
}

// RecordNotice stores a sent notice and returns its id.
func (s *Store) RecordNotice(ctx context.Context, transport string, n Notice) (int64, error) {
	return s.q.InsertNotice(ctx, queries.InsertNoticeParams{
		Transport: transport, ConversationID: n.ConversationID, SentTs: n.SentTS, Module: n.Module, PersonID: n.PersonID, CreatedAt: s.TS(),
	})
}

// NoticeByRef finds the notice sent as the message with the timestamp.
func (s *Store) NoticeByRef(ctx context.Context, transport, conversationID string, ts int64) (Notice, bool, error) {
	r, err := s.q.GetNoticeByRef(ctx, queries.GetNoticeByRefParams{Transport: transport, ConversationID: conversationID, SentTs: ts})
	if errors.Is(err, sql.ErrNoRows) {
		return Notice{}, false, nil
	}
	if err != nil {
		return Notice{}, false, err
	}
	return Notice{ID: r.ID, ConversationID: r.ConversationID, SentTS: r.SentTs, Module: r.Module, PersonID: r.PersonID}, true, nil
}

// NoticesBySentTS finds a person's notices sent at a timestamp, in any
// conversation.
func (s *Store) NoticesBySentTS(ctx context.Context, transport string, personID, ts int64) ([]Notice, error) {
	rows, err := s.q.NoticesBySentTS(ctx, queries.NoticesBySentTSParams{Transport: transport, SentTs: ts, PersonID: personID})
	if err != nil {
		return nil, err
	}
	out := make([]Notice, 0, len(rows))
	for _, r := range rows {
		out = append(out, Notice{ID: r.ID, ConversationID: r.ConversationID, SentTS: r.SentTs, Module: r.Module, PersonID: r.PersonID})
	}
	return out, nil
}

// SentNotice is what the bot sent as a notice, and when.
type SentNotice struct {
	ID   int64
	Body string
	At   time.Time
}

// NoticeMessages returns what was sent as the notices with the given ids,
// oldest first, but only those a module sent to one person in one
// conversation: a module can't read back anything else.
func (s *Store) NoticeMessages(ctx context.Context, transport, conversationID, module string, personID int64, ids []int64) ([]SentNotice, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.q.NoticeMessages(ctx, queries.NoticeMessagesParams{
		Transport: transport, ConversationID: conversationID, Module: module, PersonID: personID, Ids: ids,
	})
	if err != nil {
		return nil, err
	}
	out := make([]SentNotice, len(rows))
	for i, r := range rows {
		at, _ := time.Parse(time.RFC3339, r.CreatedAt)
		out[i] = SentNotice{ID: r.ID, Body: r.Body, At: at}
	}
	return out, nil
}

func toLogged(r queries.Message) LoggedMessage {
	var att []chat.Attachment
	_ = json.Unmarshal([]byte(r.AttachmentsJson), &att) // written by RecordMessage; '[]' when none
	return LoggedMessage{
		ID: r.ID, AuthorID: r.AuthorID, AuthorName: r.AuthorName, PersonID: derefI(r.PersonID), SentTS: r.SentTs, Outgoing: r.Direction == "out",
		Kind: r.Kind, Body: r.Body, ReplyToTS: derefI(r.ReplyToTs), ReplyToAuth: deref(r.ReplyToAuthor),
		Reaction: deref(r.ReactionEmoji), TargetTS: derefI(r.ReactionTargetTs), TargetAuth: deref(r.ReactionTargetAuthor),
		Removed: r.ReactionRemoved != 0, Attachments: att,
	}
}

// ---- agent_runs -----------------------------------------------------------

// AgentRun is one recorded model run.
type AgentRun struct {
	Kind, Profile, ConversationID, Trigger, Model, InputSummary string
	Transcript                                                  any
	TokensIn, TokensOut                                         int
	Duration                                                    time.Duration
	Err                                                         error
}

// ChatRunAnswered reports whether a chat run in a conversation has
// already answered the message with this trigger ("<author>@<ts>").
func (s *Store) ChatRunAnswered(ctx context.Context, conversationID, trigger string) (bool, error) {
	return s.q.ChatRunAnswered(ctx, queries.ChatRunAnsweredParams{ConversationID: conversationID, Trigger: trigger})
}

// RecordAgentRun stores a run; transcript is JSON-encoded.
func (s *Store) RecordAgentRun(ctx context.Context, r AgentRun) (int64, error) {
	tj, _ := json.Marshal(r.Transcript)
	outcome, errText := "ok", ""
	if r.Err != nil {
		outcome, errText = "error", r.Err.Error()
	}
	return s.q.InsertAgentRun(ctx, queries.InsertAgentRunParams{
		Kind: r.Kind, Profile: r.Profile, ConversationID: r.ConversationID, Trigger: r.Trigger, Model: r.Model,
		InputSummary: r.InputSummary, TranscriptJson: string(tj), TokensIn: int64(r.TokensIn), TokensOut: int64(r.TokensOut),
		DurationMs: r.Duration.Milliseconds(), Outcome: outcome, Error: errText, CreatedAt: s.TS(),
	})
}

// ---- helpers --------------------------------------------------------------

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonZero(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefI(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
