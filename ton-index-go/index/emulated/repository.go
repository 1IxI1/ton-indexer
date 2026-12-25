package emulated

import (
	"context"
	"log"
	"strings"

	"github.com/redis/go-redis/v9"
)

type EmulatedTracesRepository struct {
	Rdb *redis.Client
}

func NewRepository(dsn string) (*EmulatedTracesRepository, error) {
	options, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, err
	}
	options.ContextTimeoutEnabled = true
	return &EmulatedTracesRepository{Rdb: redis.NewClient(options)}, nil
}

func (receiver *EmulatedTracesRepository) LoadRawTraces(trace_ids []string) (map[string]map[string]string, error) {
	return receiver.LoadRawTracesContext(context.Background(), trace_ids)
}

func (receiver *EmulatedTracesRepository) LoadRawTracesContext(ctx context.Context, trace_ids []string) (map[string]map[string]string, error) {
	result := make(map[string]map[string]string)
	for _, trace_id := range trace_ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		trace_query := receiver.Rdb.HGetAll(ctx, trace_id)
		trace_query_result, err := trace_query.Result()
		if err != nil {
			log.Println("Error loading trace: ", trace_id, err)
		}
		if len(trace_query_result) > 0 {
			result[trace_id] = trace_query_result
		}
	}
	return result, ctx.Err()
}

func (receiver *EmulatedTracesRepository) LoadRawTracesByExtMsg(hashes []string) (map[string]map[string]string, error) {
	return receiver.LoadRawTracesByExtMsgContext(context.Background(), hashes)
}

func (receiver *EmulatedTracesRepository) LoadRawTracesByExtMsgContext(ctx context.Context, hashes []string) (map[string]map[string]string, error) {
	result, err := receiver.LoadRawTracesContext(ctx, hashes)
	if err != nil {
		return nil, err
	}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := result[hash]; ok {
			continue
		}
		normalized_hash, err := receiver.Rdb.Get(ctx, "tr_in_msg:"+hash).Result()
		if err != nil {
			log.Printf("Error loading normalized hash for trace %s: %v", hash, err)
			continue
		}
		query := receiver.Rdb.HGetAll(ctx, normalized_hash)
		trace_query_result, err := query.Result()
		if err != nil {
			log.Println("Trace not found: ", normalized_hash, err)
			continue
		}
		if len(trace_query_result) == 0 {
			log.Println("Trace not found: ", normalized_hash)
			continue
		}
		result[normalized_hash] = trace_query_result
	}
	return result, ctx.Err()
}

func (receiver *EmulatedTracesRepository) GetTraceIdsByAccount(account string) ([]string, error) {
	return receiver.GetTraceIdsByAccountContext(context.Background(), account)
}

func (receiver *EmulatedTracesRepository) GetTraceIdsByAccountContext(ctx context.Context, account string) ([]string, error) {
	// read hset from redis into keys array
	scores := receiver.Rdb.ZRevRangeWithScores(ctx, account, 0, -1)
	result, err := scores.Result()
	var trace_ids []string
	if err != nil {
		return nil, err
	}
	for _, z := range result {
		key := z.Member.(string)
		// split key by :
		split := strings.Split(key, ":")
		if len(split) != 2 {
			log.Println("Invalid key format: " + key)
			continue
		}
		trace_id := split[0]
		trace_ids = append(trace_ids, trace_id)
	}
	return trace_ids, nil
}

func (receiver *EmulatedTracesRepository) GetActionIdsByAccount(account string) (map[string][]string, error) {
	return receiver.GetActionIdsByAccountContext(context.Background(), account)
}

func (receiver *EmulatedTracesRepository) GetActionIdsByAccountContext(ctx context.Context, account string) (map[string][]string, error) {
	scores := receiver.Rdb.ZRevRangeWithScores(ctx, "_aai:"+account, 0, -1)
	result, err := scores.Result()
	actions := make(map[string][]string)
	if err != nil {
		return nil, err
	}
	for _, z := range result {
		key := z.Member.(string)
		// split key by :
		split := strings.Split(key, ":")
		if len(split) != 2 {
			log.Println("Invalid key format: " + key)
			continue
		}
		trace_id := split[0]
		action_id := split[1]
		if _, ok := actions[trace_id]; !ok {
			actions[trace_id] = make([]string, 0)
		}
		actions[trace_id] = append(actions[trace_id], action_id)
	}
	return actions, nil
}
