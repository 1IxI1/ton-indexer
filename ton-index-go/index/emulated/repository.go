package emulated

import (
	"context"
	"log"
	"slices"
	"strings"

	"github.com/redis/go-redis/v9"
)

const redisBatchSize = 128

type EmulatedTracesRepository struct {
	Rdb *redis.Client
}

func NewRepository(dsn string) (*EmulatedTracesRepository, error) {
	options, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, err
	}
	return &EmulatedTracesRepository{Rdb: redis.NewClient(options)}, nil
}

func uniqueKeys(keys []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			result = append(result, key)
		}
	}
	return result
}

func (receiver *EmulatedTracesRepository) LoadRawTraces(traceIDs []string) (map[string]map[string]string, error) {
	ctx := context.Background()
	result := make(map[string]map[string]string)
	// One trace can have several index entries, even for a single account.
	for batch := range slices.Chunk(uniqueKeys(traceIDs), redisBatchSize) {
		pipe := receiver.Rdb.Pipeline()
		cmds := make([]*redis.MapStringStringCmd, len(batch))
		for i, key := range batch {
			cmds[i] = pipe.HGetAll(ctx, key)
		}
		// Exec reports the first error. Keep successful siblings as before.
		_, _ = pipe.Exec(ctx)
		for i, cmd := range cmds {
			trace, err := cmd.Result()
			if err != nil {
				log.Println("Error loading trace: ", batch[i], err)
				continue
			}
			if len(trace) > 0 {
				result[batch[i]] = trace
			}
		}
	}
	return result, nil
}

func (receiver *EmulatedTracesRepository) LoadRawTracesByExtMsg(hashes []string) (map[string]map[string]string, error) {
	result, err := receiver.LoadRawTraces(hashes)
	if err != nil {
		return nil, err
	}
	for _, hash := range hashes {
		if _, ok := result[hash]; ok {
			continue
		}
		normalized_hash, err := receiver.Rdb.Get(context.Background(), "tr_in_msg:"+hash).Result()
		if err != nil {
			log.Printf("Error loading normalized hash for trace %s: %v", hash, err)
			continue
		}
		if _, ok := result[normalized_hash]; ok {
			continue
		}
		query := receiver.Rdb.HGetAll(context.Background(), normalized_hash)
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
	return result, nil
}

func (receiver *EmulatedTracesRepository) GetTraceIdsByAccount(account string) ([]string, error) {
	return receiver.GetTraceIdsByAccounts([]string{account})
}

func (receiver *EmulatedTracesRepository) GetTraceIdsByAccounts(accounts []string) ([]string, error) {
	ctx := context.Background()
	var traceIDs []string
	for batch := range slices.Chunk(uniqueKeys(accounts), redisBatchSize) {
		pipe := receiver.Rdb.Pipeline()
		cmds := make([]*redis.StringSliceCmd, len(batch))
		for i, account := range batch {
			cmds[i] = pipe.ZRevRange(ctx, account, 0, -1)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, err
		}
		for _, cmd := range cmds {
			for _, key := range cmd.Val() {
				id, node, ok := strings.Cut(key, ":")
				if !ok || strings.Contains(node, ":") {
					log.Println("Invalid key format: " + key)
					continue
				}
				traceIDs = append(traceIDs, id)
			}
		}
	}
	return traceIDs, nil
}

func (receiver *EmulatedTracesRepository) GetActionIdsByAccount(account string) (map[string][]string, error) {
	scores := receiver.Rdb.ZRevRangeWithScores(context.Background(), "_aai:"+account, 0, -1)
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
