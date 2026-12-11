package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const (
	QuotaLimitBeforeReminder = 9

	MetaCursor           = "weixin_cursor"
	MetaContextToken     = "weixin_context"
	MetaTypingTicket     = "typing_ticket"
	MetaPostsSinceIn     = "posts_since_inbound"
	MetaQuotaHold        = "quota_hold"
	MetaQuotaReminded    = "quota_reminded"
	MetaReminderRetryMs  = "reminder_retry_ms"
	MetaLastPollMs       = "last_poll_ms"
	MetaLastInboundMs    = "last_inbound_ms"
	MetaLastDeliveryMs   = "last_delivery_ms"
	MetaLastError        = "last_error"
)

type PendingMedia struct {
	FullURL           string `json:"full_url,omitempty"`
	EncryptQueryParam string `json:"encrypt_query_param,omitempty"`
	MediaAESKey       string `json:"media_aes_key,omitempty"`
	HexKey            string `json:"hex_key,omitempty"`
	AllowUnencrypted  bool   `json:"allow_unencrypted,omitempty"`
}

type Attachment struct {
	Kind      string        `json:"kind"` // image, file, video
	FileName  string        `json:"file_name"`
	LocalPath string        `json:"local_path"`
	SizeBytes int64         `json:"size_bytes"`
	Error     string        `json:"error,omitempty"`
	Pending   *PendingMedia `json:"pending,omitempty"`
}

type InboxMessage struct {
	Seq         int64        `json:"seq"`
	ID          string       `json:"id"`
	WeixinMsgID string       `json:"weixin_msg_id"`
	SenderID    string       `json:"sender_id"`
	Kind        string       `json:"kind"`
	Text        string       `json:"text"`
	Quote       string       `json:"quote,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	CreatedMs   int64        `json:"created_ms"`
	Status      string       `json:"status"`
}

type OutboxItem struct {
	Seq       int64  `json:"seq"`
	ID        string `json:"id"`
	Kind      string `json:"kind"` // text, image, file
	Text      string `json:"text,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
	FileName  string `json:"file_name,omitempty"`
	Status    string `json:"status"` // queued, posting, sent, rejected, uncertain
	ErrorCode string `json:"error_code,omitempty"`
	CreatedMs int64  `json:"created_ms"`
	SentMs    int64  `json:"sent_ms,omitempty"`
}

type StatusSummary struct {
	UnreadCount       int   `json:"unread_count"`
	QueuedOutboxCount int   `json:"queued_outbox_count"`
	PostsSinceInbound int   `json:"posts_since_inbound"`
	QuotaLimit        int   `json:"quota_limit"`
	QuotaHolding      bool  `json:"quota_holding"`
	HasContextToken   bool  `json:"has_context_token"`
	LastPollMs        int64 `json:"last_poll_ms"`
	LastInboundMs     int64 `json:"last_inbound_ms"`
	LastDeliveryMs    int64 `json:"last_delivery_ms"`
	LastError         string `json:"last_error,omitempty"`
}

type Store struct {
	stateDir string
	dbPath   string
	lockPath string
	db       *sql.DB
}

func Open(stateDir string) (*Store, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state_dir %s: %w", stateDir, err)
	}
	dbPath := filepath.Join(stateDir, "state.db")
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{
		stateDir: stateDir,
		dbPath:   dbPath,
		lockPath: filepath.Join(stateDir, "delivery.lock"),
		db:       db,
	}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = os.Chmod(dbPath, 0o600)
	return s, nil
}

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) StateDir() string {
	return s.stateDir
}

