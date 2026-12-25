package v2

import (
	"context"
	"log"

	"github.com/redis/go-redis/v9"
	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// SubscribeToTraceUpdates reads all three channels from one Redis connection.
// Redis publication order is only meaningful across channels on the same
// connection. All work for one trace, including enrichment, uses one worker.
func SubscribeToTraceUpdates(ctx context.Context, rdb *redis.Client, manager *ClientManager, transactions, actions, invalidations string) {
	var channels []string
	for _, channel := range []string{transactions, actions, invalidations} {
		if channel != "" {
			channels = append(channels, channel)
		}
	}
	if len(channels) == 0 {
		return
	}
	pubsub := rdb.Subscribe(ctx, channels...)
	defer pubsub.Close()
	log.Printf("[v2] Subscribed to Redis trace channels: %v", channels)

	input := newTraceInput(ctx, rdb, manager, transactions, actions, invalidations)
	for {
		msg, err := pubsub.ReceiveMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[v2] Error receiving trace update: %v", err)
			continue
		}
		if !input.enqueue(ctx, msg.Channel, msg.Payload) {
			return
		}
	}
}

type traceInput struct {
	rdb           *redis.Client
	manager       *ClientManager
	transactions  string
	actions       string
	invalidations string
	pool          *keyedWorkerPool[func(context.Context)]
}

func newTraceInput(ctx context.Context, rdb *redis.Client, manager *ClientManager, transactions, actions, invalidations string) *traceInput {
	// Keep the combined capacity of the transaction and action queues.
	pool := newKeyedWorkerPool(ctx, "traces", 2*streamingWorkerCount, streamingQueueSizePerWorker,
		func(ctx context.Context, process func(context.Context)) { process(ctx) })
	return &traceInput{rdb, manager, transactions, actions, invalidations, pool}
}

// enqueue has a single producer. An invalidation retires queued reads of the
// deleted snapshot: a recreated trace can already have the same update_seq.
// An in-flight read finishes first. The invalidation itself takes a non-droppable
// FIFO slot ahead of any subsequent work, even a new finalized snapshot.
func (input *traceInput) enqueue(ctx context.Context, channel, payload string) bool {
	switch channel {
	case input.transactions:
		hint, err := decodeTransactionHint(payload)
		if err != nil {
			log.Printf("[v2] Invalid transaction hint: %v", err)
			return true
		}
		if !hasTransactionSubscribers(input.manager, hint) {
			return true
		}
		return input.pool.Enqueue(ctx, string(hint.TraceKey), hint.jobKey(), hint.priority(), func(ctx context.Context) {
			ProcessTransactionHint(ctx, input.rdb, hint, input.manager, channel)
		})
	case input.actions:
		hint, err := decodeActionsHint(payload)
		if err != nil {
			log.Printf("[v2] Invalid action hint: %v", err)
			return true
		}
		if !hasActionHintSubscribers(input.manager, hint) {
			return true
		}
		return input.pool.Enqueue(ctx, string(hint.TraceKey), hint.jobKey(), hint.priority(), func(ctx context.Context) {
			ProcessActionHint(ctx, input.rdb, hint, input.manager, channel)
		})
	case input.invalidations:
		key := indexModels.HashType(payload)
		input.pool.discardQueued(payload,
			transactionHint{TraceKey: key, UpdateFinality: indexModels.FinalityStatePending}.jobKey(),
			transactionHint{TraceKey: key, UpdateFinality: indexModels.FinalityStateFinalized}.jobKey(),
			actionsHint{TraceKey: key, UpdateFinality: indexModels.FinalityStatePending}.jobKey(),
			actionsHint{TraceKey: key, UpdateFinality: indexModels.FinalityStateFinalized}.jobKey())
		return input.pool.Enqueue(ctx, payload, payload+":invalidated", finalizedPriority, func(context.Context) {
			input.manager.sendNotification(&TraceInvalidatedNotification{
				Type: EventTraceInvalidated, TraceExternalHashNorm: key,
			}, nil)
		})
	}
	return true
}
