package v2

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// Limit the number of large Redis replies retained while replay waits on a
// slow client. Consume each batch in request order before starting the next.
const replayBatchSize = 32

func (s *replaySession) readHashes(rdb *redis.Client, keys []string) ([]*redis.MapStringStringCmd, int, error) {
	pipe := rdb.Pipeline()
	reads := make([]*redis.MapStringStringCmd, len(keys))
	for i, key := range keys {
		reads[i] = pipe.HGetAll(s.ctx, key)
	}
	// All event kinds built from this read share its buffer boundary,
	// even if enrichment or client backpressure delays their delivery.
	s.client.mu.Lock()
	beforeRead := len(s.pending)
	s.client.mu.Unlock()
	_, err := pipe.Exec(s.ctx)
	return reads, beforeRead, err
}

// Replay reads the current Redis snapshots and uses the same notification
// builders as live delivery. It never subscribes another client or broadcasts.
func (s *replaySession) load() error {
	rdb := s.manager.rdb
	if rdb == nil {
		return fmt.Errorf("replay Redis is not configured")
	}
	// Copy only the keys needed for Redis I/O. Delivery always uses the live
	// subscription, which may change while these reads are in progress.
	traces := make(map[string]struct{})
	var indexes []string
	s.client.mu.Lock()
	for hash := range s.client.Subscription.SubscribedTraces {
		traces[string(hash)] = struct{}{}
	}
	for address := range s.client.Subscription.SubscribedAddresses {
		if _, ok := s.client.Subscription.EventTypes[EventTransactions]; ok {
			indexes = append(indexes, string(address))
		}
		if _, ok := s.client.Subscription.EventTypes[EventActions]; ok {
			indexes = append(indexes, "_aai:"+string(address))
		}
	}
	s.client.mu.Unlock()
	for batch := range slices.Chunk(indexes, replayBatchSize) {
		pipe := rdb.Pipeline()
		reads := make([]*redis.StringSliceCmd, len(batch))
		for i, index := range batch {
			reads[i] = pipe.ZRange(s.ctx, index, 0, -1)
		}
		if _, err := pipe.Exec(s.ctx); err != nil {
			return err
		}
		for _, read := range reads {
			for _, member := range read.Val() {
				if trace, _, ok := strings.Cut(member, ":"); ok {
					traces[trace] = struct{}{}
				}
			}
		}
	}
	keys := make([]string, 0, len(traces))
	for key := range traces {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for batch := range slices.Chunk(keys, replayBatchSize) {
		started := time.Now().UnixNano()
		reads, beforeRead, err := s.readHashes(rdb, batch)
		if err != nil {
			return err
		}
		for i, read := range reads {
			if err := s.replayTrace(batch[i], read.Val(), started, beforeRead); err != nil {
				return err
			}
		}
	}
	return s.loadAccounts(rdb)
}

func (s *replaySession) replayTrace(key string, raw map[string]string, started int64, beforeRead int) error {
	if len(raw) == 0 {
		return nil
	}
	seq, err := parseRedisVersion(raw["update_seq"], "update_seq")
	if err != nil {
		return fmt.Errorf("trace %s: %w", key, err)
	}
	// Read one Redis snapshot for every requested event type. Calculate its
	// finality before applying account or body-hash filters.
	if raw["streaming_actions_updated"] != "1" {
		delete(raw, "actions")
	}
	traceContext, err := decodeTraceSnapshot(raw, indexModels.HashType(key))
	if err != nil {
		return err
	}
	stage := NewTraceProcessingStage(started, rawTraceSpanName, raw, key, "replay")
	finality := indexModels.FinalityStateFinalized
	allPending := true
	for _, tx := range traceContext.GetTransactions() {
		allPending = allPending && tx.Finality == indexModels.FinalityStatePending
		if tx.Finality < finality {
			finality = tx.Finality
		}
	}
	s.client.mu.Lock()
	_, transactions := s.client.Subscription.EventTypes[EventTransactions]
	_, actions := s.client.Subscription.EventTypes[EventActions]
	trace := s.client.Subscription.InterestedInTrace(EventTrace, indexModels.HashType(key))
	minimum := s.client.Subscription.MinFinality
	book, metadata := s.client.Subscription.IncludeAddressBook, s.client.Subscription.IncludeMetadata
	s.client.mu.Unlock()
	if transactions {
		hint := transactionHint{TraceKey: indexModels.HashType(key), UpdateSeq: seq, UpdateFinality: indexModels.FinalityStateFinalized, TraceFinality: finality}
		if allPending {
			hint.UpdateFinality = indexModels.FinalityStatePending
		}
		n, addresses, err := buildTransactionNotification(traceContext, hint, stage)
		if err != nil {
			return err
		}
		if n != nil {
			if n.Finality >= minimum {
				enrichTraceNotification(s.ctx, n, addresses, book, metadata)
			}
			if err := s.sendAt(n, true, beforeRead); err != nil {
				return err
			}
		}
	}
	if actions || trace {
		hint := actionsHint{TraceKey: indexModels.HashType(key), UpdateSeq: seq, TraceFinality: finality, ActionsUpdated: raw["streaming_actions_updated"] == "1"}
		n, addresses := buildActionNotification(traceContext, hint, stage)
		if actions {
			if n.Finality >= minimum {
				enrichTraceNotification(s.ctx, n, addresses, book, metadata)
			}
			if err := s.sendAt(n, true, beforeRead); err != nil {
				return err
			}
		}
		if trace {
			notification, addresses, err := buildTraceNotification(traceContext, n)
			if err != nil {
				return err
			}
			if notification.Finality >= minimum {
				enrichTraceNotification(s.ctx, notification, addresses, book, metadata)
			}
			if err := s.sendAt(notification, true, beforeRead); err != nil {
				return err
			}
		}
	}
	stage.Emit()
	return nil
}

type replayAccountOptions struct {
	states, jettons bool
	book, metadata  bool
	minimum         indexModels.FinalityState
}

func (s *replaySession) accountOptions() replayAccountOptions {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	sub := &s.client.Subscription
	_, states := sub.EventTypes[EventAccountStateChange]
	_, jettons := sub.EventTypes[EventJettonsChange]
	return replayAccountOptions{states: states, jettons: jettons, book: sub.IncludeAddressBook,
		metadata: sub.IncludeMetadata, minimum: sub.MinFinality}
}

func (s *replaySession) loadAccounts(rdb *redis.Client) error {
	if opts := s.accountOptions(); !opts.states && !opts.jettons {
		return nil
	}
	s.client.mu.Lock()
	accounts := make([]indexModels.AccountAddress, 0, len(s.client.Subscription.SubscribedAddresses))
	for address := range s.client.Subscription.SubscribedAddresses {
		accounts = append(accounts, address)
	}
	s.client.mu.Unlock()
	for len(accounts) > 0 {
		opts := s.accountOptions()
		if !opts.states && !opts.jettons {
			return nil
		}
		finalities := []indexModels.FinalityState{indexModels.FinalityStateFinalized}
		if opts.minimum <= indexModels.FinalityStateConfirmed {
			finalities = append(finalities, indexModels.FinalityStateConfirmed)
		}
		// Keep both versions of an account in the same pipeline.
		batch := accounts[:min(len(accounts), replayBatchSize/len(finalities))]
		accounts = accounts[len(batch):]
		keys := make([]string, 0, len(batch)*len(finalities))
		for _, account := range batch {
			for _, f := range finalities {
				keys = append(keys, accountStateRedisKey(accountStateHint{Account: account, Finality: f}))
			}
		}
		reads, beforeRead, err := s.readHashes(rdb, keys)
		if err != nil {
			if opts = s.accountOptions(); !opts.states && !opts.jettons {
				return nil
			}
			return err
		}
		for _, account := range batch {
			var finalizedLT uint64
			var haveFinalized bool
			for _, f := range finalities {
				// A replacement subscription can disable this phase during
				// Redis I/O or while the preceding send was blocked.
				opts = s.accountOptions()
				if !opts.states && !opts.jettons {
					return nil
				}
				raw := reads[0].Val()
				reads = reads[1:]
				if f < opts.minimum || len(raw) == 0 {
					continue
				}
				lt, err := parseRedisVersion(raw["lt"], "lt")
				if err != nil {
					return err
				}
				if f == indexModels.FinalityStateFinalized {
					finalizedLT, haveFinalized = lt, true
				} else if haveFinalized && (lt == finalizedLT || lt != 0 && lt < finalizedLT) {
					continue
				}
				hint := accountStateHint{Account: account, Finality: f, Lt: lt}
				if err := s.replayAccount(raw, hint, opts, beforeRead); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *replaySession) replayAccount(raw map[string]string, hint accountStateHint, opts replayAccountOptions, beforeRead int) error {
	state, jetton, err := buildAccountNotifications(raw, hint, opts.jettons)
	if err != nil {
		return err
	}
	if opts.states {
		if err := s.sendAt(state, true, beforeRead); err != nil {
			return err
		}
	}
	if jetton != nil {
		enrichJettonNotification(s.ctx, jetton, opts.book, opts.metadata)
		return s.sendAt(jetton, true, beforeRead)
	}
	return nil
}
