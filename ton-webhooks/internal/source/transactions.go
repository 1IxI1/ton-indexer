package source

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/strict"
	"github.com/toncenter/ton-indexer/ton-webhooks/internal/domain"
)

type TransactionsReader struct {
	Pool      *pgxpool.Pool
	Network   domain.Network
	StatePool *pgxpool.Pool
}

type transactionSession struct {
	tx        pgx.Tx
	state     pgx.Tx // Shares tx in standalone.
	hot       bool
	bounds    Bounds
	network   domain.Network
	eventType domain.EventType
	limit     int
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
}

var _ Reader = (*TransactionsReader)(nil)

func (r *TransactionsReader) Open(ctx context.Context, network domain.Network, eventType domain.EventType, limits Limits) (Session, error) {
	if (network != domain.Mainnet && network != domain.Testnet) || network != r.Network || eventType != domain.Transactions {
		return nil, domain.ErrCursorScope
	}
	s, err := openSnapshot(ctx, r.Pool, r.StatePool, network, eventType, limits)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func openSnapshot(ctx context.Context, pool, statePool *pgxpool.Pool, network domain.Network, eventType domain.EventType, limits Limits) (*transactionSession, error) {
	if pool == nil {
		return nil, errors.New("missing source pool")
	}
	if limits.MaxRows <= 0 || limits.MaxRows > 1000 || limits.MaxDuration <= 0 || limits.MaxDuration > MaxSnapshotDuration {
		return nil, errors.New("source limits require 1..1000 rows and a duration <= 10s")
	}
	ctx, cancel := context.WithTimeout(ctx, limits.MaxDuration)
	s := &transactionSession{network: network, eventType: eventType, limit: limits.MaxRows, ctx: ctx, cancel: cancel}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		cancel()
		return nil, err
	}
	s.tx = tx
	if err = s.readBounds(ctx, statePool, opts); err != nil {
		_ = s.Close(context.Background())
		return nil, fmt.Errorf("%w: source bounds unavailable: %w", strict.ErrSourceNotReady, err)
	}
	return s, nil
}

func (s *transactionSession) readBounds(ctx context.Context, statePool *pgxpool.Pool, opts pgx.TxOptions) error {
	b := &s.bounds
	const oldest = `(SELECT seqno FROM blocks
		WHERE workchain=-1 AND shard=-9223372036854775808
		  AND mc_block_seqno=seqno AND mc_block_seqno <= p.finalized_mc_seqno
		ORDER BY seqno LIMIT 1)`
	if statePool == nil {
		s.state = s.tx
		err := s.tx.QueryRow(ctx, `SELECT `+oldest+`, p.finalized_mc_seqno, w.value
			FROM ton_db_version v JOIN _ton_indexer_progress p USING (id)
			JOIN _ton_state_watermark w USING (id)
			WHERE v.id=1 AND v.major=1 AND v.minor=4 AND v.role='standalone'`).
			Scan(&b.MinAvailableMCSeqno, &b.PostgresHeadMCSeqno, &b.StateHeadMCSeqno)
		if err != nil {
			return err
		}
	} else {
		// Before the first split, hot starts at the oldest finalized MC block.
		err := s.tx.QueryRow(ctx, `SELECT coalesce(s.seqno, `+oldest+`), p.finalized_mc_seqno
			FROM ton_db_version v JOIN _ton_indexer_progress p USING (id)
			LEFT JOIN _ton_hot_cold_split s USING (id)
			WHERE v.id=1 AND v.major=1 AND v.minor=4 AND v.role='hot'`).
			Scan(&b.MinAvailableMCSeqno, &b.PostgresHeadMCSeqno)
		if err != nil {
			return err
		}
		state, err := statePool.BeginTx(ctx, opts)
		if err != nil {
			return err
		}
		s.state, s.hot = state, true
		err = state.QueryRow(ctx, `SELECT w.value FROM ton_db_version v JOIN _ton_state_watermark w USING (id)
			WHERE v.id=1 AND v.major=1 AND v.minor=4 AND v.role='state'`).Scan(&b.StateHeadMCSeqno)
		if err != nil {
			return err
		}
	}
	b.HeadMCSeqno = min(b.PostgresHeadMCSeqno, b.StateHeadMCSeqno)
	if b.MinAvailableMCSeqno < 0 || b.HeadMCSeqno < b.MinAvailableMCSeqno {
		return fmt.Errorf("invalid source range %d..%d", b.MinAvailableMCSeqno, b.HeadMCSeqno)
	}
	return nil
}

