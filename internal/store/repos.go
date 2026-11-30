package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Message is a delivered Telegram notification.
type Message struct {
	ID             int64
	Instance       string
	Destination    string
	ChatID         int64
	TopicID        int
	FirstMessageID int
	MessageID      int // the part carrying the inline keyboard
	GroupKey       string
	Status         string
	Payload        string // JSON webhook message as delivered
	BaseText       string // text of MessageID without the status block
	Token          string
	HasKeyboard    bool
	Details        bool
	AckBy          string
	AckAt          time.Time
	ResolvedAt     time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

const messageCols = `id, instance, destination, chat_id, topic_id, first_message_id, message_id, group_key, status,
	payload, base_text, token, has_keyboard, details, ack_by, ack_at, resolved_at, created_at, updated_at`

func scanMessage(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var ackAt, resolvedAt, created, updated int64
	err := row.Scan(&m.ID, &m.Instance, &m.Destination, &m.ChatID, &m.TopicID, &m.FirstMessageID, &m.MessageID,
		&m.GroupKey, &m.Status, &m.Payload, &m.BaseText, &m.Token, &m.HasKeyboard, &m.Details, &m.AckBy,
		&ackAt, &resolvedAt, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.AckAt, m.ResolvedAt, m.CreatedAt, m.UpdatedAt = fromMS(ackAt), fromMS(resolvedAt), fromMS(created), fromMS(updated)
	return &m, nil
}

// InsertMessage stores a message and sets its ID.
func (s *Store) InsertMessage(ctx context.Context, m *Message) error {
	now := s.now()
	m.CreatedAt, m.UpdatedAt = now, now
	res, err := s.db.ExecContext(ctx, `INSERT INTO messages (instance, destination, chat_id, topic_id, first_message_id,
		message_id, group_key, status, payload, base_text, token, has_keyboard, details, ack_by, ack_at, resolved_at,
		created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Instance, m.Destination, m.ChatID, m.TopicID, m.FirstMessageID, m.MessageID, m.GroupKey, m.Status,
		m.Payload, m.BaseText, m.Token, m.HasKeyboard, m.Details, m.AckBy, ms(m.AckAt), ms(m.ResolvedAt),
		ms(now), ms(now))
	if err != nil {
		return err
	}
	m.ID, err = res.LastInsertId()
	return err
}

// GetMessage loads a message by row ID.
func (s *Store) GetMessage(ctx context.Context, id int64) (*Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageCols+` FROM messages WHERE id = ?`, id))
}

// LastMessageForGroup returns the most recent message for a group in a destination.
func (s *Store) LastMessageForGroup(ctx context.Context, instance, destination, groupKey string) (*Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageCols+` FROM messages
		WHERE instance = ? AND destination = ? AND group_key = ? ORDER BY id DESC LIMIT 1`, instance, destination, groupKey))
}

// UpdateMessage persists mutable fields.
func (s *Store) UpdateMessage(ctx context.Context, m *Message) error {
	m.UpdatedAt = s.now()
	_, err := s.db.ExecContext(ctx, `UPDATE messages SET chat_id = ?, status = ?, payload = ?, base_text = ?,
		has_keyboard = ?, details = ?, ack_by = ?, ack_at = ?, resolved_at = ?, updated_at = ? WHERE id = ?`,
		m.ChatID, m.Status, m.Payload, m.BaseText, m.HasKeyboard, m.Details, m.AckBy, ms(m.AckAt), ms(m.ResolvedAt),
		ms(m.UpdatedAt), m.ID)
	return err
}

// MigrateChat rewrites a chat ID after Telegram upgraded a group to a supergroup.
func (s *Store) MigrateChat(ctx context.Context, from, to int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE messages SET chat_id = ? WHERE chat_id = ?`, to, from); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE callback_tokens SET chat_id = ? WHERE chat_id = ?`, to, from); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pending_inputs SET chat_id = ? WHERE chat_id = ?`, to, from)
	return err
}

// Token kinds.
const (
	TokenMessage = "msg"     // actions on a delivered notification
	TokenSilence = "silence" // actions on one silence (expire confirmation)
	TokenPage    = "page"    // list pagination / instance selection
	TokenCommand = "cmd"     // confirmation of a /silence command
	TokenConfirm = "confirm" // single-use confirmation of a notification silence
)

// Token maps short callback tokens to server-side context.
type Token struct {
	Token      string
	Kind       string
	Instance   string
	ChatID     int64
	MessageRef int64
	Data       string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// InsertToken stores a callback token.
func (s *Store) InsertToken(ctx context.Context, t *Token) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = s.now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO callback_tokens (token, kind, instance, chat_id, message_ref, data,
		created_at, expires_at) VALUES (?,?,?,?,?,?,?,?)`, t.Token, t.Kind, t.Instance, t.ChatID, t.MessageRef, t.Data,
		ms(t.CreatedAt), ms(t.ExpiresAt))
	return err
}

// GetToken loads a token. Expired tokens are reported as ErrNotFound.
func (s *Store) GetToken(ctx context.Context, token string) (*Token, error) {
	var t Token
	var created, expires int64
	err := s.db.QueryRowContext(ctx, `SELECT token, kind, instance, chat_id, message_ref, data, created_at, expires_at
		FROM callback_tokens WHERE token = ?`, token).Scan(&t.Token, &t.Kind, &t.Instance, &t.ChatID, &t.MessageRef,
		&t.Data, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.CreatedAt, t.ExpiresAt = fromMS(created), fromMS(expires)
	if !s.now().Before(t.ExpiresAt) {
		return nil, ErrNotFound
	}
	return &t, nil
}

// DeleteToken removes a token (single-use tokens).
func (s *Store) DeleteToken(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM callback_tokens WHERE token = ?`, token)
	return err
}

