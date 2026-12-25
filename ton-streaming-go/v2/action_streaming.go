package v2

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/redis/go-redis/v9"
	"github.com/toncenter/ton-indexer/ton-index-go/index/crud"
	"github.com/toncenter/ton-indexer/ton-index-go/index/emulated"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
	"github.com/toncenter/ton-indexer/ton-index-go/index/parse"
	"github.com/toncenter/ton-indexer/ton-streaming-go/observability"
)

func SubscribeToActionHints(ctx context.Context, rdb *redis.Client, manager *ClientManager, channel string) {
	pubsub := rdb.Subscribe(ctx, channel)
	defer pubsub.Close()

	log.Printf("[v2] Subscribed to Redis channel (action hints): %s", channel)

	pool := newKeyedWorkerPool(ctx, "actions", streamingWorkerCount, streamingQueueSizePerWorker,
		func(ctx context.Context, hint actionsHint) {
			ProcessActionHint(ctx, rdb, hint, manager, channel)
		})

	for {
		msg, err := pubsub.ReceiveMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[v2] Error receiving action hint: %v", err)
			continue
		}

		hint, err := decodeActionsHint(msg.Payload)
		if err != nil {
			log.Printf("[v2] Invalid action hint: %v", err)
			continue
		}
		if !hasActionHintSubscribers(manager, hint) {
			continue
		}
		if !pool.Enqueue(ctx, hint.TraceKey.String(), hint.jobKey(), hint.priority(), hint) {
			return
		}
	}
}

func hasActionHintSubscribers(manager *ClientManager, hint actionsHint) bool {
	// Go applies a small transaction-level finality exception after loading the
	// trace. Use the most permissive finality here so routing cannot skip a
	// subscriber which that calculation would accept.
	routingFinality := indexModels.FinalityStateFinalized
	if len(manager.subscribersForTrace(hint.TraceKey, routingFinality)) != 0 {
		return true
	}
	if !hint.ActionsUpdated {
		return false
	}
	return len(manager.subscribersForActionRoutes(hint.ActionTypesAndAccounts, routingFinality)) != 0
}

func ProcessActionHint(ctx context.Context, rdb *redis.Client, hint actionsHint, manager *ClientManager, channel string) {
	// The subscription may have disappeared while this job was waiting.
	if !hasActionHintSubscribers(manager, hint) {
		return
	}

	startedAt := observability.NowUnixNano()
	rawTrace, err := rdb.HGetAll(ctx, hint.TraceKey.String()).Result()
	if err != nil {
		log.Printf("[v2] Error loading action trace %s: %v", hint.TraceKey, err)
		return
	}
	if len(rawTrace) == 0 {
		log.Printf("[v2] Action trace %s is missing from Redis", hint.TraceKey)
		return
	}
	if err := validateTraceHintVersion(rawTrace, hint.UpdateSeq); err != nil {
		if !errors.Is(err, errStaleStreamingHint) {
			log.Printf("[v2] Action hint version mismatch for %s: %v", hint.TraceKey, err)
		}
		return
	}

	// A retained blob from a failed classification is not a result for this version.
	if !hint.ActionsUpdated {
		delete(rawTrace, "actions")
	}
	stage := NewTraceProcessingStage(startedAt, actionHintSpanName, rawTrace, hint.TraceKey.String(), channel)
	stage.Span.AddAttr("ton.trace.external_message_hash", rawTrace["root_node"])
	snapshot, err := emulated.ConvertHSet(rawTrace, hint.TraceKey.String())
	if err != nil {
		stage.EmitOtelError("streaming_api.fill_context_error", err.Error())
		return
	}
	finality := snapshotFinality(&snapshot, stage)
	traceTargets := manager.subscribersForTrace(hint.TraceKey, finality.trace)
	traceContext, err := crud.NewTraceContext(hint.TraceKey.String(), &snapshot, len(traceTargets) != 0)
	if err != nil {
		stage.EmitOtelError("streaming_api.fill_context_error", err.Error())
		return
	}
	actions := buildActionNotification(traceContext, hint, finality.actions, stage)
	if hint.ActionsUpdated && len(actions.Actions) > 0 {
		targets := manager.subscribersForAddresses(EventActions, flattenActionAddresses(actions.ActionAddresses), actions.Finality)
		manager.enrichForSubscribers(ctx, actions, targets)
		manager.sendNotification(actions, targets)
	}
	if len(traceTargets) > 0 {
		notification, err := buildTraceNotification(traceContext, actions, finality.trace)
		if err != nil {
			stage.EmitOtelError("streaming_api.build_trace_error", err.Error())
			return
		}
		manager.enrichForSubscribers(ctx, notification, traceTargets)
		manager.sendNotification(notification, traceTargets)
	}
	stage.Emit()
}

