// Package agentbus implements the host-only workspace message broker.
package agentbus

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type Member struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Harness     string `json:"defaultHarness"`
	Group       string `json:"-"`
	// Key changes on group changes and workspace recreation, even for the same slug.
	Key string `json:"-"`
}

type Activity struct {
	Summary   string    `json:"summary"`
	State     string    `json:"state"`
	Tags      []string  `json:"tags,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type Message struct {
	ID           string `json:"messageId"`
	Thread       string `json:"threadId"`
	From         string `json:"from"`
	To           string `json:"to"`
	Subject      string `json:"subject"`
	Body         string `json:"body"`
	SentAt       string `json:"sentAt"`
	Read         bool   `json:"read"`
	Acknowledged bool   `json:"acknowledged"`
}

type request struct {
	Name      string `json:"name"`
	Arguments struct {
		Activity
		ID         string `json:"id"`
		To         string `json:"to"`
		Subject    string `json:"subject"`
		Body       string `json:"body"`
		MessageID  string `json:"messageId"`
		Thread     string `json:"threadId"`
		UnreadOnly *bool  `json:"unreadOnly"`
		Limit      int    `json:"limit"`
		Before     int64  `json:"before"`
	} `json:"arguments"`
}

func openStore(dir string) (*sql.DB, error) {
	path, err := filepath.Abs(filepath.Join(dir, "bus.db"))
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS activities (owner TEXT PRIMARY KEY, data TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS messages (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE, thread TEXT, sender TEXT, recipient TEXT,
 source TEXT, destination TEXT, subject TEXT, body TEXT, sent TEXT, seen INTEGER DEFAULT 0, ack INTEGER DEFAULT 0);
 CREATE INDEX IF NOT EXISTS inbox ON messages(recipient, seen, seq);
 CREATE INDEX IF NOT EXISTS threads ON messages(thread,seq);
 CREATE INDEX IF NOT EXISTS outgoing ON messages(sender,sent);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func activity(db *sql.DB, key string) (Activity, error) {
	var a Activity
	var data string
	err := db.QueryRow(`SELECT data FROM activities WHERE owner=?`, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	err = json.Unmarshal([]byte(data), &a)
	return a, err
}

func singleLine(s string, max int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= max && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

var unavailable = errors.New("unknown or unavailable recipient, message or thread")

func execute(db *sql.DB, members []Member, me Member, req request) (any, error) {
	a := req.Arguments
	switch req.Name {
	case "bus_update_status":
		if !singleLine(a.Summary, 250) || !slices.Contains([]string{"working", "waiting", "blocked", "idle"}, a.State) || len(a.Tags) > 10 {
			return nil, &inputError{"invalid activity: use a single line of 1–250 characters, a valid state and up to 10 tags"}
		}
		for _, tag := range a.Tags {
			if !singleLine(tag, 40) {
				return nil, &inputError{"invalid tag"}
			}
		}
		a.UpdatedAt = time.Now().UTC()
		data, _ := json.Marshal(a.Activity)
		_, err := db.Exec(`INSERT OR REPLACE INTO activities VALUES (?,?)`, me.Key, string(data))
		return a.Activity, err
	case "bus_list_agents", "bus_get_agent":
		type profile struct {
			Member
			Activity *Activity `json:"activity,omitempty"`
			Self     bool      `json:"self"`
		}
		agents := []profile{}
		for _, peer := range members {
			if peer.Group != me.Group || req.Name == "bus_get_agent" && peer.ID != a.ID {
				continue
			}
			state, err := activity(db, peer.Key)
			if err != nil {
				return nil, err
			}
			p := profile{Member: peer, Self: peer.Key == me.Key}
			if state.Summary != "" {
				p.Activity = &state
			}
			if req.Name == "bus_get_agent" {
				return p, nil
			}
			if len(a.Tags) == 0 || slices.ContainsFunc(a.Tags, func(t string) bool { return slices.Contains(state.Tags, t) }) {
				agents = append(agents, p)
			}
		}
		if req.Name == "bus_get_agent" {
			return nil, unavailable
		}
		return agents, nil
	case "bus_send_message", "bus_reply":
		if strings.TrimSpace(a.Body) == "" || len(a.Body) > 16384 {
			return nil, &inputError{"body must be 1–16384 bytes"}
		}
		id := rand.Text()
		thread := id
		var target string
		if req.Name == "bus_reply" {
			err := db.QueryRow(`SELECT sender,source,thread,subject FROM messages WHERE id=? AND recipient=?`, a.MessageID, me.Key).Scan(&target, &a.To, &thread, &a.Subject)
			if err != nil {
				return nil, unavailable
			}
		}
		if !singleLine(a.Subject, 160) {
			return nil, &inputError{"subject must be a single line of 1–160 characters"}
		}
		for _, peer := range members {
			if peer.ID != a.To || peer.Group != me.Group || peer.Key == me.Key || target != "" && peer.Key != target {
				continue
			}
			now := time.Now().UTC()
			var count int
			if err := db.QueryRow(`SELECT count(*) FROM messages WHERE sender=? AND sent>=?`, me.Key, now.Add(-time.Minute).Format(time.RFC3339Nano)).Scan(&count); err != nil {
				return nil, err
			}
			if count >= 20 {
				return nil, &inputError{"send limit: 20 messages per minute"}
			}
			_, err := db.Exec(`INSERT INTO messages(id,thread,sender,recipient,source,destination,subject,body,sent) VALUES (?,?,?,?,?,?,?,?,?)`, id, thread, me.Key, peer.Key, me.ID, peer.ID, a.Subject, a.Body, now.Format(time.RFC3339Nano))
			return map[string]string{"messageId": id, "threadId": thread, "status": "queued"}, err
		}
		return nil, unavailable
	case "bus_acknowledge":
		result, err := db.Exec(`UPDATE messages SET seen=1,ack=1 WHERE id=? AND recipient=?`, a.MessageID, me.Key)
		if err != nil {
			return nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil, unavailable
		}
		return "acknowledged", nil
	case "bus_read_messages", "bus_get_thread":
		return readPage(db, me.Key, req)
	default:
		return nil, &inputError{"unknown tool"}
	}
}

// Only mark the returned inbox page as read. Thread inspection is non-consuming.
func readPage(db *sql.DB, key string, req request) (any, error) {
	a := req.Arguments
	if a.Limit == 0 {
		a.Limit = 10
	}
	if a.Limit < 1 || a.Limit > 20 {
		return nil, &inputError{"limit must be 1–20"}
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	inbox := req.Name == "bus_read_messages"
	filter := `recipient=? AND (? OR seen=0)`
	args := []any{key, a.UnreadOnly != nil && !*a.UnreadOnly}
	if !inbox {
		filter = `thread=? AND (sender=? OR recipient=?)`
		args = []any{a.Thread, key, key}
	}
	rows, err := tx.Query(`SELECT seq,id,thread,source,destination,subject,body,sent,seen,ack FROM messages WHERE `+filter+` AND (?=0 OR seq<?) ORDER BY seq DESC LIMIT ?`, append(args, a.Before, a.Before, a.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	var cursor int64
	for rows.Next() {
		var m Message
		if err := rows.Scan(&cursor, &m.ID, &m.Thread, &m.From, &m.To, &m.Subject, &m.Body, &m.SentAt, &m.Read, &m.Acknowledged); err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if inbox {
		for i, m := range messages {
			if !m.Read {
				if _, err := tx.Exec(`UPDATE messages SET seen=1 WHERE id=?`, m.ID); err != nil {
					return nil, err
				}
				messages[i].Read = true
			}
		}
	} else if len(messages) == 0 {
		return nil, unavailable
	}
	page := map[string]any{"messages": messages}
	if len(messages) == a.Limit {
		page["before"] = cursor
	}
	return page, tx.Commit()
}