func (s *transactionSession) Bounds() Bounds { return s.bounds }

// Each call combines the session lifetime with the caller's cancellation.
func (s *transactionSession) callContext(parent context.Context) (context.Context, func(), error) {
	if s.closed {
		return nil, nil, errors.New("source snapshot is closed")
	}
	if err := s.ctx.Err(); err != nil {
		return nil, nil, err
	}
	deadline, _ := s.ctx.Deadline()
	ctx, cancel := context.WithDeadline(parent, deadline)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() { stop(); cancel() }, nil
}

func (s *transactionSession) Close(ctx context.Context) error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.cancel()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if s.hot {
		return errors.Join(rollback(ctx, s.state), rollback(ctx, s.tx))
	}
	return rollback(ctx, s.tx)
}

func rollback(ctx context.Context, tx pgx.Tx) error {
	err := tx.Rollback(ctx)
	if errors.Is(err, pgx.ErrTxClosed) {
		return nil
	}
	return err
}

// Keep the MC parameter explicit on both partitioned tables for pruning.
// The outer masterchain block key selects at most one row.
const transactionInputs = `
	from transactions T
	left join messages I on I.mc_seqno=$1 and I.tx_lt=T.lt and I.tx_hash=T.hash and I.direction='in'
	where T.mc_block_seqno=$1 and T.mc_block_seqno=B.mc_block_seqno%s`

const masterchainBlock = `
	where B.workchain=-1 and B.shard=-9223372036854775808 and B.seqno=$1 and B.mc_block_seqno=$1`

const transactionPage = `
	select P.lt,P.hash,P.missing_in,P.account,P.opcode
	from blocks B
	left join lateral (
		select T.lt,T.hash,T.descr='ord' and I.tx_hash is null as missing_in,T.account,I.opcode` + transactionInputs + `
		order by T.lt,T.hash limit ($2::int + 1)
	) P on true` + masterchainBlock + `
	order by P.lt,P.hash`

