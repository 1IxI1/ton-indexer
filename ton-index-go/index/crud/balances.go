package crud

import (
	"context"
	"encoding/base64"
	"errors"
	"math/big"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/rowdata"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

const (
	opJettonTransfer           uint32 = 0x0f8a7ea5
	opJettonInternalTransfer   uint32 = 0x178d4519
	opHipoReceiveTokens        uint32 = 0x5445efee
	opJettonBurn               uint32 = 0x595f07bc
	opJettonBurnNotification   uint32 = 0x7bdd97de
	opStonfiV2BurnNotification uint32 = 0x297437cf
	opHipoBurnNotification     uint32 = 0x688b0213
	opBounceLegacy             uint32 = 0xffffffff
	opBounceNew                uint32 = 0xfffffffe
)

var errIncompleteBalanceTrace = errors.New("trace is incomplete")

// Grams are stored as numeric(38,0). A NULL field must stay distinct from zero.
type grams struct {
	*big.Int
}

func (g *grams) ScanText(src pgtype.Text) error {
	if !src.Valid {
		g.Int = nil
		return nil
	}
	n, ok := new(big.Int).SetString(src.String, 10)
	if !ok {
		return errors.New("invalid integer amount in balance changes")
	}
	g.Int = n
	return nil
}

type ShortMessage struct {
	Hash        *models.HashType
	BodyHash    *models.HashType
	Source      *models.AccountAddress
	Destination *models.AccountAddress
	Opcode      *models.OpcodeType
	Value       grams
	Direction   *string
	FwdFee      grams
	IhrFee      grams
	Bounced     *bool
	Body        *models.BytesType
	Transaction *ShortTransaction
}

type ShortTransaction struct {
	Hash                   models.HashType
	Account                models.AccountAddress
	TotalFees              grams
	Credit                 grams
	CreditDueFeesCollected grams
	Aborted                *bool
	Lt                     int64

	OutMsgs []*ShortMessage
	InMsg   *ShortMessage
}

type amounts map[models.AccountAddress]*big.Int

func (m amounts) at(addr models.AccountAddress) *big.Int {
	if m[addr] == nil {
		m[addr] = new(big.Int)
	}
	return m[addr]
}

func (m amounts) add(addr models.AccountAddress, amount grams) {
	if amount.Int != nil {
		total := m.at(addr)
		total.Add(total, amount.Int)
	}
}

func (m amounts) subtract(addr models.AccountAddress, amount grams) {
	if amount.Int != nil {
		total := m.at(addr)
		total.Sub(total, amount.Int)
	}
}

type BalanceChanges struct {
	Ton     amounts
	Fees    amounts
	Jettons map[models.AccountAddress]map[models.AccountAddress]*big.Int
}

func newBalanceChanges() *BalanceChanges {
	return &BalanceChanges{
		Ton:     make(amounts),
		Fees:    make(amounts),
		Jettons: make(map[models.AccountAddress]map[models.AccountAddress]*big.Int),
	}
}

func (v *BalanceChanges) addFees(addr models.AccountAddress, fee grams) {
	v.Fees.add(addr, fee)
	v.Ton.subtract(addr, fee)
}

func (v *BalanceChanges) addJetton(addr models.AccountAddress, jetton models.AccountAddress, value *big.Int, negate bool) {
	if _, ok := v.Jettons[addr]; !ok {
		v.Jettons[addr] = make(map[models.AccountAddress]*big.Int)
	}
	if _, ok := v.Jettons[addr][jetton]; !ok {
		v.Jettons[addr][jetton] = big.NewInt(0)
	}
	if negate {
		v.Jettons[addr][jetton].Sub(v.Jettons[addr][jetton], value)
	} else {
		v.Jettons[addr][jetton].Add(v.Jettons[addr][jetton], value)
	}
}

func (v *BalanceChanges) pruneZeroJettons() {
	for addr, jettons := range v.Jettons {
		for jetton, bal := range jettons {
			if bal.Sign() == 0 {
				delete(jettons, jetton)
			}
		}
		if len(jettons) == 0 {
			delete(v.Jettons, addr)
		}
	}
}

type walletInfo struct {
	address      models.AccountAddress
	owner        models.AccountAddress
	jettonMaster models.AccountAddress
}

type traceBounds struct {
	mcSeqnoStart *int32
	mcSeqnoEnd   int32
	txCount      int64
}

func (b traceBounds) start() int32 {
	if b.mcSeqnoStart != nil && *b.mcSeqnoStart > 0 && *b.mcSeqnoStart <= b.mcSeqnoEnd {
		return *b.mcSeqnoStart
	}
	return 0
}

func isAborted(tx *ShortTransaction) bool {
	return tx.Aborted != nil && *tx.Aborted
}

func isBounced(msg *ShortMessage) bool {
	return msg.Bounced != nil && *msg.Bounced
}

// Share the signed PostgreSQL values between the body join and the Go filter.
func signedOpcodes(ops ...uint32) []int32 {
	values := make([]int32, len(ops))
	for i, op := range ops {
		values[i] = int32(op)
	}
	return values
}

var (
	jettonOpcodes = signedOpcodes(opJettonTransfer, opJettonInternalTransfer, opHipoReceiveTokens, opJettonBurn)
	bounceOpcodes = signedOpcodes(opBounceLegacy, opBounceNew)
)

func isJettonCandidateTx(tx *ShortTransaction) bool {
	if tx == nil || isAborted(tx) || tx.InMsg == nil || tx.InMsg.Opcode == nil {
		return false
	}
	op := int32(*tx.InMsg.Opcode)
	if isBounced(tx.InMsg) {
		return slices.Contains(bounceOpcodes, op)
	}
	return slices.Contains(jettonOpcodes, op)
}

// Real TEP-74 transfers emit an internal transfer; proxy-TON wallets emit plain
// TON instead, so checking the outbound opcode skips pTON without an address list.
func hasOutboundInternalTransfer(tx *ShortTransaction) bool {
	for _, outMsg := range tx.OutMsgs {
		if outMsg.Destination == nil || outMsg.Opcode == nil {
			continue
		}
		if uint32(*outMsg.Opcode) == opJettonInternalTransfer {
			return true
		}
	}
	return false
}

type jettonBodyKey struct {
	hash    models.HashType
	op      uint32
	bounced bool
}

type jettonBody struct {
	originalOp uint32
	amount     *big.Int // immutable; nil caches a failed parse
	from       models.AccountAddress
}

type balanceJettons struct {
	historical map[models.HashType]walletInfo
	current    map[models.AccountAddress]walletInfo
	bodies     map[jettonBodyKey]jettonBody
}

// Keep parsed bodies local to one calculation. Identical payouts can have
// different recipients, so only the message prefix is shared.
func (j *balanceJettons) body(msg *ShortMessage) jettonBody {
	op, bounced := uint32(*msg.Opcode), isBounced(msg)
	if msg.BodyHash == nil {
		return parseJettonBody(*msg.Body, bounced, op)
	}
	key := jettonBodyKey{*msg.BodyHash, op, bounced}
	if body, ok := j.bodies[key]; ok {
		return body
	}
	if j.bodies == nil {
		j.bodies = make(map[jettonBodyKey]jettonBody)
	}
	body := parseJettonBody(*msg.Body, bounced, op)
	j.bodies[key] = body
	return body
}

// Only require the TEP-74 prefix (op, query_id, amount) so truncated 256-bit
// bounced bodies and non-standard forward_payload layouts still decode.
func parseJettonBody(body models.BytesType, bounced bool, op uint32) jettonBody {
	raw, err := base64.StdEncoding.DecodeString(body.String())
	if err != nil {
		return jettonBody{}
	}
	c, err := cell.FromBOC(raw)
	if err != nil {
		return jettonBody{}
	}
	slice := c.BeginParse()

	loadedOp, err := slice.LoadUInt(32)
	if err != nil || uint32(loadedOp) != op {
		return jettonBody{}
	}

	origOp := op
	if bounced {
		if op == opBounceNew {
			slice, err = slice.LoadRef()
			if err != nil {
				return jettonBody{}
			}
		}
		innerOp, err := slice.LoadUInt(32)
		if err != nil {
			return jettonBody{}
		}
		origOp = uint32(innerOp)
	}

	if _, err := slice.LoadUInt(64); err != nil {
		return jettonBody{}
	}
	amount, err := slice.LoadBigCoins()
	if err != nil {
		return jettonBody{}
	}
	result := jettonBody{originalOp: origOp, amount: amount}
	if !bounced && op == opJettonInternalTransfer {
		if from, err := slice.LoadAddr(); err == nil && from != nil {
			result.from = models.AccountAddress(strings.ToUpper(from.StringRaw()))
		}
	}
	return result
}

func (j *balanceJettons) apply(bc *BalanceChanges, tx *ShortTransaction) {
	if !isJettonCandidateTx(tx) || tx.InMsg.Body == nil {
		return
	}
	w, ok := j.historical[tx.Hash]
	if !ok {
		w, ok = j.current[tx.Account]
	}
	if !ok || w.owner.IsAddressNone() || w.jettonMaster.IsAddressNone() {
		return
	}
	op := uint32(*tx.InMsg.Opcode)
	bounced := isBounced(tx.InMsg)
	if !bounced && op == opJettonTransfer && !hasOutboundInternalTransfer(tx) {
		return
	}
	body := j.body(tx.InMsg)
	if body.amount == nil {
		return
	}
	if !bounced {
		switch op {
		case opJettonTransfer, opJettonBurn:
			bc.addJetton(w.owner, w.jettonMaster, body.amount, true)
		case opJettonInternalTransfer, opHipoReceiveTokens:
			bc.addJetton(w.owner, w.jettonMaster, body.amount, false)
		}
		return
	}
	switch body.originalOp {
	case opJettonInternalTransfer, opJettonBurnNotification, opStonfiV2BurnNotification, opHipoBurnNotification:
		bc.addJetton(w.owner, w.jettonMaster, body.amount, false)
	}
}

// Transactions that collect storage due fees in the credit phase deduct them
// from credit while also including them in total_fees.
func applyTxCredit(bc *BalanceChanges, tx *ShortTransaction) {
	bc.Ton.add(tx.Account, tx.Credit)
	bc.Ton.add(tx.Account, tx.CreditDueFeesCollected)
}

// Subtracts an outbound internal message's value, ihr_fee (delivered into
// receiver credit when IHR is disabled), and fwd_fee from its sender.
func applyOutboundDebit(bc *BalanceChanges, sender models.AccountAddress, msg *ShortMessage) {
	bc.Ton.subtract(sender, msg.Value)
	bc.Ton.subtract(sender, msg.IhrFee)
	bc.addFees(sender, msg.FwdFee)
}

// Computes TON, fee, and jetton balance deltas for either a full trace
// (actionTxHashes empty) or a single action's transaction subset.
func computeBalanceChanges(
	txs map[models.HashType]*ShortTransaction,
	jettons *balanceJettons,
	actionTxHashes []models.HashType,
) (*BalanceChanges, bool) {
	if len(txs) == 0 {
		return nil, false
	}
	bc := newBalanceChanges()

	if len(actionTxHashes) == 0 {
		for _, tx := range txs {
			bc.addFees(tx.Account, tx.TotalFees)
			applyTxCredit(bc, tx)
			for _, outMsg := range tx.OutMsgs {
				if outMsg.Destination == nil {
					continue
				}
				applyOutboundDebit(bc, tx.Account, outMsg)
			}
			jettons.apply(bc, tx)
		}
		bc.pruneZeroJettons()
		return bc, true
	}

	actionSet := make(map[models.HashType]*ShortTransaction, len(actionTxHashes))
	for _, h := range actionTxHashes {
		tx, ok := txs[h]
		if !ok {
			return nil, false
		}
		actionSet[h] = tx
	}

	outMsgByHash := make(map[models.HashType]*ShortMessage)
	for _, tx := range txs {
		for _, outMsg := range tx.OutMsgs {
			if outMsg.Destination != nil && outMsg.Hash != nil {
				outMsgByHash[*outMsg.Hash] = outMsg
			}
		}
	}

	var entryTx *ShortTransaction
	entryCount := 0
	for _, tx := range actionSet {
		var parentInAction bool
		if tx.InMsg != nil && tx.InMsg.Hash != nil {
			if outMsg := outMsgByHash[*tx.InMsg.Hash]; outMsg != nil {
				_, parentInAction = actionSet[outMsg.Transaction.Hash]
			}
		}
		if !parentInAction {
			entryTx = tx
			entryCount++
		}
	}

	// Skip the initiating transaction only when the action has a single entry node
	// whose parent exists in the trace (not a multi-branch forest or trace root).
	var skipInitTx *ShortTransaction
	if len(actionSet) > 1 && entryCount == 1 && entryTx.InMsg != nil && entryTx.InMsg.Hash != nil && outMsgByHash[*entryTx.InMsg.Hash] != nil {
		skipInitTx = entryTx
	}

	for _, tx := range actionSet {
		if tx == skipInitTx {
			continue
		}
		bc.addFees(tx.Account, tx.TotalFees)
		applyTxCredit(bc, tx)
		jettons.apply(bc, tx)

		if tx.InMsg != nil && tx.InMsg.Source != nil && tx.InMsg.Hash != nil {
			if outMsg := outMsgByHash[*tx.InMsg.Hash]; outMsg != nil {
				applyOutboundDebit(bc, outMsg.Transaction.Account, outMsg)
			}
		}
	}
	bc.pruneZeroJettons()
	return bc, true
}

func (fc *fedConns) calculateBalanceChanges(
	traceId models.HashType,
	bounds traceBounds,
	actionTxHashes []models.HashType,
	conn *pgxpool.Conn,
	settings models.RequestSettings,
) (*BalanceChanges, error) {
	txs, err := fetchTrace(traceId, bounds, conn, fc.hotContents(conn), settings)
	if err != nil {
		return nil, err
	}
	// A finalized trace may outlive its first transaction on a rotating hot
	// database. Count distinct transactions, not rows of the message join.
	if len(txs) == 0 || int64(len(txs)) != bounds.txCount {
		return nil, errIncompleteBalanceTrace
	}

	var jettons balanceJettons
	var pending []*ShortTransaction
	var needHistory bool
	for _, tx := range txs {
		if !isJettonCandidateTx(tx) {
			continue
		}
		if tx.InMsg.Body == nil || *tx.InMsg.Body == "" {
			return nil, errIncompleteBalanceTrace
		}
		pending = append(pending, tx)
		if !isBounced(tx.InMsg) && uint32(*tx.InMsg.Opcode) != opHipoReceiveTokens {
			needHistory = true
		}
	}
	if needHistory {
		if err := jettons.loadHistory(conn, traceId, bounds, txs, settings); err != nil {
			return nil, err
		}
	}
	var candidates []models.AccountAddress
	for _, tx := range pending {
		if _, ok := jettons.historical[tx.Hash]; !ok {
			candidates = append(candidates, tx.Account)
		}
	}

	var state SQLQueryer = conn
	if len(candidates) > 0 && fc.db.StatePool != fc.db.Pool {
		tx, release, err := fc.db.stateSnapshotWithReplicaFloor(settings, bounds.mcSeqnoEnd)
		if err != nil {
			return nil, err
		}
		defer release()
		state = tx
	}
	jettons.current, err = checkJettonWallets(uniqueAccountAddresses(candidates), state, bounds.mcSeqnoEnd, settings)
	if err != nil {
		return nil, err
	}

	res, ok := computeBalanceChanges(txs, &jettons, actionTxHashes)
	if !ok {
		return nil, errIncompleteBalanceTrace
	}
	return res, nil
}

func fetchTraceBounds(ctx context.Context, conn *pgxpool.Conn, traceId models.HashType) (traceBounds, bool, error) {
	var b traceBounds
	err := conn.QueryRow(
		ctx,
		`SELECT mc_seqno_start, mc_seqno_end, tx_count FROM traces WHERE trace_id = $1 AND mc_seqno_end <= `+rowdata.FinalizedMC+` ORDER BY mc_seqno_end DESC LIMIT 1`,
		traceId,
	).Scan(&b.mcSeqnoStart, &b.mcSeqnoEnd, &b.txCount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return traceBounds{}, false, nil
		}
		return traceBounds{}, false, err
	}
	return b, true, nil
}

