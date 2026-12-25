package crud

import "github.com/toncenter/ton-indexer/ton-index-go/index/models"

// The classifier records the detected wallet's owner and master for burns,
// mints and the receiving side of transfers. Read those bindings in the same
// history snapshot as the messages. Current state can already have pruned or
// replaced the wallet. Unclassified transactions still use the state lookup.
func (j *balanceJettons) loadHistory(conn SQLQueryer, traceID models.HashType, bounds traceBounds,
	txs map[models.HashType]*ShortTransaction, settings models.RequestSettings) error {
	const query = `
		SELECT A.type, A.tx_hashes, A.asset,
			CASE WHEN A.type = 'jetton_burn' THEN A.source_secondary ELSE A.destination_secondary END,
			CASE WHEN A.type = 'jetton_burn' THEN A.source ELSE A.destination END,
			J.tx_hash
		FROM actions A
		LEFT JOIN jetton_transfers J ON A.type = 'jetton_transfer'
			AND J.mc_seqno BETWEEN $2 AND $3 AND J.tx_hash = ANY(A.tx_hashes)
			AND J.trace_id = A.trace_id AND NOT J.tx_aborted
			AND J.jetton_wallet_address = A.source_secondary AND J.source = A.source
			AND J.jetton_master_address = A.asset
		WHERE A.trace_id = $1 AND A.trace_mc_seqno_end = $3 AND A.success
			AND A.type IN ('jetton_transfer', 'jetton_mint', 'jetton_burn') AND A.asset IS NOT NULL`
	ctx, cancel := requestContext(settings)
	defer cancel()
	rows, err := conn.Query(ctx, query, traceID, bounds.start(), bounds.mcSeqnoEnd)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var hashes []models.HashType
		var master models.AccountAddress
		var wallet, owner *models.AccountAddress
		var senderHash *models.HashType
		if err := rows.Scan(&kind, &hashes, &master, &wallet, &owner, &senderHash); err != nil {
			return err
		}
		if wallet == nil || owner == nil || wallet.IsAddressNone() || owner.IsAddressNone() || master.IsAddressNone() {
			continue
		}
		op := opJettonInternalTransfer
		if kind == "jetton_burn" {
			op = opJettonBurn
		}
		for _, hash := range hashes {
			tx := txs[hash]
			if !isJettonCandidateTx(tx) || tx.Account != *wallet || isBounced(tx.InMsg) || uint32(*tx.InMsg.Opcode) != op {
				continue
			}
			if err := j.bind(tx, *owner, master); err != nil {
				return err
			}
			if senderHash == nil {
				continue
			}
			sender := txs[*senderHash]
			if j.matchesSender(sender, tx) {
				if err := j.bind(sender, *sender.InMsg.Source, master); err != nil {
					return err
				}
			}
		}
	}
	return rows.Err()
}

// A transfer's source is the caller. Only use it for the sending wallet
// recognized by the transfer detector when the delivered internal_transfer
// names the same owner. This excludes delegated calls and unrelated branches.
func (j *balanceJettons) matchesSender(sender, receiver *ShortTransaction) bool {
	in := receiver.InMsg
	if !isJettonCandidateTx(sender) || uint32(*sender.InMsg.Opcode) != opJettonTransfer ||
		sender.InMsg.Source == nil || sender.InMsg.Source.IsAddressNone() ||
		in.Source == nil || *in.Source != sender.Account || in.Hash == nil {
		return false
	}
	for _, out := range sender.OutMsgs {
		if out.Hash != nil && *out.Hash == *in.Hash && out.Destination != nil && *out.Destination == receiver.Account &&
			out.Opcode != nil && uint32(*out.Opcode) == opJettonInternalTransfer {
			return j.body(in).from == *sender.InMsg.Source
		}
	}
	return false
}

func (j *balanceJettons) bind(tx *ShortTransaction, owner, master models.AccountAddress) error {
	if j.historical == nil {
		j.historical = make(map[models.HashType]walletInfo)
	}
	w := walletInfo{address: tx.Account, owner: owner, jettonMaster: master}
	if old, ok := j.historical[tx.Hash]; ok && old != w {
		return errIncompleteBalanceTrace
	}
	j.historical[tx.Hash] = w
	return nil
}