// scanPage validates the position and incoming message even on the lookahead
// row. The stream-specific columns follow these three fields; visit only sees
// the first limit positions. Sessions must not be used concurrently.
func (s *transactionSession) scanPage(parent context.Context, after domain.Cursor, query string, fields []any, visit func(domain.Cursor) error) (*Discovery, error) {
	if err := after.Validate(); err != nil {
		return nil, err
	}
	if after.Network != s.network || after.EventType != s.eventType {
		return nil, domain.ErrCursorScope
	}
	ctx, cancel, err := s.callContext(parent)
	if err != nil {
		return nil, err
	}
	defer cancel()
	d := &Discovery{owner: s, start: after, through: after, status: Ready}
	// Check rollback before availability, even for a completed cursor at head.
	if after.MCSeqno > s.bounds.HeadMCSeqno {
		d.status = NotReady
		d.reason = "head_behind_cursor"
		return d, nil
	}
	block := int64(after.MCSeqno)
	if after.BlockComplete {
		block++
	}
	if block > int64(s.bounds.HeadMCSeqno) {
		return d, nil
	}
	if block < int64(s.bounds.MinAvailableMCSeqno) {
		d.status = DataLoss
		d.reason = "cursor_before_hot_boundary"
		return d, nil
	}
	seek := ""
	args := []any{int32(block), s.limit}
	if !after.BlockComplete {
		seek = ` and (T.lt,T.hash)>($3,$4::tonhash)`
		args = append(args, int64(after.LT), after.Hash)
	}
	rows, err := s.tx.Query(ctx, fmt.Sprintf(query, seek), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lt int64
	var hash [32]byte
	var missingIn bool
	dest := append([]any{&lt, &hash, &missingIn}, fields...)
	var exists bool
	previous := after
	n := 0
	for rows.Next() {
		exists = true
		// LT is NOT NULL. Only a block with no remaining candidates yields
		// the null-extended row of the LEFT JOIN LATERAL.
		if rows.RawValues()[0] == nil {
			continue
		}
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		if missingIn {
			return nil, fmt.Errorf("%w: missing incoming message", strict.ErrSourceNotReady)
		}
		if lt < 0 {
			return nil, fmt.Errorf("%w: invalid transaction position", strict.ErrSourceNotReady)
		}
		pos := domain.Cursor{Network: s.network, EventType: s.eventType, MCSeqno: int32(block), LT: uint64(lt), Hash: hash}
		if cmp, _ := domain.Compare(previous, pos); cmp >= 0 {
			if s.eventType == domain.JettonTransfers {
				return nil, fmt.Errorf("%w: ambiguous jetton message link", strict.ErrSourceNotReady)
			}
			return nil, fmt.Errorf("%w: duplicate transaction/input", strict.ErrSourceNotReady)
		}
		n++
		if n > s.limit {
			continue
		}
		if err = visit(pos); err != nil {
			return nil, err
		}
		previous = pos
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	switch {
	case !exists:
		d.status, d.reason = NotReady, "missing_mc_block"
	case n > s.limit:
		d.through = previous
	default:
		d.through = domain.Cursor{Network: s.network, EventType: s.eventType, MCSeqno: int32(block), BlockComplete: true}
	}
	return d, nil
}

// Discover visits at most one MC block and reads only routing fields.
func (s *transactionSession) Discover(parent context.Context, after domain.Cursor) (*Discovery, error) {
	var account models.AccountAddress
	var opcode *int32
	var candidates []TransactionCandidate
	d, err := s.scanPage(parent, after, transactionPage, []any{&account, &opcode}, func(pos domain.Cursor) error {
		c := TransactionCandidate{Account: account, Position: pos}
		if opcode != nil {
			op := uint32(*opcode)
			c.Opcode = &op
		}
		candidates = append(candidates, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.candidates = candidates
	return d, nil
}

func (s *transactionSession) Read(ctx context.Context, after domain.Cursor, filter TransactionFilter) (Page, error) {
	d, err := s.Discover(ctx, after)
	if err != nil {
		return Page{ScannedThrough: after, Status: NotReady}, err
	}
	return s.Materialize(ctx, d, filter)
}

// Materialize can be called for several filters against the same discovery.
// A failed dependency discards this page; its cursor stays at discovery.start.
func (s *transactionSession) Materialize(parent context.Context, d *Discovery, filter TransactionFilter) (Page, error) {
	if d == nil || d.owner != s {
		return Page{}, errors.New("discovery belongs to a different snapshot")
	}
	page := Page{ScannedThrough: d.start, Status: NotReady, Reason: d.reason}
	ctx, cancel, err := s.callContext(parent)
	if err != nil {
		return page, err
	}
	defer cancel()
	if d.status != Ready {
		page.Status = d.status
		return page, nil
	}
	accounts, err := normalizedSet(filter.Accounts, "filter account")
	if err != nil {
		return page, err
	}
	opcodes := make(map[uint32]bool, len(filter.Opcodes))
	for _, op := range filter.Opcodes {
		opcodes[op] = true
	}
	var keys []strict.TransactionKey
	var candidates []Candidate
	for _, c := range d.candidates {
		if !accounts[c.Account] || (len(opcodes) > 0 && (c.Opcode == nil || !opcodes[*c.Opcode])) {
			continue
		}
		keys = append(keys, keyAt(c.Position))
		candidates = append(candidates, Candidate{Position: c.Position, Disposition: Ready})
	}
	txs, err := s.loadTransactions(ctx, keys)
	if err != nil {
		return sourceFailure(page, err)
	}
	for i, key := range keys {
		t := txs[key.Hash]
		candidates[i].Transaction = t
		candidates[i].Event = &TransactionEvent{ID: "tx:" + string(s.network) + ":" + string(t.Hash), Type: "transaction", MCSeqno: t.McSeqno, MatchedAddresses: []models.AccountAddress{t.Account}, Transaction: t}
	}
	return s.finishPage(ctx, d, candidates)
}
