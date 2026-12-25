package v2

import (
	"context"
	"maps"
	"testing"

	models "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type recordingEnrichmentReader struct {
	calls          int
	book, metadata AddressSet
}

func (r *recordingEnrichmentReader) QueryEnrichment(book, metadata []models.AccountAddress, _ models.RequestSettings) (models.AddressBook, models.Metadata, error) {
	r.calls++
	r.book, r.metadata = makeAddressSet(book), makeAddressSet(metadata)
	return models.AddressBook{}, models.Metadata{}, nil
}

func (*recordingEnrichmentReader) Close() {}

func recordEnrichment(t *testing.T) *recordingEnrichmentReader {
	t.Helper()
	reader := &recordingEnrichmentReader{}
	old := config
	InitConfig(Config{EnrichmentReader: reader})
	t.Cleanup(func() { InitConfig(old) })
	return reader
}

func TestFilteredSnapshotsSkipEnrichmentAndKeepReplayVersions(t *testing.T) {
	rdb := replayRedis(t)
	key, _, _ := seedReplayTrace(t, rdb, models.FinalityStateFinalized)
	child := testActionRow(8, "ton_transfer")
	child["ancestor_type"] = []string{"jetton_transfer"}
	rows := []any{child, testActionRow(7, "jetton_transfer")}
	if err := rdb.HSet(context.Background(), key.String(), "actions", packReplay(t, rows)).Err(); err != nil {
		t.Fatal(err)
	}

	reader := recordEnrichment(t)
	manager := NewClientManager(rdb)
	manager.broadcast = make(chan notificationDelivery, 3)
	sub := Subscription{
		SubscribedAddresses:  AddressSet{replayAddress(1): {}},
		EventTypes:           makeEventSet([]EventType{EventTransactions, EventActions}),
		SupportedActionTypes: []string{"ton_transfer", "jetton_transfer"},
	}
	plain := &Client{ID: "plain", Connected: true, Subscription: sub}
	addTestClient(manager, plain)
	wrong := replayHash(99)
	sub.MsgBodyHash = &wrong
	sub.ActionTypes = []string{"ton_transfer"}
	sub.IncludeAddressBook, sub.IncludeMetadata = true, true
	filtered, session := replayClient(manager, sub)
	if events := runReplay(t, session, true); len(events) != 0 {
		t.Fatalf("unexpected replay: %v", events)
	}
	for _, kind := range []EventType{EventTransactions, EventActions} {
		if got := session.snapshots[notificationKey{kind: kind, entity: key.String()}].seq; got != 7 {
			t.Fatalf("%s replay version = %d, want 7", kind, got)
		}
	}
	ProcessTransactionHint(context.Background(), rdb, transactionHint{
		TraceKey: key, UpdateSeq: 7, UpdateFinality: models.FinalityStateFinalized,
		TraceFinality: models.FinalityStateFinalized, Accounts: []models.AccountAddress{replayAddress(1)},
	}, manager, "test")
	ProcessActionHint(context.Background(), rdb, actionsHint{
		TraceKey: key, UpdateSeq: 7, UpdateFinality: models.FinalityStateFinalized, TraceFinality: models.FinalityStateFinalized,
		ActionsUpdated: true, ActionTypesAndAccounts: []actionRoute{{Type: "ton_transfer", Accounts: []models.AccountAddress{replayAddress(1)}}},
	}, manager, "test")
	if reader.calls != 0 || len(manager.broadcast) != 2 {
		t.Fatalf("enrichment calls = %d, live events = %d", reader.calls, len(manager.broadcast))
	}
	for len(manager.broadcast) > 0 {
		n := (<-manager.broadcast).notification
		if n.AdjustForClient(filtered) != nil || n.AdjustForClient(plain) == nil {
			t.Fatalf("incorrect live filtering for %T", n)
		}
	}
}

func TestEnrichmentUsesSeparateMatchedAddressSets(t *testing.T) {
	reader := recordEnrichment(t)
	manager := NewClientManager()
	a, b, source, dest := replayAddress(1), replayAddress(2), replayAddress(3), replayAddress(4)
	first, second := replayHash(5), replayHash(6)
	n := &TransactionsNotification{Type: EventTransactions, Transactions: []models.Transaction{
		{Account: a, InMsg: &models.Message{Source: &source, BodyHash: &first}},
		{Account: b, InMsg: &models.Message{BodyHash: &second}, OutMsgs: []*models.Message{{Destination: &dest}}},
		{Account: replayAddress(7), InMsg: &models.Message{BodyHash: &first}},
	}}
	sub := Subscription{
		SubscribedAddresses: AddressSet{a: {}, b: {}}, EventTypes: makeEventSet([]EventType{EventTransactions}),
		IncludeAddressBook: true, MsgBodyHash: &first,
	}
	addTestClient(manager, &Client{ID: "book", Connected: true, Subscription: sub})
	sub.IncludeAddressBook, sub.IncludeMetadata, sub.MsgBodyHash = false, true, &second
	addTestClient(manager, &Client{ID: "metadata", Connected: true, Subscription: sub})
	manager.enrichForSubscribers(context.Background(), n, clientSet{"book": {}, "metadata": {}})
	if reader.calls != 1 || !maps.Equal(reader.book, AddressSet{a: {}, source: {}}) ||
		!maps.Equal(reader.metadata, AddressSet{b: {}, dest: {}}) {
		t.Fatalf("unexpected enrichment request: %+v", reader)
	}
}