// Silence state tracked by the bot.
type Silence struct {
	Instance   string
	ID         string
	MessageRef int64
	Matchers   string // JSON
	StartsAt   time.Time
	EndsAt     time.Time
	Actor      string
	State      string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// UpsertSilence inserts or updates a tracked silence.
func (s *Store) UpsertSilence(ctx context.Context, sl *Silence) error {
	now := s.now()
	if sl.CreatedAt.IsZero() {
		sl.CreatedAt = now
	}
	sl.UpdatedAt = now
	_, err := s.db.ExecContext(ctx, `INSERT INTO silences (instance, id, message_ref, matchers, starts_at, ends_at, actor,
		state, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(instance, id) DO UPDATE SET message_ref = CASE WHEN excluded.message_ref != 0 THEN excluded.message_ref ELSE message_ref END,
		matchers = excluded.matchers, starts_at = excluded.starts_at, ends_at = excluded.ends_at,
		actor = excluded.actor, state = excluded.state, updated_at = excluded.updated_at`,
		sl.Instance, sl.ID, sl.MessageRef, sl.Matchers, ms(sl.StartsAt), ms(sl.EndsAt), sl.Actor, sl.State,
		ms(sl.CreatedAt), ms(sl.UpdatedAt))
	return err
}

// SetSilenceState updates the state and end time of a tracked silence.
func (s *Store) SetSilenceState(ctx context.Context, instance, id, state string, endsAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE silences SET state = ?, ends_at = ?, updated_at = ? WHERE instance = ? AND id = ?`,
		state, ms(endsAt), ms(s.now()), instance, id)
	return err
}

// ReplaceSilenceID records that Alertmanager replaced a silence with a new ID (non in-place update).
func (s *Store) ReplaceSilenceID(ctx context.Context, instance, oldID, newID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE silences SET id = ?, updated_at = ? WHERE instance = ? AND id = ?`,
		newID, ms(s.now()), instance, oldID)
	return err
}

const silenceCols = `instance, id, message_ref, matchers, starts_at, ends_at, actor, state, created_at, updated_at`

func (s *Store) querySilences(ctx context.Context, q string, args ...any) ([]Silence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+silenceCols+` FROM silences `+q, args...) //nolint:gosec // q is a constant clause
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Silence
	for rows.Next() {
		var sl Silence
		var st, en, cr, up int64
		if err := rows.Scan(&sl.Instance, &sl.ID, &sl.MessageRef, &sl.Matchers, &st, &en, &sl.Actor, &sl.State, &cr, &up); err != nil {
			return nil, err
		}
		sl.StartsAt, sl.EndsAt, sl.CreatedAt, sl.UpdatedAt = fromMS(st), fromMS(en), fromMS(cr), fromMS(up)
		out = append(out, sl)
	}
	return out, rows.Err()
}

// SilencesForMessage returns tracked silences linked to a message (non-expired only when activeOnly).
func (s *Store) SilencesForMessage(ctx context.Context, messageRef int64, activeOnly bool) ([]Silence, error) {
	if activeOnly {
		return s.querySilences(ctx, `WHERE message_ref = ? AND state != 'expired' ORDER BY created_at`, messageRef)
	}
	return s.querySilences(ctx, `WHERE message_ref = ? ORDER BY created_at`, messageRef)
}

