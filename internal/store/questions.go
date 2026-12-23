package store

import (
	"database/sql"
	"errors"

	"github.com/misunders2d/heimdall/internal/core"
)

// SentAs records that outbound row id is the platform's message msg. Only
// durable task questions (core.Outbound.Question) keep their IDs, in the
// row's extra JSON, so no schema version changes.
func (s *Store) SentAs(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE outbound SET extra=json_set(extra,'$.sent_ids[#]',?) WHERE id=? AND json_valid(extra) AND json_extract(extra,'$.question') IS NOT NULL`, msg, id)
	return err
}

// QuestionAt is the task question whose message msg is, in chat, sent to
// the private chat of principal key who; "" when it is none.
func (s *Store) QuestionAt(chat core.ConvKey, msg, who string) (question string, err error) {
	err = s.db.QueryRow(`SELECT json_extract(extra,'$.question') FROM outbound WHERE iface=? AND chat=? AND json_valid(extra) AND json_extract(extra,'$.question') IS NOT NULL AND json_extract(extra,'$.private_to')=? AND EXISTS (SELECT 1 FROM json_each(extra,'$.sent_ids') WHERE value=?) ORDER BY id DESC LIMIT 1`,
		chat.Interface, chat.Chat, who, msg).Scan(&question)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return question, err
}

// TurnMessages are the live messages a running turn took so far, accepted
// steers included, in order.
func (s *Store) TurnMessages(turn int64) ([]InboundRow, error) {
	rows, err := s.db.Query("SELECT "+inboundColumns+" FROM inbound WHERE turn_id=? AND state IN (?,?) AND origin=? ORDER BY id", turn, InRunning, InSteered, core.OriginLive)
	if err != nil {
		return nil, err
	}
	return readInbounds(rows)
}