func checkJettonWallets(
	candidates []models.AccountAddress,
	conn SQLQueryer,
	minSeqno int32,
	settings models.RequestSettings,
) (map[models.AccountAddress]walletInfo, error) {
	res := make(map[models.AccountAddress]walletInfo, len(candidates))
	if len(candidates) == 0 {
		return res, nil
	}

	// Cold has an independent history writer and may be ahead even of the
	// state primary. A ready snapshot with no matching wallets returns one
	// NULL row; no rows means we cannot yet rule out a first credit.
	const query = `
		SELECT J.address, J.owner, J.jetton
		FROM _ton_state_watermark W
		LEFT JOIN jetton_wallets J ON J.address = ANY($1::tonaddr[])
		WHERE W.id = 1 AND W.value >= $2`
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, candidates, minSeqno)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ready := false
	for rows.Next() {
		ready = true
		var address, owner, master *models.AccountAddress
		if err := rows.Scan(&address, &owner, &master); err != nil {
			return nil, err
		}
		if address != nil && owner != nil && master != nil {
			res[*address] = walletInfo{address: *address, owner: *owner, jettonMaster: *master}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !ready {
		return nil, errIncompleteBalanceTrace
	}
	return res, nil
}

func fetchTrace(
	traceId models.HashType,
	bounds traceBounds,
	conn *pgxpool.Conn,
	hot bool,
	settings models.RequestSettings,
) (map[models.HashType]*ShortTransaction, error) {
	// Only the incoming copy needs a body. Keep every message for TON debits
	// and parent links, including messages of aborted transactions.
	query := `SELECT Tx.hash, Tx.account, Tx.lt, Tx.total_fees, Tx.credit, Tx.credit_due_fees_collected, Tx.aborted,
		M.msg_hash, M.source, M.destination, M.opcode, M.value, M.direction, M.fwd_fee, M.ihr_fee, M.bounced, B.hash, B.body
		FROM transactions Tx
		LEFT JOIN messages M ON M.tx_hash = Tx.hash AND M.tx_lt = Tx.lt AND M.mc_seqno = Tx.mc_block_seqno
			AND M.mc_seqno BETWEEN $2 AND $3` + rowdata.BodyJoin(hot) + `
			AND M.direction = 'in' AND Tx.aborted IS NOT TRUE
			AND ((M.bounced IS NOT TRUE AND M.opcode = ANY($4::int[]))
				OR (M.bounced IS TRUE AND M.opcode = ANY($5::int[])))
		WHERE Tx.trace_id = $1 AND Tx.mc_block_seqno BETWEEN $2 AND $3`
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, traceId, bounds.start(), bounds.mcSeqnoEnd, jettonOpcodes, bounceOpcodes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	txs := make(map[models.HashType]*ShortTransaction)
	for rows.Next() {
		var (
			t = ShortTransaction{}
			m = ShortMessage{}
		)
		if err := rows.Scan(&t.Hash, &t.Account, &t.Lt, &t.TotalFees, &t.Credit, &t.CreditDueFeesCollected, &t.Aborted,
			&m.Hash, &m.Source, &m.Destination, &m.Opcode, &m.Value, &m.Direction, &m.FwdFee, &m.IhrFee, &m.Bounced, &m.BodyHash, &m.Body); err != nil {
			return nil, err
		}
		tx, ok := txs[t.Hash]
		if !ok {
			tx = &t
			txs[t.Hash] = tx
		}
		if m.Hash != nil && m.Direction != nil {
			msg := &m
			msg.Transaction = tx
			if *m.Direction == "out" {
				tx.OutMsgs = append(tx.OutMsgs, msg)
			} else {
				tx.InMsg = msg
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return txs, nil
}
