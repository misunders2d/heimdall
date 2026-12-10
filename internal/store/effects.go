package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/misunders2d/heimdall/internal/core"
)

// ErrEffectConflict: an effect key already names a reply on another route.
var ErrEffectConflict = errors.New("effect key conflict")

// EnqueueEffect stores out for delivery at most once per effect key: a
// repeated key returns the reply already stored under it, in any state. The
// key is a structured identity (internal/durable: task/attempt/effect),
// kept in the reply's extra JSON, so no schema version changes and an older
// Heimdall still opens the database. Lookup and insert share one transaction
// on the store's single connection.
func (s *Store) EnqueueEffect(effect string, out core.Outbound) (id int64, err error) {
	if effect == "" || len(effect) > 256 {
		return 0, errors.New("effect key must be 1-256 bytes")
	}
	err = s.tx(func(tx *sql.Tx) error {
		// Legacy rows may hold non-JSON extra: never parse those.
		var k core.ConvKey
		var replyTo string
		err := tx.QueryRow(`SELECT id,iface,chat,thread,reply_to FROM outbound WHERE CASE WHEN json_valid(extra) THEN json_extract(extra,'$.effect') END=? ORDER BY id LIMIT 1`, effect).Scan(&id, &k.Interface, &k.Chat, &k.Thread, &replyTo)
		if err == nil && (k != out.Conv || replyTo != out.ReplyTo) {
			// A key names one effect on one route; never adopt another
			// destination's receipt.
			return fmt.Errorf("%w: %q belongs to another route (outbound %d)", ErrEffectConflict, effect, id)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if err := out.Window.Validate(); err != nil {
			return err
		}
		x := outExtra{Window: out.Window, TurnID: out.TurnID, Formatted: out.Formatted, Reactions: out.Reactions, File: out.File, Effect: effect, SlackOwnerMention: out.SlackOwnerMention, SlackOwnerTag: out.SlackOwnerTag, SlackWatch: out.SlackWatch, Failover: out.Failover, Tried: out.Tried}
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO outbound(iface,chat,thread,reply_to,text,extra,state,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			out.Conv.Interface, out.Conv.Chat, out.Conv.Thread, out.ReplyTo, out.Text, string(b), OutPending, now())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// Receipt is a stored reply's delivery state: OutPending, OutSending,
// OutSent or OutFailed (with its error).
type Receipt struct {
	State  string
	Error  string
	SentAt int64 // unix ms; 0 until sent
}

// fallbackID reads a row's private copy (FailOver), 0 when it has none.
// Legacy rows may hold non-JSON extra.
const fallbackID = `coalesce(CASE WHEN json_valid(extra) THEN json_extract(extra,'$.fallback') END,0)`

// OutboundReceipt reads reply id's delivery state. A failed reply with a
// private copy (FailOver) has the copy's state: failed only once the last
// copy failed too.
func (s *Store) OutboundReceipt(id int64) (Receipt, bool, error) {
	var r Receipt
	for found := false; ; found = true {
		var at Receipt
		var sent sql.NullInt64
		var next int64
		err := s.db.QueryRow(`SELECT state,error,sent_at,`+fallbackID+` FROM outbound WHERE id=?`, id).Scan(&at.State, &at.Error, &sent, &next)
		if err == sql.ErrNoRows {
			return r, found, nil
		}
		if err != nil {
			return at, false, err
		}
		r, r.SentAt = at, sent.Int64
		if r.State != OutFailed || next <= id { // a copy is always newer: no loop
			return r, true, nil
		}
		id = next
	}
}

// InboundOutcome is a stored message's state and, once it ran, its turn's.
type InboundOutcome struct {
	State, Detail         string
	Turn                  int64
	TurnState, TurnDetail string
}

// InboundOutcome reads the message msgID of conv; ok=false when it was
// never stored.
func (s *Store) InboundOutcome(conv core.ConvKey, msgID string) (o InboundOutcome, ok bool, err error) {
	err = s.db.QueryRow(`SELECT i.state,i.detail,coalesce(i.turn_id,0),coalesce(t.state,''),coalesce(t.detail,'') FROM inbound i LEFT JOIN turns t ON t.id=i.turn_id WHERE i.iface=? AND i.chat=? AND i.msg_id=?`,
		conv.Interface, conv.Chat, msgID).Scan(&o.State, &o.Detail, &o.Turn, &o.TurnState, &o.TurnDetail)
	if errors.Is(err, sql.ErrNoRows) {
		return o, false, nil
	}
	return o, err == nil, err
}