func buildActionNotification(traceContext *crud.EmulatedTracesContext, hint actionsHint,
	finality indexModels.FinalityState, stage *TraceProcessingStage) *ActionsNotification {
	actions, addresses := actionsFromContext(traceContext, finality)
	stage.Span.AddAttr("ton.actions.count", len(actions))
	stage.Span.AddAttr("ton.actions.has_actions", len(actions) > 0)
	stage.Span.AddAttr("ton.actions.updated", hint.ActionsUpdated)
	stage.Span.AddAttr("ton.actions.finality", finality.String())
	return &ActionsNotification{version: deliveryVersion{seq: hint.UpdateSeq}, traceIncomplete: stage.traceIncomplete,
		Type: EventActions, Finality: finality, TraceExternalHashNorm: hint.TraceKey, Actions: actions, ActionAddresses: addresses,
	}
}

func buildTraceNotification(traceContext *crud.EmulatedTracesContext, actions *ActionsNotification, finality indexModels.FinalityState) (*TraceNotification, error) {
	txs, err := crud.QueryPendingTransactionsImpl(traceContext, nil, indexModels.RequestSettings{}, false)
	if err != nil {
		return nil, err
	}
	order := make([]indexModels.HashType, 0, len(txs))
	for _, tx := range txs {
		order = append(order, tx.Hash)
	}
	root, txMap, err := buildTraceFromTransactions(order, txs)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, fmt.Errorf("trace root is nil")
	}
	// The actions event can already be in delivery. Never change its rows when
	// a terminal notification lowers the finality of the full trace.
	rows := actions.Actions
	if actions.Finality != finality {
		rows = make([]*indexModels.Action, len(actions.Actions))
		for i, action := range actions.Actions {
			row := *action
			row.Finality = finality
			rows[i] = &row
		}
	}
	// Keep an explicit empty actions array when classification failed or found nothing.
	return &TraceNotification{version: actions.version, traceIncomplete: actions.traceIncomplete, Type: EventTrace, Finality: finality,
		TraceExternalHashNorm: actions.TraceExternalHashNorm, Trace: *root, Transactions: txMap, Actions: &rows,
		actionAddresses: actions.ActionAddresses,
	}, nil
}

type finalityLevels struct {
	trace, actions indexModels.FinalityState
	allPending     bool
}

// Only the actions event ignores leaf notifications. A trace includes every
// transaction, including any still-emulated continuation of a committed root.
func snapshotFinality(snapshot *emulated.Trace, stage *TraceProcessingStage) finalityLevels {
	levels := finalityLevels{trace: indexModels.FinalityStateFinalized, actions: indexModels.FinalityStateFinalized, allPending: true}
	if snapshot.TraceId != nil {
		stage.SetRootTxHash(indexModels.HashType(*snapshot.TraceId))
	}
	for i := range snapshot.Nodes {
		node := &snapshot.Nodes[i]
		levels.trace = min(levels.trace, node.FinalityState)
		levels.allPending = levels.allPending && node.FinalityState == indexModels.FinalityStatePending
		if in := node.Transaction.InMsg; len(node.Transaction.OutMsgs) == 0 && in != nil && in.Opcode != nil {
			// Redis stores the 32 opcode bits as a signed integer.
			switch uint32(*in.Opcode) {
			case jettonTransferNotificationOpcode, nftOwnershipAssignedNotificationOpcode, excessesOpcode:
				continue
			}
		}
		levels.actions = min(levels.actions, node.FinalityState)
	}
	stage.Span.AddAttr("ton.trace.finality", levels.trace.String())
	return levels
}

func actionsFromContext(emulatedContext *crud.EmulatedTracesContext, finality indexModels.FinalityState) ([]*indexModels.Action, [][]indexModels.AccountAddress) {
	actions := make([]*indexModels.Action, 0)
	actionAddresses := make([][]indexModels.AccountAddress, 0)
	for _, rawAction := range emulatedContext.GetAllActions() {
		addressSet := map[indexModels.AccountAddress]bool{}
		parse.CollectAddressesFromAction(&addressSet, rawAction)

		action, err := parse.ParseRawAction(rawAction)
		if err != nil {
			log.Printf("[v2] Error parsing raw action: %v", err)
			continue
		}
		action.Finality = finality
		// Subscriptions are matched against Action.Accounts. Keep the routing
		// addresses and the final delivery target based on the same account set.
		for _, account := range action.Accounts {
			addressSet[account] = true
		}
		addresses := make([]indexModels.AccountAddress, 0, len(addressSet))
		for address := range addressSet {
			addresses = append(addresses, address)
		}
		actions = append(actions, action)
		actionAddresses = append(actionAddresses, addresses)
	}
	return actions, actionAddresses
}

func flattenActionAddresses(actionAddresses [][]indexModels.AccountAddress) []indexModels.AccountAddress {
	var result []indexModels.AccountAddress
	for _, addresses := range actionAddresses {
		result = append(result, addresses...)
	}
	return result
}
