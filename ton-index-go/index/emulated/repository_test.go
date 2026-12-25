package emulated

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/redis/go-redis/v9"
)

// Intercept commands before go-redis opens a connection.
type traceRedisStub struct {
	indexes map[string][]string
	traces  map[string]map[string]string
	batches [][]string
	fail    string
}

func (s *traceRedisStub) repository(t *testing.T) *EmulatedTracesRepository {
	client := redis.NewClient(&redis.Options{})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(s)
	return &EmulatedTracesRepository{Rdb: client}
}

func (s *traceRedisStub) DialHook(next redis.DialHook) redis.DialHook { return next }
func (s *traceRedisStub) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error { return errors.New("expected a pipeline") }
}
func (s *traceRedisStub) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		var batch []string
		var err error
		for _, cmd := range cmds {
			key := cmd.Args()[1].(string)
			batch = append(batch, cmd.Name()+" "+key)
			if key == s.fail {
				err = errors.New("failed command")
				cmd.SetErr(err)
				continue
			}
			switch c := cmd.(type) {
			case *redis.StringSliceCmd:
				c.SetVal(s.indexes[key])
			case *redis.MapStringStringCmd:
				c.SetVal(s.traces[key])
			default:
				return errors.New("unexpected command")
			}
		}
		s.batches = append(s.batches, batch)
		return err
	}
}

func TestSharedPendingTracesReadOnce(t *testing.T) {
	stub := &traceRedisStub{
		indexes: map[string][]string{
			"A": {"T1:a", "T2:b", "T1:c", "malformed"},
			"B": {"T1:d", "T3:e"},
		},
		traces: map[string]map[string]string{
			"T1": {"root_node": "a"}, "T2": {"root_node": "b"}, "T3": {"root_node": "e"},
		},
	}
	repo := stub.repository(t)
	ids, err := repo.GetTraceIdsByAccounts([]string{"A", "B", "A"})
	if err != nil {
		t.Fatal(err)
	}
	traces, err := repo.LoadRawTraces(ids)
	if err != nil || !reflect.DeepEqual(traces, stub.traces) {
		t.Fatalf("traces = %v, err = %v", traces, err)
	}
	want := [][]string{{"zrevrange A", "zrevrange B"}, {"hgetall T1", "hgetall T2", "hgetall T3"}}
	if !reflect.DeepEqual(stub.batches, want) {
		t.Fatalf("batches = %v, want %v", stub.batches, want)
	}
}

func TestPendingTracePipelineMissingAndFailedKeys(t *testing.T) {
	stub := &traceRedisStub{fail: "bad", traces: map[string]map[string]string{"ok": {"root_node": "x"}}}
	repo := stub.repository(t)
	var keys []string
	for i := range redisBatchSize {
		keys = append(keys, strconv.Itoa(i))
	}
	traces, err := repo.LoadRawTraces(append(keys, "bad", "ok", keys[0]))
	if err != nil || !reflect.DeepEqual(traces, stub.traces) {
		t.Fatalf("traces = %v, err = %v", traces, err)
	}
	if len(stub.batches) != 2 || len(stub.batches[0]) != redisBatchSize || len(stub.batches[1]) != 2 {
		t.Fatalf("unexpected batches %v", stub.batches)
	}
	if _, err := repo.GetTraceIdsByAccounts([]string{"ok", "bad"}); err == nil {
		t.Fatal("account index failure was lost")
	}
}