func (s *Store) initSchema() error {
	schema := `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS inbox (
	seq              INTEGER PRIMARY KEY AUTOINCREMENT,
	id               TEXT UNIQUE NOT NULL,
	weixin_msg_id    TEXT NOT NULL,
	sender_id        TEXT NOT NULL,
	kind             TEXT NOT NULL,
	text             TEXT NOT NULL,
	quote            TEXT NOT NULL DEFAULT '',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	created_ms       INTEGER NOT NULL,
	status           TEXT NOT NULL DEFAULT 'unread'
);
CREATE INDEX IF NOT EXISTS idx_inbox_status_seq ON inbox(status, seq);

CREATE TABLE IF NOT EXISTS outbox (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	id         TEXT UNIQUE NOT NULL,
	kind       TEXT NOT NULL DEFAULT 'text',
	text       TEXT NOT NULL DEFAULT '',
	file_path  TEXT NOT NULL DEFAULT '',
	file_name  TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT 'queued',
	error_code TEXT NOT NULL DEFAULT '',
	created_ms INTEGER NOT NULL,
	sent_ms    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_outbox_status_seq ON outbox(status, seq);

CREATE TABLE IF NOT EXISTS message_history (
	msg_id     TEXT PRIMARY KEY,
	text       TEXT NOT NULL,
	created_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_message_history_created ON message_history(created_ms);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("initialize sqlite schema: %w", err)
	}
	// Mark any previously interrupted 'posting' rows as 'uncertain' so we never
	// blindly double-deliver after a hard crash mid-HTTP call.
	_, _ = s.db.Exec(`UPDATE outbox SET status='uncertain', error_code='interrupted_during_post' WHERE status='posting'`)
	return nil
}

// WithDeliveryLock acquires an inter-process flock so CLI commands and the
// background daemon coordinate outbound delivery cleanly without double-sends.
func (s *Store) WithDeliveryLock(fn func() error) error {
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open delivery lock: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire delivery lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s *Store) GetMeta(key string) string {
	var val string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if err != nil {
		return ""
	}
	return val
}

func (s *Store) GetMetaInt64(key string) int64 {
	v, _ := strconv.ParseInt(s.GetMeta(key), 10, 64)
	return v
}

func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) SetMetaInt64(key string, val int64) error {
	return s.SetMeta(key, strconv.FormatInt(val, 10))
}

func (s *Store) RememberMessage(msgID, text string, createdMs int64) {
	msgID = strings.TrimSpace(msgID)
	text = strings.TrimSpace(text)
	if msgID == "" || text == "" {
		return
	}
	if createdMs <= 0 {
		createdMs = time.Now().UnixMilli()
	}
	_, _ = s.db.Exec(`INSERT INTO message_history(msg_id, text, created_ms) VALUES(?, ?, ?) ON CONFLICT(msg_id) DO UPDATE SET text=excluded.text`, msgID, text, createdMs)
}

func (s *Store) LookupMessage(msgID string) string {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return ""
	}
	var text string
	if err := s.db.QueryRow(`SELECT text FROM message_history WHERE msg_id = ?`, msgID).Scan(&text); err == nil {
		return text
	}
	return ""
}

func (s *Store) LookupMessageByTime(targetMs, windowMs int64) string {
	if targetMs <= 0 {
		return ""
	}
	var text string
	err := s.db.QueryRow(
		`SELECT text FROM message_history WHERE created_ms BETWEEN ? AND ? ORDER BY ABS(created_ms - ?) ASC LIMIT 1`,
		targetMs-windowMs, targetMs+windowMs, targetMs,
	).Scan(&text)
	if err == nil {
		return text
	}
	return ""
}

// NoteInbound resets the 9-message proactive quota counter when the owner sends a message.
// Returns wokeFromHold=true if the user was replying solely to unlock a held proactive queue.
func (s *Store) NoteInbound(contextToken string, nowMs int64) (wokeFromHold bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if strings.TrimSpace(contextToken) != "" {
		if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, MetaContextToken, strings.TrimSpace(contextToken)); err != nil {
			return false, err
		}
	}
	var holdStr, remindedStr string
	_ = tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, MetaQuotaHold).Scan(&holdStr)
	_ = tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, MetaQuotaReminded).Scan(&remindedStr)
	wokeFromHold = (holdStr == "1" && remindedStr == "1")

	for k, v := range map[string]string{
		MetaPostsSinceIn:    "0",
		MetaQuotaHold:       "0",
		MetaQuotaReminded:   "0",
		MetaReminderRetryMs: "0",
		MetaLastInboundMs:   strconv.FormatInt(nowMs, 10),
	} {
		if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return false, err
		}
	}
	return wokeFromHold, tx.Commit()
}

func (s *Store) HasInboxID(id string) bool {
	var one int
	return s.db.QueryRow(`SELECT 1 FROM inbox WHERE id = ?`, id).Scan(&one) == nil
}

func (s *Store) InsertInbox(msg InboxMessage) (inserted bool, err error) {
	attJSON, err := json.Marshal(msg.Attachments)
	if err != nil {
		return false, err
	}
	if msg.Status == "" {
		msg.Status = "unread"
	}
	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO inbox(id, weixin_msg_id, sender_id, kind, text, quote, attachments_json, created_ms, status)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.WeixinMsgID, msg.SenderID, msg.Kind, msg.Text, msg.Quote, string(attJSON), msg.CreatedMs, msg.Status,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 && msg.Text != "" {
		s.RememberMessage(msg.WeixinMsgID, msg.Text, msg.CreatedMs)
	}
	return n > 0, nil
}

func (s *Store) ReadInbox(ctx context.Context, unreadOnly bool, limit int, markRead bool) ([]InboxMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rows *sql.Rows
	if unreadOnly {
		rows, err = tx.QueryContext(ctx,
			`SELECT seq, id, weixin_msg_id, sender_id, kind, text, quote, attachments_json, created_ms, status
			 FROM inbox WHERE status = 'unread' ORDER BY seq ASC LIMIT ?`, limit)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT seq, id, weixin_msg_id, sender_id, kind, text, quote, attachments_json, created_ms, status
			 FROM (SELECT * FROM inbox ORDER BY seq DESC LIMIT ?) ORDER BY seq ASC`, limit)
	}
	if err != nil {
		return nil, err
	}

	var out []InboxMessage
	var seqs []int64
	for rows.Next() {
		var m InboxMessage
		var attRaw string
		if err := rows.Scan(&m.Seq, &m.ID, &m.WeixinMsgID, &m.SenderID, &m.Kind, &m.Text, &m.Quote, &attRaw, &m.CreatedMs, &m.Status); err != nil {
			rows.Close()
			return nil, err
		}
		if attRaw != "" {
			_ = json.Unmarshal([]byte(attRaw), &m.Attachments)
			for i := range m.Attachments {
				m.Attachments[i].Pending = nil
			}
		}
		if m.Status == "unread" {
			seqs = append(seqs, m.Seq)
		}
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if markRead && len(seqs) > 0 {
		for _, seq := range seqs {
			if _, err := tx.ExecContext(ctx, `UPDATE inbox SET status = 'read' WHERE seq = ?`, seq); err != nil {
				return nil, err
			}
		}
		for i := range out {
			out[i].Status = "read"
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) HasPendingAttachments() bool {
	var one int
	return s.db.QueryRow(`SELECT 1 FROM inbox WHERE attachments_json LIKE '%"pending":%' LIMIT 1`).Scan(&one) == nil
}

func (s *Store) PendingAttachmentRows(limit int) ([]InboxMessage, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(
		`SELECT seq, id, weixin_msg_id, attachments_json FROM inbox WHERE attachments_json LIKE '%"pending":%' ORDER BY seq DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxMessage
	for rows.Next() {
		var m InboxMessage
		var attRaw string
		if err := rows.Scan(&m.Seq, &m.ID, &m.WeixinMsgID, &attRaw); err != nil {
			return nil, err
		}
		if attRaw != "" {
			_ = json.Unmarshal([]byte(attRaw), &m.Attachments)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAttachments(seq int64, atts []Attachment) error {
	raw, err := json.Marshal(atts)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE inbox SET attachments_json = ? WHERE seq = ?`, string(raw), seq)
	return err
}

func (s *Store) EnqueueOutbox(items []OutboxItem) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	nowMs := time.Now().UnixMilli()
	for _, it := range items {
		if it.CreatedMs <= 0 {
			it.CreatedMs = nowMs
		}
		if it.Status == "" {
			it.Status = "queued"
		}
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO outbox(id, kind, text, file_path, file_name, status, created_ms)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`,
			it.ID, it.Kind, it.Text, it.FilePath, it.FileName, it.Status, it.CreatedMs,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) NextQueuedOutbox() (*OutboxItem, int, error) {
	var pending int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE status = 'queued'`).Scan(&pending); err != nil {
		return nil, 0, err
	}
	if pending == 0 {
		return nil, 0, nil
	}
	var it OutboxItem
	err := s.db.QueryRow(
		`SELECT seq, id, kind, text, file_path, file_name, status, error_code, created_ms, sent_ms
		 FROM outbox WHERE status = 'queued' ORDER BY seq ASC LIMIT 1`,
	).Scan(&it.Seq, &it.ID, &it.Kind, &it.Text, &it.FilePath, &it.FileName, &it.Status, &it.ErrorCode, &it.CreatedMs, &it.SentMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return &it, pending, nil
}

func (s *Store) MarkOutboxStatus(id, status, errCode string, sentMs int64) error {
	_, err := s.db.Exec(
		`UPDATE outbox SET status = ?, error_code = ?, sent_ms = CASE WHEN ? > 0 THEN ? ELSE sent_ms END WHERE id = ?`,
		status, errCode, sentMs, sentMs, id,
	)
	return err
}

func (s *Store) NoteOutboundPost(nowMs int64) error {
	posts := s.GetMetaInt64(MetaPostsSinceIn) + 1
	if err := s.SetMetaInt64(MetaPostsSinceIn, posts); err != nil {
		return err
	}
	return s.SetMetaInt64(MetaLastDeliveryMs, nowMs)
}

func (s *Store) QuotaState() (posts int, holding bool, reminded bool) {
	posts = int(s.GetMetaInt64(MetaPostsSinceIn))
	holding = s.GetMeta(MetaQuotaHold) == "1"
	reminded = s.GetMeta(MetaQuotaReminded) == "1"
	return
}

func (s *Store) Status() (StatusSummary, error) {
	var unread, queued int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE status = 'unread'`).Scan(&unread); err != nil {
		return StatusSummary{}, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE status = 'queued'`).Scan(&queued); err != nil {
		return StatusSummary{}, err
	}
	posts, holding, _ := s.QuotaState()
	return StatusSummary{
		UnreadCount:       unread,
		QueuedOutboxCount: queued,
		PostsSinceInbound: posts,
		QuotaLimit:        QuotaLimitBeforeReminder,
		QuotaHolding:      holding,
		HasContextToken:   s.GetMeta(MetaContextToken) != "",
		LastPollMs:        s.GetMetaInt64(MetaLastPollMs),
		LastInboundMs:     s.GetMetaInt64(MetaLastInboundMs),
		LastDeliveryMs:    s.GetMetaInt64(MetaLastDeliveryMs),
		LastError:         s.GetMeta(MetaLastError),
	}, nil
}