// ActiveSilences returns all tracked silences that are not expired.
func (s *Store) ActiveSilences(ctx context.Context) ([]Silence, error) {
	return s.querySilences(ctx, `WHERE state != 'expired' ORDER BY instance, created_at`)
}

// GetSilence returns one tracked silence.
func (s *Store) GetSilence(ctx context.Context, instance, id string) (*Silence, error) {
	out, err := s.querySilences(ctx, `WHERE instance = ? AND id = ?`, instance, id)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return &out[0], nil
}

// ClaimDedup records key for ttl. It returns false when the key is already claimed.
func (s *Store) ClaimDedup(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO dedup (key, expires_at) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET expires_at = excluded.expires_at WHERE dedup.expires_at < ?`,
		key, ms(now.Add(ttl)), ms(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseDedup removes a claim (used when delivery failed so a retry can proceed).
func (s *Store) ReleaseDedup(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM dedup WHERE key = ?`, key)
	return err
}

// MarkCallbackProcessed returns false when the callback query ID was already seen.
func (s *Store) MarkCallbackProcessed(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO processed_callbacks (id, created_at) VALUES (?, ?)`, id, ms(s.now()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Pending is a pending free-text input (custom silence duration).
type Pending struct {
	ChatID          int64
	UserID          int64
	Token           string
	Op              string
	PromptMessageID int
	ExpiresAt       time.Time
}

// SetPending stores (replacing) the pending input for a user in a chat.
func (s *Store) SetPending(ctx context.Context, p *Pending) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending_inputs (chat_id, user_id, token, op, prompt_message_id, expires_at)
		VALUES (?,?,?,?,?,?) ON CONFLICT(chat_id, user_id) DO UPDATE SET token = excluded.token, op = excluded.op,
		prompt_message_id = excluded.prompt_message_id, expires_at = excluded.expires_at`,
		p.ChatID, p.UserID, p.Token, p.Op, p.PromptMessageID, ms(p.ExpiresAt))
	return err
}

// GetPending returns the unexpired pending input for a user in a chat.
func (s *Store) GetPending(ctx context.Context, chatID, userID int64) (*Pending, error) {
	var p Pending
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT chat_id, user_id, token, op, prompt_message_id, expires_at FROM pending_inputs
		WHERE chat_id = ? AND user_id = ?`, chatID, userID).Scan(&p.ChatID, &p.UserID, &p.Token, &p.Op, &p.PromptMessageID, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.ExpiresAt = fromMS(exp)
	if !s.now().Before(p.ExpiresAt) {
		return nil, ErrNotFound
	}
	return &p, nil
}

// DeletePending removes a pending input.
func (s *Store) DeletePending(ctx context.Context, chatID, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pending_inputs WHERE chat_id = ? AND user_id = ?`, chatID, userID)
	return err
}

// Ack is an acknowledgement of one alert firing episode (fingerprint + startsAt).
type Ack struct {
	By string
	At time.Time
}

// AckKey identifies an alert firing episode. Use NewAckKey to build it.
type AckKey struct {
	Fingerprint string
	StartsMS    int64
}

// NewAckKey builds the key for an alert's fingerprint and startsAt.
func NewAckKey(fingerprint string, startsAt time.Time) AckKey {
	return AckKey{Fingerprint: fingerprint, StartsMS: ms(startsAt)}
}

// SaveAcks records an acknowledgement for each episode, keeping earlier acks.
func (s *Store) SaveAcks(ctx context.Context, instance string, keys []AckKey, by string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO acks (instance, fingerprint, starts_at, ack_by, ack_at)
			VALUES (?,?,?,?,?)`, instance, k.Fingerprint, k.StartsMS, by, ms(at)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Acks returns the acknowledgements found for the given episodes.
func (s *Store) Acks(ctx context.Context, instance string, keys []AckKey) (map[AckKey]Ack, error) {
	out := map[AckKey]Ack{}
	for _, k := range keys {
		var a Ack
		var at int64
		err := s.db.QueryRowContext(ctx, `SELECT ack_by, ack_at FROM acks WHERE instance = ? AND fingerprint = ? AND starts_at = ?`,
			instance, k.Fingerprint, k.StartsMS).Scan(&a.By, &at)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		a.At = fromMS(at)
		out[k] = a
	}
	return out, nil
}
